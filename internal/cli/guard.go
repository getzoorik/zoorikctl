package cli

import (
	"context"
	"errors"
	"fmt"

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

func printGuardPlan(out *ui.Printer, options *connectOptions) {
	switch {
	case options.Guard:
		out.Info("Turns on Guard: it scans the images your pods run, patches flawed ones into " +
			options.GuardRegistry + " and moves pods onto them, with its patch pods in namespace " +
			kube.GuardNamespace + " at the privileged Pod Security level")
	case options.GuardScanning:
		out.Info("Turns on Guard's scanning: it scans the images your pods run for known flaws, in namespace " +
			kube.GuardNamespace)
	}
}

func askGuard(ctx context.Context, s *session, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions, manager *nodeManager) (*guardGrant, error) {
	g := &guardGrant{}
	if !options.GuardScanning || identity.Cloud == kube.CloudLocal {
		return g, nil
	}
	out := s.out
	out.Section("Guard")
	reads := "the registries your apps' images come from"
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
	var resource, kept *kube.ClusterResource
	if options.ClusterResourceGiven {
		resource = clusterResourceOf(options.ClusterResourceID)
	} else {
		kept = clusterResourceOf(options.ClusterResourceID)
	}
	runner := &cloud.Runner{OnRun: func(command cloud.Command) { out.Log("  $ " + command.String()) }}
	input := cloud.Input{Target: target, Resource: resource, Kept: kept, Region: identity.Region,
		Occupant: occupant.CloudIdentityClientID}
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
	}
	if len(g.grant.Steps) == 0 {
		out.Success("Guard needs no cloud access: no pod's image comes from a private Azure or ECR registry")
		return g, nil
	}
	if err := checkSteps(ctx, out, &g.grant.Plan); err != nil {
		return g, g.unread(ctx, out, err)
	}
	printSetupPlan(out, g.grant.Plan)
	if options.DryRun {
		return g, nil
	}
	if pending := g.grant.Pending(); len(pending) > 0 {
		out.Blank()
		err := askCloudChanges(ctx, s, g.grant.Plan, len(pending), options.Yes, "Guard gets no registry access.",
			true, fmt.Sprintf("Let Guard read %s, with %s? [Y/n]", reads, g.grant.Credential))
		var stopped *declined
		switch {
		case err == nil:
		case ctx.Err() != nil || (errors.As(err, &stopped) && stopped.interrupted):
			return g, err
		case stopped != nil:
			out.Info("Guard gets no registry access, so it scans only public images. Run zoorikctl cluster connect " +
				"again to change this.")
			return g, nil
		default:
			return g, g.unread(ctx, out, err)
		}
		if err := applySteps(ctx, out, g.grant.Plan, pending); err != nil {
			return g, err
		}
	}
	if g.binding, err = bindNodeDeletion(ctx, g.grant); err != nil {
		return g, err
	}
	out.Success("Guard may now read " + reads + ".")
	return g, nil
}

func (g *guardGrant) unread(ctx context.Context, out *ui.Printer, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	out.Warn("Guard has no registry access yet: " + whatOf(err))
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	out.Detail("The install goes ahead, and nothing changes in the cloud for Guard. " + connectAgain)
	g.unfinished = true
	return nil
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

func removeStaleGuard(ctx context.Context, out *ui.Printer, target *kube.Target) {
	installed, err := kube.GuardInstalled(ctx, target)
	if err != nil {
		out.Warn("Whether an earlier install's Guard is still here could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + target.Kubectl("get namespace "+
			kube.GuardNamespace) + "` shows it; this connect does not turn Guard on.")
		return
	}
	if !installed {
		return
	}
	detail, err := kube.RemoveGuard(ctx, target)
	if err != nil {
		out.Warn("Guard from an earlier install could not be removed")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". This connect does not turn Guard on; remove it with `" +
			target.Kubectl("delete namespace "+kube.GuardNamespace) + "`.")
		return
	}
	out.Success("Removed Guard from an earlier install (namespace " + kube.GuardNamespace + " " + detail +
		"), as this connect does not turn it on; the patched images stay in your registry")
}
