package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

const connectAgain = "Run zoorikctl cluster connect again once this is fixed."

// nodeManager carries the connect token's Node optimization choice from the plan to the switch-off of the built-in
// pools. answer is empty when the plan could not be read: then no record is written and nothing changes in the cloud.
type nodeManager struct {
	plan       cloud.Plan
	grant      cloud.NodeDeletion
	answer     string
	grantKept  bool
	binding    *cloud.Binding
	unfinished bool
}

func askNodeManager(ctx context.Context, s *session, target *kube.Target, identity kube.Identity,
	occupant kube.Occupant, options *connectOptions, nodeOptimization bool) (*nodeManager, error) {
	manager := &nodeManager{}
	if identity.Cloud == kube.CloudLocal {
		return manager, nil
	}
	out := s.out
	out.Section("Machines")
	var resource, kept *kube.ClusterResource
	if options.ClusterResourceGiven {
		resource = clusterResourceOf(options.ClusterResourceID)
	} else {
		kept = clusterResourceOf(options.ClusterResourceID)
	}
	if identity.Cloud == kube.CloudAzure && !options.DryRun {
		if err := openSystemPools(ctx, out, target); err != nil {
			return manager, manager.unread(ctx, out, target, err)
		}
	}
	name := text.OrText(clusterNameFor(options, target), "this cluster")
	if !nodeOptimization {
		// The read matches the cloud cluster your sign-in sees, so connect still pins it for the agent.
		if options.CloudIdentity == "" {
			manager.grant = planNodeDeletion(ctx, out, target, identity, resource, kept, occupant.CloudIdentityClientID)
		}
		out.Info("Node optimization is off, so Zoorik does not run the machines of " + name)
		out.Detail("Nothing changes in the cloud. To turn it on, connect again from the console with Node " +
			"optimization on.")
		manager.answer = kube.AnswerNo
		return manager, nil
	}
	found, err := kube.DetectAutoprovisioner(ctx, target)
	if err != nil {
		return manager, manager.unread(ctx, out, target, err)
	}
	manager.plan = planProvisioner(ctx, out, target, identity, found, resource, kept)
	plan := &manager.plan
	out.Extra(func() {
		if plan.Cluster != "" {
			out.Field("Cloud cluster", plan.Cluster)
		}
		for _, line := range plan.Found {
			out.Dim(line)
		}
	})
	if blocker := plan.CannotRun; blocker != nil {
		out.Warn(blocker.What + " doesn't support node auto provisioning, so Zoorik does not run the machines")
		out.Detail("Fix: " + blocker.Remedy)
		out.Detail("The cluster autoscaler stays on, and Zoorik still sizes pods.")
		manager.answer = kube.AnswerNo
		return manager, nil
	}
	if len(plan.Blockers) > 0 {
		printNotes(out, plan.Notes)
		return manager, manager.unread(ctx, out, target, planBlocked(*plan))
	}
	if options.CloudIdentity == "" {
		manager.grant = planNodeDeletion(ctx, out, target, identity, resource, kept, occupant.CloudIdentityClientID)
		out.Extra(func() {
			for _, line := range manager.grant.Found {
				out.Dim(line)
			}
		})
		if len(manager.grant.Blockers) > 0 {
			printNotes(out, manager.grant.Notes)
			return manager, manager.unread(ctx, out, target, planBlocked(manager.grant.Plan))
		}
		if err := checkSteps(ctx, out, &manager.grant.Plan); err != nil {
			return manager, manager.unread(ctx, out, target, err)
		}
	}
	if err := checkSteps(ctx, out, plan); err != nil {
		return manager, manager.unread(ctx, out, target, err)
	}
	pinned, err := manager.pinnedPods(ctx, target)
	if err != nil {
		return manager, manager.unread(ctx, out, target, err)
	}

	out.Blank()
	out.Info("Node optimization is on, so Zoorik runs the machines of " + name)
	out.Detail(plan.Summary)
	out.Extra(func() {
		printNotes(out, plan.Notes)
		printNotes(out, manager.grant.Notes)
	})
	steps := append(append([]cloud.Step{}, manager.grant.Steps...), plan.Steps...)
	if plan.SwitchOff != nil {
		steps = append(steps, plan.SwitchOff(pinnedPools(pinned))...)
	}
	all := cloud.Plan{Credential: plan.Credential, Steps: steps}
	printSetupPlan(out, all)
	manager.printPinned(out, pinned)
	if options.DryRun {
		manager.grantKept = true
		return manager, nil
	}

	manager.answer = kube.AnswerYes
	manager.grantKept = true
	if pending := manager.grant.Pending(); len(pending) > 0 {
		if err := applySteps(ctx, out, manager.grant.Plan, pending); err != nil {
			return manager, err
		}
	}
	if manager.binding, err = bindNodeDeletion(ctx, manager.grant); err != nil {
		return manager, err
	}
	out.Success("Zoorik may now run the machines in " + name + ".")
	if manager.binding != nil {
		out.Extra(func() { out.Detail("Through " + manager.binding.Via + ": " + manager.binding.Identity + ".") })
	}
	return manager, nil
}

