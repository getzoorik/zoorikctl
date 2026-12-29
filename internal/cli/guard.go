package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type guardGrant struct {
	grant      cloud.NodeDeletion
	removal    cloud.Plan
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

// checkGuardRegistry reads, before anything changes, whether the nodes pull from the Guard registry. It refuses a
// registry of another cloud or one they cannot pull from, and turns patching off for this run when that cannot be
// read, or the cluster is not on AKS or EKS, so Guard never gets push access to a registry that was not checked.
func checkGuardRegistry(ctx context.Context, out *ui.Printer, target *kube.Target, identity kube.Identity,
	options *connectOptions) error {
	if !options.Guard {
		return nil
	}
	if identity.Cloud == kube.CloudLocal {
		out.Warn("Guard does not patch images this run: zoorikctl checks the Guard registry only on AKS and EKS")
		options.Guard, options.GuardRegistry = false, ""
		return nil
	}
	registry := options.GuardRegistry
	if blocker := cloud.OtherCloudGuardRegistry(identity.Cloud, registry); blocker != nil {
		return refusal.New(refusal.CodeUsage, blocker.What, blocker.Remedy)
	}
	spinner := out.Spin("Checking that the nodes pull from " + registry + "...")
	var checked cloud.Plan
	if hosts, err := kube.ImageRegistries(ctx, target); err != nil {
		checked.Blockers = []cloud.Blocker{{What: "The images your pods run could not be read: " +
			text.OneLine(err.Error()), Remedy: "Check that your kubeconfig may list the pods of every namespace, " +
			"and run this again."}}
	} else {
		runner, input := cloudInput(out, target, identity, kube.Occupant{}, options)
		if identity.Cloud == kube.CloudAWS {
			checked = cloud.CheckGuardRegistryEKS(ctx, runner, input, registry, hosts)
		} else {
			checked = cloud.CheckGuardRegistryAKS(ctx, runner, input, registry, hosts)
		}
	}
	switch {
	case checked.CannotRun != nil:
		spinner.Stop()
		return refusal.New(refusal.CodeUsage, checked.CannotRun.What, checked.CannotRun.Remedy)
	case len(checked.Blockers) > 0:
		spinner.Warn("Guard does not patch images this run: " + strings.TrimSuffix(checked.Blockers[0].What, ".") +
			". " + patchingRemedy(identity.Cloud, checked.Blockers[0], registry))
		options.Guard, options.GuardRegistry = false, ""
	default:
		spinner.Success("The nodes pull from " + registry + ", so Guard can patch into it")
	}
	out.Extra(func() {
		for _, line := range checked.Found {
			out.Dim(line)
		}
	})
	return nil
}

// openRegistryPorts lets the agent and Guard's pods reach each registry the cluster's images come from on its own
// port.
func openRegistryPorts(ctx context.Context, out *ui.Printer, target *kube.Target, docs []setup.Document) {
	registries, err := kube.ImageRegistries(ctx, target)
	if err != nil {
		out.Warn("The images your pods run could not be read, so Guard reaches image registries on ports 80 and " +
			"443 only")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ".")
		return
	}
	if opened := kube.OpenRegistryPorts(docs, registries); len(opened) > 0 {
		out.Info("Network policies let the agent and Guard reach " + strings.Join(opened, ", "))
	}
}

// patchingRemedy says what turns patching on: the blocker's own remedy, or, for a read the sign-in could not make, a
// sign-in that may make it.
func patchingRemedy(cloudName string, blocker cloud.Blocker, registry string) string {
	again := "run this again with --guard --guard-registry " + registry
	remedy := strings.TrimSpace(strings.TrimSuffix(blocker.Remedy, "Nothing has been changed."))
	switch {
	case remedy == "" && cloudName == kube.CloudAWS:
		return "To turn patching on, sign in with aws as someone who may describe the cluster, and " + again
	case remedy == "":
		return "To turn patching on, sign in with az as someone who may read the cluster, its container registries " +
			"and their role assignments, and " + again
	case strings.HasSuffix(remedy, "run this again."):
		return strings.TrimSuffix(remedy, "run this again.") + again
	}
	return remedy + " Then " + again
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
		if identity.Cloud == kube.CloudAzure && options.CloudIdentity == "" {
			runner, input := cloudInput(out, target, identity, occupant, options)
			spinner := out.Spin("Reading what " + providerName(identity.Cloud) + " holds for Guard...")
			g.removal = cloud.PlanGuardOffAKS(ctx, runner, input)
			spinner.Stop()
			g.printRemoval(out)
		}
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
		g.grant, g.removal = cloud.PlanGuardAKS(ctx, runner, input, registries)
	case kube.CloudAWS:
		g.grant, g.removal = cloud.PlanGuardEKS(ctx, runner, input, registries)
	}
	spinner.Stop()
	if occupant.Chart() || !options.Guard {
		// Connect never restarts an agent the chart installed, so it cannot see the agent run without the old
		// registry; and without a checked --guard-registry it does not know the registry the console names. Either
		// way Guard's push access stays.
		g.removal = cloud.Plan{}
	}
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
	g.printRemoval(out)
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

// printRemoval prints the push access Guard no longer uses, which a connect removes once the agent runs.
func (g *guardGrant) printRemoval(out *ui.Printer) {
	printNotes(out, g.removal.Notes)
	if len(g.removal.Steps) == 0 {
		return
	}
	out.Blank()
	out.Plain(fmt.Sprintf("  %d change(s) to make once the agent runs, with %s:", len(g.removal.Steps),
		g.removal.Credential))
	printSteps(out, g.removal.Steps)
}

// removeStalePush removes Guard's push access to the registries it no longer pushes to. The registry Guard patches
// into reaches the agent from the console, not from this install, so connect first waits until every agent pod
// carries a restart made after the install and one is ready, restarting the agent unless restartedAt names such a
// restart; when that cannot be seen, the access stays until the next connect. A removal the cloud refuses leaves the
// access in place, and the connect carries on.
func (g *guardGrant) removeStalePush(ctx context.Context, out *ui.Printer, target *kube.Target,
	restartedAt string) error {
	if g == nil || len(g.removal.Steps) == 0 {
		return nil
	}
	spinner := out.Spin("Waiting for the agent to run without Guard's old registry...")
	var err error
	if restartedAt == "" {
		restartedAt, err = kube.RestartAgent(ctx, target, time.Now())
	}
	restarted := false
	if err == nil {
		restarted, err = kube.WaitForAgentRestart(ctx, target, restartedAt, agentWait)
	}
	switch {
	case ctx.Err() != nil:
		spinner.Stop()
		return ctx.Err()
	case !restarted:
		spinner.Warn("Guard's old push access stays until the next connect")
		if err != nil {
			out.Extra(func() { out.Dim("Reason: " + text.OneLine(err.Error())) })
		}
		return nil
	}
	spinner.Success("The agent runs without Guard's old registry")
	return applySteps(ctx, out, g.removal, g.removal.Pending())
}

// leftovers lists the old Guard access connect could not remove.
func (g *guardGrant) leftovers() []cloud.Leftover {
	if g == nil {
		return nil
	}
	return append(g.grant.Leftovers(), g.removal.Leftovers()...)
}

func cloudInput(out *ui.Printer, target *kube.Target, identity kube.Identity, occupant kube.Occupant,
	options *connectOptions) (*cloud.Runner, cloud.Input) {
	resource, kept := clusterResources(options)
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
	g.removal = cloud.Plan{}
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
