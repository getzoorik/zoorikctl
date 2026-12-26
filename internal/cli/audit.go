package cli

import (
	"context"
	"errors"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type auditGrant struct {
	grant      cloud.Audit
	removal    cloud.Plan
	binding    *cloud.Binding
	line       string
	unfinished bool
}

func (a *auditGrant) setup(docs []setup.Document) []setup.Document {
	if a.line != "" {
		setAgentConfig(docs, kube.AgentAuditLogsKey, a.line)
	}
	return docs
}

func (a *auditGrant) remove(ctx context.Context, target *kube.Target, occupant kube.Occupant) error {
	if a.line != "" || occupant.AuditLogs == "" {
		return nil
	}
	if err := kube.RemoveAgentConfigKey(ctx, target, kube.AgentAuditLogsKey); err != nil {
		return refusal.Wrap(refusal.CodeApply, err,
			"The existing install's audit log source could not be removed from its configuration.",
			"Nothing has been applied. Run this again.")
	}
	return nil
}

func askAudit(ctx context.Context, s *session, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions, manager *nodeManager, guard *guardGrant,
	threats bool) (*auditGrant, error) {
	a := &auditGrant{}
	out := s.out
	switch {
	case !threats:
		return a, a.turnOff(ctx, out, target, identity, occupant, options)
	case occupant.Chart():
		return a, nil
	case identity.Cloud != kube.CloudAzure && identity.Cloud != kube.CloudAWS:
		a.line = kube.AuditLogsOff
		out.Info("Audit logs are off, so Guard sees only the changes it can watch")
		return a, nil
	case options.CloudIdentity != "":
		out.Warn("Guard can't read the audit logs: --cloud-identity-client-id names your own identity, and the " +
			"read needs one zoorikctl makes")
		a.unfinished = true
		return a, nil
	}
	runner, input := cloudInput(out, target, identity, occupant, options)
	spinner := out.Spin("Reading where " + providerName(identity.Cloud) + " keeps the cluster's audit logs...")
	switch identity.Cloud {
	case kube.CloudAzure:
		a.grant = cloud.PlanAuditAKS(ctx, runner, input, options.AuditWorkspace)
	case kube.CloudAWS:
		a.grant = cloud.PlanAuditEKS(ctx, runner, input)
	}
	spinner.Stop()
	out.Extra(func() {
		for _, line := range a.grant.Found {
			out.Dim(line)
		}
	})
	if len(a.grant.Blockers) > 0 {
		return a, a.unread(ctx, out, planBlocked(a.grant.Plan))
	}
	if a.grant.Line == kube.AuditLogsOff {
		a.line = a.grant.Line
		out.Info("Audit logs are off, so Guard sees only the changes it can watch")
		return a, a.turnOff(ctx, out, target, identity, occupant, options)
	}
	if manager.grantKept {
		a.grant.Steps = withoutSteps(a.grant.Steps, manager.grant.Steps)
	}
	a.grant.Steps = withoutSteps(a.grant.Steps, guard.grant.Steps)
	if err := checkSteps(ctx, out, &a.grant.Plan); err != nil {
		return a, a.unread(ctx, out, err)
	}
	out.Info("Guard reads the cluster's audit logs in " + a.grant.Shown + ", read only")
	printSetupPlan(out, a.grant.Plan)
	if options.DryRun {
		a.line = a.grant.Line
		return a, nil
	}
	if err := applySteps(ctx, out, a.grant.Plan, a.grant.Pending()); err != nil {
		return a, a.unread(ctx, out, err)
	}
	binding, err := bindNodeDeletion(ctx, a.grant.NodeDeletion)
	if err != nil {
		return a, a.unread(ctx, out, err)
	}
	a.binding, a.line = binding, a.grant.Line
	return a, nil
}

func (a *auditGrant) unread(ctx context.Context, out *ui.Printer, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out.Warn("Guard can't read the audit logs yet: " + whatOf(err))
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	out.Detail("The install goes ahead, and Guard sees only the changes it can watch. " + connectAgain)
	a.unfinished = true
	return nil
}

func (a *auditGrant) turnOff(ctx context.Context, out *ui.Printer, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions) error {
	if !occupant.Present || options.CloudIdentity != "" ||
		(identity.Cloud != kube.CloudAzure && identity.Cloud != kube.CloudAWS) {
		return nil
	}
	runner, input := cloudInput(out, target, identity, occupant, options)
	var plan cloud.Plan
	switch identity.Cloud {
	case kube.CloudAzure:
		plan = cloud.PlanAuditOffAKS(ctx, runner, input)
	case kube.CloudAWS:
		plan = cloud.PlanAuditOffEKS(ctx, runner, input)
	}
	if len(plan.Blockers) > 0 {
		out.Warn("Guard's read of the audit logs was not removed: " + plan.Blockers[0].What)
		out.Detail(plan.Blockers[0].Remedy)
		return nil
	}
	if err := checkSteps(ctx, out, &plan); err != nil {
		out.Warn("Guard's read of the audit logs could not be checked: " + whatOf(err))
		return nil
	}
	printSetupPlan(out, plan)
	if options.DryRun || len(plan.Pending()) == 0 {
		return nil
	}
	a.removal = plan
	if err := applySteps(ctx, out, plan, plan.Pending()); err != nil {
		out.Warn("Guard's read of the audit logs was not removed: " + text.OneLine(err.Error()))
		out.Detail("Disconnect removes it. " + connectAgain)
	}
	return nil
}

// leftovers lists the old Guard access a delete lock kept connect from removing.
func (a *auditGrant) leftovers() []cloud.Leftover {
	if a == nil {
		return nil
	}
	return append(a.grant.Leftovers(), a.removal.Leftovers()...)
}