// leftovers lists the old Zoorik access that a delete lock kept connect from removing.
func (m *nodeManager) leftovers() []cloud.Leftover {
	return append(m.grant.Plan.Leftovers(), m.plan.Leftovers()...)
}

// openSystemPools opens the pools that a connect which died during a machine-size change left closed.
func openSystemPools(ctx context.Context, out *ui.Printer, target *kube.Target) error {
	closed, err := kube.ClosedSystemPools(ctx, target)
	if err != nil {
		return err
	}
	if err := kube.OpenSystemPools(ctx, target, closed); err != nil {
		out.Warn(err.Error())
		return nil
	}
	for _, pool := range closed {
		out.Success("NodePool " + pool.Name + " is open to new machines again, after a connect that stopped part-way")
	}
	return nil
}

func (m *nodeManager) unread(ctx context.Context, out *ui.Printer, target *kube.Target, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	answer, readErr := kube.ConnectRecordAnswer(ctx, target)
	if readErr != nil {
		return readErr
	}
	out.Warn("Zoorik does not run the machines yet: " + whatOf(err))
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	out.Detail("The install goes ahead, and nothing changes in the cloud. " + connectAgain)
	m.grantKept = answer == kube.AnswerYes
	m.unfinished = true
	return nil
}

func (m *nodeManager) record(ctx context.Context, target *kube.Target) error {
	if m.answer == "" {
		return nil
	}
	blocker := ""
	if m.plan.CannotRun != nil {
		blocker = m.plan.CannotRun.What
	}
	granted := m.answer == kube.AnswerYes && m.grant.HoldsGranted()
	role := ""
	if granted {
		role = m.grant.ProvisionerRole()
	}
	err := kube.WriteConnectRecord(ctx, target, kube.ConnectRecord{Answer: m.answer, Blocker: blocker,
		Key: m.plan.RecordKey, Pools: m.plan.RecordPools, Holds: granted, ProvisionerRole: role}, time.Now())
	if err != nil {
		return refusal.Wrap(refusal.CodeApply, err, "The connect record "+kube.AgentNamespace+"/"+
			kube.ConnectRecordName+" could not be written.", "No node pool or provisioner has been changed. Run this "+
			"again.")
	}
	return nil
}

func (m *nodeManager) provision(ctx context.Context, out *ui.Printer) {
	pending := m.plan.Pending()
	if m.answer != kube.AnswerYes || len(pending) == 0 {
		return
	}
	out.Section("Set Up " + m.plan.Provisioner)
	if err := applySteps(ctx, out, m.plan, pending); err != nil {
		m.stopped(out, err)
	}
}

