package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	PutBackTitle = "the node pools"

	readyPoll = 10 * time.Second
)

type managedNodegroup struct {
	Name          string `json:"nodegroupName"`
	ScalingConfig struct {
		MinSize     *int `json:"minSize"`
		MaxSize     *int `json:"maxSize"`
		DesiredSize *int `json:"desiredSize"`
	} `json:"scalingConfig"`
}

type autoScalingGroup struct {
	Name            string `json:"AutoScalingGroupName"`
	MinSize         int    `json:"MinSize"`
	MaxSize         int    `json:"MaxSize"`
	DesiredCapacity int    `json:"DesiredCapacity"`
	Instances       []struct {
		ID             string `json:"InstanceId"`
		LifecycleState string `json:"LifecycleState"`
	} `json:"Instances"`
	Tags []struct {
		Key   string `json:"Key"`
		Value string `json:"Value"`
	} `json:"Tags"`
}

func (g autoScalingGroup) tags() map[string]string {
	tags := make(map[string]string, len(g.Tags))
	for _, tag := range g.Tags {
		tags[tag.Key] = tag.Value
	}
	return tags
}

func (g autoScalingGroup) ofCluster(cluster string) bool {
	tags := g.tags()
	if _, managed := tags["eks:nodegroup-name"]; managed {
		return false
	}
	return tags["kubernetes.io/cluster/"+cluster] == "owned" || tags["eks:cluster-name"] == cluster
}

func describeNodegroup(ctx context.Context, runner *Runner, cluster EKSCluster, name string) (managedNodegroup,
	bool, error) {
	var described struct {
		Nodegroup managedNodegroup `json:"nodegroup"`
	}
	err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-nodegroup", "--cluster-name", cluster.Name,
		"--nodegroup-name", name)...), &described)
	if NotFound(err) {
		return managedNodegroup{}, false, nil
	}
	return described.Nodegroup, err == nil, err
}

