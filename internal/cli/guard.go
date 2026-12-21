package cli

import (
	"context"
	"errors"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type guardGrant struct {
	grant      cloud.NodeDeletion
	binding    *cloud.Binding
	unfinished bool
}

// guardFlag refuses --guard where Guard is off: in the connect token, or, on an agent the chart installed, in the
// chart, where connect sets the flag aside and says why.
func guardFlag(out *ui.Printer, options *connectOptions, occupant kube.Occupant, guard bool) error {
	switch {
	case !options.Guard || guard:
		return nil
	case occupant.Chart():
		out.Warn("--guard is set aside: the agent's chart has Guard off, so Guard gets no push access")
		options.Guard, options.GuardRegistry = false, ""
		return nil
	}
	return refusal.New(refusal.CodeUsage, "--guard needs Guard on, and this connect token has Guard off.",
		"Turn Guard on in the Connect dialog and run its new command with --guard and --guard-registry. "+
			"Nothing has been applied.")
}

func askGuard(ctx context.Context, s *session, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions, manager *nodeManager, guard, threats bool) (*guardGrant, error) {
	g := &guardGrant{}
	out := s.out
	out.Section("Guard")
	switch {
	case !guard && occupant.Chart():
		out.Info("Guard is off in the agent's chart, so Zoorik does not scan the images your pods run")
		out.Detail("To turn it on, set the chart value guard.enabled=true.")
		return g, nil
	case !guard:
		out.Info("Guard is off, so Zoorik does not scan the images your pods run")
		out.Detail("To turn it on, connect again from the console with Guard on.")
		return g, nil
	}
	out.Info("Guard is on, so Zoorik scans the images your pods run for known flaws, in namespace " +
		kube.GuardNamespace)
	out.Detail("To patch them, pick the registry for patched images in the console.")
	if threats {
		out.Info("Threats is on, so a sensor runs on each Linux machine, in namespace " + kube.ThreatSensorNamespace)
	}
	if identity.Cloud == kube.CloudLocal {
		return g, nil
	}
	reads := "this cluster and the registries your apps' images come from"
	if options.Guard {
		reads += ", and push patched images to " + options.GuardRegistry
	}
	if options.CloudIdentity != "" {
		out.Info("Guard signs in with " + options.CloudIdentity + ", which --cloud-identity-client-id names: let " +
			"it read " + reads + ", where you made it")
		return g, nil
	}
	hosts, err := kube.ImageRegistries(ctx, target)
	if err != nil {
		return g, g.unread(ctx, out, err)
	}
	registries := cloud.Registries{Images: hosts}
	if options.Guard {
		registries.Push = options.GuardRegistry
	}
	runner, input := cloudInput(out, target, identity, occupant, options)
	spinner := out.Spin("Reading what " + providerName(identity.Cloud) + " holds for Guard...")
	switch identity.Cloud {
	case kube.CloudAzure:
		g.grant = cloud.PlanGuardAKS(ctx, runner, input, registries)
	case kube.CloudAWS:
		g.grant = cloud.PlanGuardEKS(ctx, runner, input, registries)
	}
	spinner.Stop()
	out.Extra(func() {
		for _, line := range g.grant.Found {
			out.Dim(line)
		}
	})
	if len(g.grant.Blockers) > 0 {
		printNotes(out, g.grant.Notes)
		return g, g.unread(ctx, out, planBlocked(g.grant.Plan))
	}
	if manager.grantKept {
		g.grant.Steps = withoutSteps(g.grant.Steps, manager.grant.Steps)
		g.grant.Held = withoutHeld(g.grant.Held, manager.grant.Held)
	}
	if err := checkSteps(ctx, out, &g.grant.Plan); err != nil {
		return g, g.unread(ctx, out, err)
	}
	lacking, err := checkHeld(ctx, g.grant.Plan)
	if err != nil {
		return g, g.unread(ctx, out, err)
	}
	printSetupPlan(out, g.grant.Plan)
	printLacking(out, g.grant.Plan, lacking)
	if options.DryRun {
		return g, nil
	}
	if err := applySteps(ctx, out, g.grant.Plan, g.grant.Pending()); err != nil {
		return g, err
	}
	if g.binding, err = bindNodeDeletion(ctx, g.grant); err != nil {
		return g, err
	}
	if g.unfinished = len(lacking) > 0; !g.unfinished {
		out.Success("Guard may now read " + reads + ".")
	}
	return g, nil
}

func cloudInput(out *ui.Printer, target *kube.Target, identity kube.Identity, occupant kube.Occupant,
	options *connectOptions) (*cloud.Runner, cloud.Input) {
	var resource, kept *kube.ClusterResource
	if options.ClusterResourceGiven {
		resource = clusterResourceOf(options.ClusterResourceID)
	} else {
		kept = clusterResourceOf(options.ClusterResourceID)
	}
	runner := &cloud.Runner{OnRun: func(command cloud.Command) { out.Log("  $ " + command.String()) }}
	return runner, cloud.Input{Target: target, Resource: resource, Kept: kept, Region: identity.Region,
		Occupant: occupant.CloudIdentityClientID}
}

func (g *guardGrant) unread(ctx context.Context, out *ui.Printer, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out.Warn("Guard has no cloud access yet: " + whatOf(err))
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	out.Detail("The install goes ahead, and nothing changes in the cloud for Guard. " + connectAgain)
	g.unfinished = true
	return nil
}

// withoutHeld drops the rights the machines' plan already checks.
func withoutHeld(held, checked []cloud.Held) []cloud.Held {
	whats := map[string]bool{}
	for _, right := range checked {
		whats[right.What] = true
	}
	var kept []cloud.Held
	for _, right := range held {
		if !whats[right.What] {
			kept = append(kept, right)
		}
	}
	return kept
}

func withoutSteps(steps, done []cloud.Step) []cloud.Step {
	titles := map[string]bool{}
	for _, step := range done {
		titles[step.Title] = true
	}
	var kept []cloud.Step
	for _, step := range steps {
		if !titles[step.Title] {
			kept = append(kept, step)
		}
	}
	return kept
}

func removeLeftBehind(ctx context.Context, out *ui.Printer, target *kube.Target, chart bool, name, namespace,
	stays string) {
	installed, err := kube.LeftBehind(ctx, target, namespace, chart)
	if err != nil {
		out.Warn("Whether an earlier install's " + name + " is still here could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + target.Kubectl("get namespace "+namespace) +
			"` shows it; this connect does not turn " + name + " on.")
		return
	}
	if !installed {
		return
	}
	detail, err := kube.RemoveNamespace(ctx, target, namespace)
	if err != nil {
		out.Warn(name + " from an earlier install could not be removed")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". This connect does not turn " + name +
			" on; remove it with `" + target.Kubectl("delete namespace "+namespace) + "`.")
		return
	}
	out.Success("Removed " + name + " from an earlier install (namespace " + namespace + " " + detail +
		"), as this connect does not turn it on" + stays)
}