// finish waits for Coral's pools and then switches off the built-in pools. A rerun of connect carries on here.
func (m *nodeManager) finish(ctx context.Context, out *ui.Printer, target *kube.Target, expiresAt string) {
	if m.answer != kube.AnswerYes || m.unfinished {
		return
	}
	if err := kube.MarkProvisionerReady(ctx, target); err != nil {
		out.Warn("The connect record could not be marked ready: " + text.OneLine(err.Error()))
		out.Detail("Coral sets up zoorik once it is. " + connectAgain)
		m.unfinished = true
		return
	}
	if m.plan.SwitchOff == nil {
		return
	}
	pools := coralPools(m.plan.Cloud)
	deadline, _ := time.Parse(time.RFC3339, expiresAt)
	what, is := "NodePool "+pools[0], "is"
	if len(pools) > 1 {
		what, is = "NodePools "+strings.Join(pools, " and "), "are"
	}
	spinner := out.Spin("Waiting for " + what + " to be Ready, the copy-first gate to hold and the agent to check the " +
		"apps...")
	ready, err := kube.AwaitSwitchOff(ctx, target, pools, deadline)
	switch {
	case err != nil:
		spinner.Warn("Whether " + what + " " + is + " Ready, the copy-first gate holds and the agent has checked the " +
			"apps could not be read: " + text.OneLine(err.Error()))
	case !ready:
		spinner.Warn(what + " " + is + " not Ready, the copy-first gate does not hold yet, or the agent has not checked " +
			"the apps")
	default:
		spinner.Success(what + " " + is + " Ready, the copy-first gate holds, and the agent has checked the apps")
	}
	if err != nil || !ready {
		out.Detail("The built-in pools " + strings.Join(m.plan.BuiltIn, " and ") + " stay on. Running zoorikctl " +
			"cluster connect again carries on from here.")
		m.unfinished = true
		return
	}
	pinned, err := m.pinnedPods(ctx, target)
	if err != nil {
		out.Warn("Which apps need the built-in pools could not be read: " + text.OneLine(err.Error()))
		out.Detail("The built-in pools stay on. " + connectAgain)
		m.unfinished = true
		return
	}
	m.printPinned(out, pinned)
	steps := m.plan.SwitchOff(pinnedPools(pinned))
	if len(steps) == 0 {
		return
	}
	if err := applySteps(ctx, out, cloud.Plan{Provisioner: m.plan.Provisioner, Steps: steps}, steps); err != nil {
		m.stopped(out, err)
	}
}

func (m *nodeManager) stopped(out *ui.Printer, err error) {
	out.Warn(whatOf(err))
	if cause := causeOf(err); cause != whatOf(err) {
		out.Dim(cause)
	}
	var refused *refusal.Refusal
	if errors.As(err, &refused) && refused.Next != "" {
		out.Detail(refused.Next)
	}
	m.unfinished = true
}

func (m *nodeManager) pinnedPods(ctx context.Context, target *kube.Target) (map[string][]string, error) {
	if m.plan.SwitchOff == nil {
		return nil, nil
	}
	return kube.PinnedPods(ctx, target, m.plan.BuiltIn, coralPools(m.plan.Cloud))
}

func coralPools(cloudName string) []string {
	if cloudName == kube.CloudAzure {
		return []string{kube.CoralNodePool, kube.CoralSystemNodePool}
	}
	return []string{kube.CoralNodePool}
}

func pinnedPools(pinned map[string][]string) []string {
	pools := make([]string, 0, len(pinned))
	for pool := range pinned {
		pools = append(pools, pool)
	}
	sort.Strings(pools)
	return pools
}

func (m *nodeManager) printPinned(out *ui.Printer, pinned map[string][]string) {
	for _, pool := range pinnedPools(pinned) {
		if out.Quiet() {
			out.Detail(fmt.Sprintf("The built-in pool %s stays on: %d app(s) are pinned to it or can't move without "+
				"stopping. --verbose lists them.", pool, len(pinned[pool])))
		}
		out.Extra(func() {
			out.Detail("The built-in pool " + pool + " stays on while apps are pinned to it or can't move without " +
				"stopping: " + strings.Join(pinned[pool], ", ") + ".")
		})
	}
	if len(pinned) > 0 && m.plan.Cloud == kube.CloudAzure {
		out.Extra(func() {
			out.Detail("AKS switches " + strings.Join(m.plan.BuiltIn, " and ") + " off only together, so one keeps " +
				"both on.")
		})
	}
}
