package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type containmentGrant struct {
	grant      cloud.Containment
	removal    cloud.Plan
	binding    *cloud.Binding
	storage    string
	off        bool
	unfinished bool
}

func containmentStays(ctx context.Context, target *kube.Target, on bool) error {
	if on {
		return nil
	}
	held, err := kube.ContainmentsHeld(ctx, target)
	if err != nil {
		return refusal.Wrap(refusal.CodePermission, err, "Guard's containments on this cluster could not be read.",
			"Check that your kubeconfig may read ConfigMaps in "+kube.AgentNamespace+", and run this again. "+
				"Nothing has been applied.")
	}
	if held == 0 {
		return nil
	}
	return refusal.New(refusal.CodeUsage, fmt.Sprintf("Guard is containing %d pod(s) on this cluster, so "+
		"Containment can't be turned off yet.", held), "Answer Guard on the Threats page, or let the containment "+
		"finish, then run this again. Nothing has been applied.")
}

func (c *containmentGrant) setup(docs []setup.Document, occupant kube.Occupant) []setup.Document {
	switch {
	case c.storage != "":
		setAgentConfig(docs, kube.AgentSnapshotStorageKey, c.storage)
	case occupant.SnapshotStorage == "":
		return kube.WithoutGrant(docs, kube.ContainmentGrant)
	}
	return docs
}

func askContainment(ctx context.Context, s *session, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions, manager *nodeManager, guard *guardGrant,
	on bool) (*containmentGrant, error) {
	c := &containmentGrant{}
	out := s.out
	if !on {
		if occupant.SnapshotStorage == "" {
			return c, nil
		}
		return c, c.turnOff(ctx, out, target, identity, occupant, options)
	}
	switch {
	case identity.Cloud != kube.CloudAzure && identity.Cloud != kube.CloudAWS:
		out.Info("Containment needs an AKS or EKS cluster for Guard's snapshot storage, so Guard cannot contain a " +
			"threat here")
		return c, nil
	case options.CloudIdentity != "":
		out.Warn("Containment is left out: --cloud-identity-client-id names your own identity, and containment " +
			"needs one zoorikctl makes")
		out.Detail("Connect without --cloud-identity-client-id, or turn Containment off in the Connect dialog.")
		c.unfinished = true
		return c, nil
	}
	runner, input := cloudInput(out, target, identity, occupant, options)
	spinner := out.Spin("Reading what " + providerName(identity.Cloud) + " holds for containment...")
	switch identity.Cloud {
	case kube.CloudAzure:
		c.grant = cloud.PlanContainmentAKS(ctx, runner, input, options.SnapshotStorage)
	case kube.CloudAWS:
		c.grant = cloud.PlanContainmentEKS(ctx, runner, input, options.SnapshotStorage)
	}
	spinner.Stop()
	out.Extra(func() {
		for _, line := range c.grant.Found {
			out.Dim(line)
		}
	})
	if len(c.grant.Blockers) > 0 {
		printNotes(out, c.grant.Notes)
		return c, c.unread(ctx, out, planBlocked(c.grant.Plan))
	}
	if manager.grantKept {
		c.grant.Steps = withoutSteps(c.grant.Steps, manager.grant.Steps)
	}
	c.grant.Steps = withoutSteps(c.grant.Steps, guard.grant.Steps)
	if err := checkSteps(ctx, out, &c.grant.Plan); err != nil {
		return c, c.unread(ctx, out, err)
	}
	printSetupPlan(out, c.grant.Plan)
	if options.DryRun {
		c.storage = c.grant.Storage
		return c, nil
	}
	if err := applySteps(ctx, out, c.grant.Plan, c.grant.Pending()); err != nil {
		return c, err
	}
	binding, err := bindNodeDeletion(ctx, c.grant.NodeDeletion)
	if err != nil {
		return c, err
	}
	c.binding, c.storage = binding, c.grant.Storage
	out.Success("Guard may now add snapshots to " + c.grant.Shown + ".")
	return c, nil
}

func (c *containmentGrant) unread(ctx context.Context, out *ui.Printer, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out.Warn("Guard has no snapshot storage yet, so it cannot contain a threat: " + whatOf(err))
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	out.Detail("The install goes ahead without containment. " + connectAgain)
	c.unfinished = true
	return nil
}

func (c *containmentGrant) turnOff(ctx context.Context, out *ui.Printer, target *kube.Target,
	identity kube.Identity, occupant kube.Occupant, options *connectOptions) error {
	c.off = true
	out.Info("Containment is off, so Guard no longer adds snapshots to " + occupant.SnapshotStorage)
	out.Detail(cloud.SnapshotsStay)
	if options.CloudIdentity != "" || (identity.Cloud != kube.CloudAzure && identity.Cloud != kube.CloudAWS) {
		return nil
	}
	runner, input := cloudInput(out, target, identity, occupant, options)
	var plan cloud.Plan
	switch identity.Cloud {
	case kube.CloudAzure:
		plan = cloud.PlanContainmentOffAKS(ctx, runner, input)
	case kube.CloudAWS:
		plan = cloud.PlanContainmentOffEKS(ctx, runner, input)
	}
	if len(plan.Blockers) > 0 {
		out.Warn("Guard's add-only access to the snapshot storage was not removed: " + plan.Blockers[0].What)
		out.Detail(plan.Blockers[0].Remedy)
		return nil
	}
	if err := checkSteps(ctx, out, &plan); err != nil {
		out.Warn("Guard's add-only access to the snapshot storage could not be checked: " + whatOf(err))
		return nil
	}
	printSetupPlan(out, plan)
	if options.DryRun || len(plan.Pending()) == 0 {
		return nil
	}
	c.removal = plan
	if err := applySteps(ctx, out, plan, plan.Pending()); err != nil {
		out.Warn("Guard's add-only access to the snapshot storage was not removed: " + text.OneLine(err.Error()))
		out.Detail("Disconnect removes it. " + connectAgain)
	}
	return nil
}

// leftovers lists the old Guard access a delete lock kept connect from removing.
func (c *containmentGrant) leftovers() []cloud.Leftover {
	if c == nil {
		return nil
	}
	return append(c.grant.Leftovers(), c.removal.Leftovers()...)
}