func describeAutoScalingGroup(ctx context.Context, runner *Runner, cluster EKSCluster, name string) (
	autoScalingGroup, bool, error) {
	var described struct {
		AutoScalingGroups []autoScalingGroup `json:"AutoScalingGroups"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "autoscaling", "describe-auto-scaling-groups",
		"--auto-scaling-group-names", name)...), &described); err != nil {
		return autoScalingGroup{}, false, err
	}
	for _, group := range described.AutoScalingGroups {
		if group.Name == name {
			return group, true, nil
		}
	}
	return autoScalingGroup{}, false, nil
}

// Disconnect is what zoorikctl disconnect changes in the cloud: in step 1 it puts the node pools back as the
// connect record holds them, and in step 3 it removes Zoorik's access. Unrecorded names each pool as it is now when
// the record is gone.
type Disconnect struct {
	PutBack    Plan
	Undo       Plan
	Unrecorded []string
	ready      []readiness
}

type readiness func(ctx context.Context) (int, string, error)

// AwaitReady waits until every pool put back has its machines Ready and every built-in NodePool turned back on is
// Ready. Once that stops moving for kube.ProgressStall, it returns what still waits.
func (d Disconnect) AwaitReady(ctx context.Context, waiting func(string)) ([]string, error) {
	progress := &kube.Progress{}
	for {
		missing, lines := 0, []string(nil)
		for _, probe := range d.ready {
			left, line, err := probe(ctx)
			if err != nil {
				return nil, err
			}
			if left > 0 {
				missing += left
				lines = append(lines, line)
			}
		}
		if missing == 0 {
			return nil, nil
		}
		if progress.Stalled(missing) {
			return lines, nil
		}
		waiting("Waiting for your node pools: " + strings.Join(lines, "; ") + "...")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(readyPoll):
		}
	}
}

func PlanDisconnectAKS(ctx context.Context, runner *Runner, input Input, recorded map[string]string,
	lost bool) Disconnect {
	d := Disconnect{Undo: Plan{Cloud: kube.CloudAzure, Provisioner: PermissionTitle, Credential: azureCredential}}
	cluster, shown, showCommand, ok := signInAKS(ctx, runner, &d.Undo, input, aksRemoval)
	if !ok {
		return d
	}
	d.PutBack = Plan{Cloud: kube.CloudAzure, Provisioner: PutBackTitle, Credential: d.Undo.Credential,
		Cluster: d.Undo.Cluster}
	switch raw := recorded[aksRecordKey]; {
	case lost:
		for _, pool := range shown.pools() {
			line := "Node pool " + pool.Name
			if nodes := pool.nodes(); nodes != "" {
				line += ", " + nodes + " now"
			}
			d.Unrecorded = append(d.Unrecorded, line)
		}
	case raw != "":
		var record aksConnectRecord
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			d.PutBack.block(unreadRecord(aksRecordKey, err))
			break
		}
		d.sizesBackAKS(ctx, runner, input.Target, cluster, shown, showCommand, record, recorded)
		d.putBackAKS(runner, input.Target, cluster, shown, showCommand, record)
	}
	d.openSystemSurge(ctx, input.Target)
	planCleanupAKS(ctx, runner, &d.Undo, cluster, shown)
	return d
}

// sizesBackAKS puts back each machine size zoorikctl set, before the machine counts: AKS takes one change at a time,
// and Zoorik's pod sizes are still in place.
func (d *Disconnect) sizesBackAKS(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster,
	shown aksCluster, showCommand Command, record aksConnectRecord, recorded map[string]string) {
	var changes []sizeChange
	for _, pool := range record.Pools {
		now, exists := shown.pool(pool.Name)
		left, asked := kube.PoolSize(recorded, pool.Name)
		switch {
		case !exists || pool.VMSize == "" || left == "":
		case strings.EqualFold(now.VMSize, pool.VMSize):
			if asked != "" && now.ProvisioningState != poolSucceeded {
				changes = append(changes, sizeBack(cluster, pool, left))
			}
		case strings.EqualFold(now.VMSize, left), strings.EqualFold(now.VMSize, asked):
			changes = append(changes, sizeBack(cluster, pool, now.VMSize))
		default:
			d.PutBack.note("Node pool " + pool.Name + " has machine size " + now.VMSize + " now, not the " + left +
				" zoorikctl left on it, so its size is left as it is.")
		}
	}
	d.PutBack.Steps = append(d.PutBack.Steps, sizeSteps(ctx, runner, target, cluster, showCommand, &d.PutBack,
		changes)...)
}

func sizeBack(cluster AzureCluster, pool aksRecordPool, back string) sizeChange {
	command := "`" + cluster.sizeCommand(pool.Name, pool.VMSize).String() + "`"
	return sizeChange{
		pool:  pool.Name,
		to:    pool.VMSize,
		back:  back,
		title: "Put node pool " + pool.Name + " back to machine size " + pool.VMSize,
		why: "Connect found " + pool.VMSize + " on it, and zoorikctl changed it. Azure starts a machine of the old " +
			"size, moves the pods onto it and removes the other; the old size is no smaller, so everything on it " +
			"fits. This runs before the machine count comes back, as Azure takes one change at a time. " +
			sizeBackOnStop(back),
		tooOld: "Node pool " + pool.Name + " is not put back to machine size " + pool.VMSize + ":",
		next:   command,
		after:  "The rest of disconnect goes on. To put it back yourself, run " + command + ".",
	}
}

func (d *Disconnect) putBackAKS(runner *Runner, target *kube.Target, cluster AzureCluster, shown aksCluster,
	showCommand Command, record aksConnectRecord) {
	for _, pool := range record.Pools {
		now, exists := shown.pool(pool.Name)
		switch {
		case !exists:
			d.PutBack.note("Node pool " + pool.Name + " is gone since connect, so it is not put back.")
		case now.EnableAutoScaling:
			d.PutBack.note("Node pool " + pool.Name + " has its cluster autoscaler on, so it is left as it is.")
		case pool.Autoscaler && !shown.napOn() && pool.MinCount != nil && pool.MaxCount != nil:
			d.PutBack.Steps = append(d.PutBack.Steps, aksAutoscalerBackStep(runner, cluster, showCommand, pool))
		case pool.Count != nil && *pool.Count > 0:
			d.PutBack.Steps = append(d.PutBack.Steps, aksPoolBackStep(runner, cluster, showCommand, now, pool))
			d.ready = append(d.ready, nodesReady(target, "node pool "+pool.Name, kube.AKSPoolLabel+"="+pool.Name,
				*pool.Count))
		}
	}
	inPlaceOfAutoscaler := record.NAPAtConnect == onOff(false)
	if shown.napOn() && (strings.EqualFold(record.DefaultNodePools, napDefaultPoolsAuto) || inPlaceOfAutoscaler) {
		d.PutBack.Steps = append(d.PutBack.Steps, napBuiltInPoolsOnStep(runner, cluster, showCommand,
			inPlaceOfAutoscaler))
		for _, name := range aksBuiltInPools {
			d.ready = append(d.ready, nodePoolReady(target, name))
		}
	}
}

// openSystemSurge opens NodePool system-surge when a connect that died left it closed. NodePool zoorik-system needs no
// opening here, as disconnect deletes it.
func (d *Disconnect) openSystemSurge(ctx context.Context, target *kube.Target) {
	closedSurge := func(ctx context.Context) ([]kube.SystemPool, error) {
		closed, err := kube.ClosedSystemPools(ctx, target)
		return slices.DeleteFunc(closed, func(pool kube.SystemPool) bool {
			return pool.Name != kube.SystemSurgeNodePool
		}), err
	}
	closed, err := closedSurge(ctx)
	if err != nil {
		d.PutBack.note("Whether a connect that stopped part-way left NodePool " + kube.SystemSurgeNodePool +
			" closed to new machines could not be read (" + text.OneLine(err.Error()) + ").")
	}
	for _, pool := range closed {
		d.PutBack.Steps = append(d.PutBack.Steps, Step{
			Title:    "Open NodePool " + pool.Name + " to new machines",
			Why:      "A connect that stopped part-way left it with CPU limit 0. This gives it the limit it had.",
			Commands: []string{target.Kubectl("patch nodepool " + pool.Name + " --type=merge -p '" + pool.OpeningPatch() + "'")},
			Check: func(ctx context.Context) (bool, error) {
				closed, err := closedSurge(ctx)
				return err == nil && len(closed) == 0, err
			},
			Apply: func(ctx context.Context, note func(string)) error {
				return pool.Open(ctx, target)
			},
		})
	}
}

func aksPoolBackStep(runner *Runner, cluster AzureCluster, showCommand Command, now aksPoolProfile,
	pool aksRecordPool) Step {
	count := *pool.Count
	scale := Cmd(azureCLI, "aks", "nodepool", "scale", "--subscription", cluster.Subscription, "--resource-group",
		cluster.ResourceGroup, "--cluster-name", cluster.Name, "--name", pool.Name, "--node-count",
		strconv.Itoa(count), "-o", "none")
	why := fmt.Sprintf("Connect found %d machine(s) on it", count)
	if now.Count != nil {
		why += fmt.Sprintf(", and it has %d now", *now.Count)
	}
	why += "."
	if pool.Autoscaler && pool.MinCount != nil && pool.MaxCount != nil {
		why += fmt.Sprintf(" Its cluster autoscaler, %d to %d at connect, stays off.", *pool.MinCount, *pool.MaxCount)
	}
	return Step{
		Title:    fmt.Sprintf("Put node pool %s back to %d machine(s)", pool.Name, count),
		Why:      why,
		Commands: []string{scale.String()},
		Check: azureReports(runner, showCommand, func(shown aksCluster) bool {
			now, exists := shown.pool(pool.Name)
			return !exists || now.EnableAutoScaling || (now.Count != nil && *now.Count >= count)
		}),
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks nodepool scale is running; Azure usually takes a few minutes")
			return runner.Run(ctx, scale)
		},
	}
}

func aksAutoscalerBackStep(runner *Runner, cluster AzureCluster, showCommand Command, pool aksRecordPool) Step {
	on := cluster.autoscalerOnCommand(pool.Name, *pool.MinCount, *pool.MaxCount)
	return Step{
		Title: fmt.Sprintf("Turn the cluster autoscaler back on for node pool %s, %d to %d machine(s)", pool.Name,
			*pool.MinCount, *pool.MaxCount),
		Why:      "Connect found it on and turned it off. Node auto provisioning is off, so AKS allows it again.",
		Commands: []string{on.String()},
		Check: azureReports(runner, showCommand, func(shown aksCluster) bool {
			now, exists := shown.pool(pool.Name)
			return !exists || now.EnableAutoScaling
		}),
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks nodepool update is running; Azure usually takes a minute or two")
			return runner.Run(ctx, on)
		},
	}
}

func napBuiltInPoolsOnStep(runner *Runner, cluster AzureCluster, showCommand Command,
	inPlaceOfAutoscaler bool) Step {
	update := Cmd(azureCLI, append(append([]string{"aks", "update"}, cluster.selector()...), napDefaultPoolsFlag,
		napDefaultPoolsAuto, "-o", "none")...)
	why := "Connect found them on."
	if inPlaceOfAutoscaler {
		why = "Connect turned node auto provisioning on in place of the cluster autoscaler, so its built-in pools " +
			"add machines in the autoscaler's place."
	}
	return Step{
		Title:    "Switch node auto provisioning's built-in pools " + strings.Join(aksBuiltInPools, " and ") + " back on",
		Why:      why,
		Commands: []string{update.String()},
		Check:    azureReports(runner, showCommand, aksCluster.defaultPoolsOn),
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks update is running; Azure usually takes several minutes")
			return runner.Run(ctx, update)
		},
	}
}

func PlanDisconnectEKS(ctx context.Context, runner *Runner, input Input, recorded map[string]string,
	lost bool) Disconnect {
	d := Disconnect{Undo: Plan{Cloud: kube.CloudAWS, Provisioner: PermissionTitle,
		Credential: "your AWS CLI credentials (aws)"}}
	cluster, _, ok := signInEKS(ctx, runner, &d.Undo, input, eksRemoval)
	if !ok {
		return d
	}
	d.PutBack = Plan{Cloud: kube.CloudAWS, Provisioner: PutBackTitle, Credential: d.Undo.Credential,
		Cluster: d.Undo.Cluster}
	switch raw := recorded[eksRecordKey]; {
	case lost:
		d.unrecordedEKS(ctx, runner, cluster)
	case raw != "":
		var record eksConnectRecord
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			d.PutBack.block(unreadRecord(eksRecordKey, err))
			break
		}
		d.putBackEKS(ctx, runner, input.Target, cluster, record)
	}
	planCleanupEKS(ctx, runner, &d.Undo, cluster, input.Occupant)
	return d
}

func (d *Disconnect) unrecordedEKS(ctx context.Context, runner *Runner, cluster EKSCluster) {
	groups, autoscaling, err := readNodeGroups(ctx, runner, cluster)
	if err != nil {
		d.PutBack.note("AWS would not list the node groups of " + cluster.ARN() + ": " + text.OneLine(err.Error()))
		return
	}
	for _, group := range groups {
		line := "Node group " + group.Name
		if desired := group.ScalingConfig.DesiredSize; desired != nil {
			line += fmt.Sprintf(", %d machine(s) now", *desired)
		}
		d.Unrecorded = append(d.Unrecorded, line)
	}
	for _, group := range autoscaling {
		d.Unrecorded = append(d.Unrecorded, fmt.Sprintf("Auto Scaling group %s, %d machine(s) now", group.Name,
			group.DesiredCapacity))
	}
}

func (d *Disconnect) putBackEKS(ctx context.Context, runner *Runner, target *kube.Target, cluster EKSCluster,
	record eksConnectRecord) {
	unread := func(what string, err error) {
		d.PutBack.block("AWS would not describe the "+what+": "+text.OneLine(err.Error()), "Check that your "+
			"credentials may describe it, and run this disconnect again. Nothing has been changed.")
	}
	for _, group := range record.NodeGroups {
		if group.MinSize == nil || group.MaxSize == nil || group.DesiredSize == nil {
			continue
		}
		now, exists, err := describeNodegroup(ctx, runner, cluster, group.Name)
		switch {
		case err != nil:
			unread("node group "+group.Name, err)
			return
		case !exists:
			d.PutBack.note("Node group " + group.Name + " is gone since connect, so it is not put back.")
			continue
		}
		d.PutBack.Steps = append(d.PutBack.Steps, nodegroupBackStep(runner, cluster, now, group))
		if *group.DesiredSize > 0 {
			d.ready = append(d.ready, nodesReady(target, "node group "+group.Name,
				kube.EKSNodeGroupLabel+"="+group.Name, *group.DesiredSize))
		}
	}
	for _, group := range record.AutoscalingGroups {
		now, exists, err := describeAutoScalingGroup(ctx, runner, cluster, group.Name)
		switch {
		case err != nil:
			unread("Auto Scaling group "+group.Name, err)
			return
		case !exists:
			d.PutBack.note("Auto Scaling group " + group.Name + " is gone since connect, so it is not put back.")
			continue
		}
		d.PutBack.Steps = append(d.PutBack.Steps, autoScalingGroupBackStep(runner, cluster, now, group))
		if group.DesiredCapacity > 0 {
			d.ready = append(d.ready, instancesReady(runner, target, cluster, group.Name, group.DesiredCapacity))
		}
	}
	if mode := record.AutoMode; mode != nil && len(mode.NodePools) > 0 {
		d.PutBack.Steps = append(d.PutBack.Steps, autoModeBuiltInPoolsOnStep(runner, cluster, *mode))
		for _, name := range mode.NodePools {
			d.ready = append(d.ready, nodePoolReady(target, name))
		}
	}
}

// backSize keeps machines added since connect, up to the maximum connect found.
func backSize(recorded, now, maximum int) int {
	return min(max(recorded, now), maximum)
}

func nodegroupBackStep(runner *Runner, cluster EKSCluster, now managedNodegroup, group eksRecordGroup) Step {
	minimum, maximum, desired := *group.MinSize, *group.MaxSize, *group.DesiredSize
	update := func(now managedNodegroup) Command {
		size := desired
		if now.ScalingConfig.DesiredSize != nil {
			size = backSize(desired, *now.ScalingConfig.DesiredSize, maximum)
		}
		return Cmd(awsCLI, awsArgs(cluster, "eks", "update-nodegroup-config", "--cluster-name", cluster.Name,
			"--nodegroup-name", group.Name, "--scaling-config", fmt.Sprintf("minSize=%d,maxSize=%d,desiredSize=%d",
				minimum, maximum, size))...)
	}
	back := func(ctx context.Context) (bool, error) {
		now, exists, err := describeNodegroup(ctx, runner, cluster, group.Name)
		if err != nil || !exists {
			return !exists && err == nil, err
		}
		config := now.ScalingConfig
		return config.MinSize != nil && *config.MinSize == minimum && config.MaxSize != nil &&
			*config.MaxSize == maximum && config.DesiredSize != nil && *config.DesiredSize >= desired, nil
	}
	return Step{
		Title: fmt.Sprintf("Put node group %s back to minimum %d, maximum %d and %d machine(s)", group.Name, minimum,
			maximum, desired),
		Why: fmt.Sprintf("Connect found it so. It has minimum %s and %s machine(s) now.",
			sizeOf(now.ScalingConfig.MinSize), sizeOf(now.ScalingConfig.DesiredSize)),
		Commands: []string{update(now).String()},
		Check:    back,
		Apply: func(ctx context.Context, note func(string)) error {
			now, exists, err := describeNodegroup(ctx, runner, cluster, group.Name)
			if err != nil || !exists {
				return err
			}
			if err := runner.Run(ctx, update(now)); err != nil {
				return err
			}
			note("EKS is updating the node group; it usually takes a minute")
			done, err := waitFor(ctx, func() (bool, error) { return back(ctx) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("EKS did not put node group %s back within %s; run this disconnect again",
					group.Name, crdWait)
			}
			return nil
		},
	}
}

func autoScalingGroupBackStep(runner *Runner, cluster EKSCluster, now autoScalingGroup,
	group eksRecordAutoScalingGroup) Step {
	update := func(now autoScalingGroup) Command {
		return Cmd(awsCLI, awsArgs(cluster, "autoscaling", "update-auto-scaling-group", "--auto-scaling-group-name",
			group.Name, "--min-size", strconv.Itoa(group.MinSize), "--max-size", strconv.Itoa(group.MaxSize),
			"--desired-capacity", strconv.Itoa(backSize(group.DesiredCapacity, now.DesiredCapacity,
				group.MaxSize)))...)
	}
	return Step{
		Title: fmt.Sprintf("Put Auto Scaling group %s back to minimum %d, maximum %d and %d machine(s)", group.Name,
			group.MinSize, group.MaxSize, group.DesiredCapacity),
		Why: fmt.Sprintf("Connect found it so. It has minimum %d and %d machine(s) now.", now.MinSize,
			now.DesiredCapacity),
		Commands: []string{update(now).String()},
		Check: func(ctx context.Context) (bool, error) {
			now, exists, err := describeAutoScalingGroup(ctx, runner, cluster, group.Name)
			return err == nil && (!exists || (now.MinSize == group.MinSize && now.MaxSize == group.MaxSize &&
				now.DesiredCapacity >= group.DesiredCapacity)), err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			now, exists, err := describeAutoScalingGroup(ctx, runner, cluster, group.Name)
			if err != nil || !exists {
				return err
			}
			return runner.Run(ctx, update(now))
		},
	}
}

func autoModeBuiltInPoolsOnStep(runner *Runner, cluster EKSCluster, mode eksRecordAutoMode) Step {
	update := autoModeBuiltInPoolsCommand(cluster, mode.NodeRoleArn, mode.NodePools)
	on := autoModeRuns(runner, cluster, mode.NodePools)
	return Step{
		Title: "Switch EKS Auto Mode's built-in pools " + strings.Join(mode.NodePools, " and ") + " back on",
		Why: "Connect found them on, with the node role " + mode.NodeRoleArn + ". EKS takes compute, load " +
			"balancing and block storage together, so the last two are stated on, as they are.",
		Commands: []string{update.String()},
		Check:    on,
		Apply: func(ctx context.Context, note func(string)) error {
			if err := runner.Run(ctx, update); err != nil {
				return err
			}
			note("EKS is updating the cluster; it usually takes a few minutes")
			done, err := waitFor(ctx, func() (bool, error) { return on(ctx) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("EKS did not switch the built-in pools of %s back on within %s; run this "+
					"disconnect again", cluster.Name, crdWait)
			}
			return nil
		},
	}
}

func sizeOf(size *int) string {
	if size == nil {
		return "no"
	}
	return strconv.Itoa(*size)
}

func nodesReady(target *kube.Target, what, selector string, want int) readiness {
	return func(ctx context.Context) (int, string, error) {
		ready, err := kube.ReadyNodes(ctx, target, selector)
		return max(want-ready, 0), fmt.Sprintf("%s has %d of %d machine(s) Ready", what, ready, want), err
	}
}

func instancesReady(runner *Runner, target *kube.Target, cluster EKSCluster, name string, want int) readiness {
	return func(ctx context.Context) (int, string, error) {
		group, exists, err := describeAutoScalingGroup(ctx, runner, cluster, name)
		if err != nil || !exists {
			return 0, "", err
		}
		var instances []string
		for _, instance := range group.Instances {
			if instance.LifecycleState == "InService" {
				instances = append(instances, instance.ID)
			}
		}
		ready, err := kube.ReadyInstances(ctx, target, instances)
		return max(want-ready, 0), fmt.Sprintf("Auto Scaling group %s has %d of %d machine(s) Ready", name, ready,
			want), err
	}
}

func nodePoolReady(target *kube.Target, name string) readiness {
	return func(ctx context.Context) (int, string, error) {
		ready, err := kube.NodePoolReady(ctx, target, name)
		if err != nil || ready {
			return 0, "", err
		}
		return 1, "NodePool " + name + " is not Ready", nil
	}
}

func unreadRecord(key string, err error) (string, string) {
	return "The connect record's " + key + " cannot be read: " + text.OneLine(err.Error()),
		"Put the node pools back yourself, then delete the ConfigMap " + kube.AgentNamespace + "/" +
			kube.ConnectRecordName + " and run this disconnect again. Nothing has been changed."
}
