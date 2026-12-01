package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	// azureResizeVersion is the first Azure CLI that changes a scale-set pool's machine size in place.
	azureResizeVersion = "2.93.0"

	azureSKUsVersion = "2021-07-01"

	priceListWait = 30 * time.Second

	monthHours = 730

	scaleSetPool = "VirtualMachineScaleSets"

	poolSucceeded = "Succeeded"

	poolFailed = "Failed"

	poolCanceled = "Canceled"

	systemCores = 2

	systemMemoryGB = 4

	totalCores = "cores"

	openWait = 30 * time.Second

	heldMeanwhile = "Meanwhile node auto provisioning adds no system machine."
)

var (
	azurePriceList = "https://prices.azure.com/api/retail/prices"

	settlePoll = crdPoll

	unreadWait = crdWait

	systemPodsWait = 2 * time.Minute
)

// vmSize is a VM size as Azure sells it to the subscription in the cluster's region. blocked lists the zones it is
// not sold in, and closed says it is not sold in the region at all.
type vmSize struct {
	name         string
	family       string
	zones        []string
	blocked      []string
	closed       bool
	capabilities map[string]string
}

func (s vmSize) number(capability string) float64 {
	value, _ := strconv.ParseFloat(s.capabilities[capability], 64)
	return value
}

func (s vmSize) has(capability string) bool {
	return strings.EqualFold(s.capabilities[capability], "True")
}

func (s vmSize) set(capability string) []string {
	var values []string
	for _, value := range strings.Split(s.capabilities[capability], ",") {
		if value = strings.TrimSpace(value); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func (s vmSize) vcpus() int {
	return int(s.number("vCPUs"))
}

// cores counts what a constrained-core size gives its machine; Azure's quota counts its vCPUs.
func (s vmSize) cores() int {
	if available := int(s.number("vCPUsAvailable")); available > 0 {
		return available
	}
	return s.vcpus()
}

func (s vmSize) memoryGB() float64 {
	return s.number("MemoryGB")
}

func (s vmSize) architecture() string {
	return s.capabilities["CpuArchitectureType"]
}

func (s vmSize) diskControllers() []string {
	if controllers := s.set("DiskControllerTypes"); len(controllers) > 0 {
		return controllers
	}
	return []string{"SCSI"}
}

func (s vmSize) soldIn(zones []string) bool {
	return !s.closed && within(zones, s.zones) && !slices.ContainsFunc(zones, func(zone string) bool {
		return slices.Contains(s.blocked, zone)
	})
}

func within(wanted, held []string) bool {
	return !slices.ContainsFunc(wanted, func(one string) bool { return !slices.Contains(held, one) })
}

// sizeMarket is what Azure sells in the region: the sizes, the Linux pay-as-you-go prices an hour and the quota
// left. Every key is in lower case.
type sizeMarket struct {
	sizes  map[string]vmSize
	prices map[string]float64
	left   map[string]int
}

func (m sizeMarket) monthlySaving(from, to string) float64 {
	return (m.prices[strings.ToLower(from)] - m.prices[strings.ToLower(to)]) * monthHours
}

// sizeChange moves a pool to the size to, and to the size back if Azure stops part-way. from is the size connect
// finds on the pool, and empty at disconnect, which holds no pool from adding a machine: Coral's go right after it.
type sizeChange struct {
	pool   string
	from   string
	to     string
	back   string
	title  string
	why    string
	after  string
	tooOld string
	next   string
}

func (p aksPoolProfile) machines() int {
	if p.Count == nil {
		return 0
	}
	return *p.Count
}

func (p aksPoolProfile) runs(size string) bool {
	return strings.EqualFold(p.VMSize, size) && p.ProvisioningState == poolSucceeded
}

// stopped says that Azure ended the pool's last change part-way.
func (p aksPoolProfile) stopped() bool {
	return p.ProvisioningState == poolFailed || p.ProvisioningState == poolCanceled
}

func (p aksPoolProfile) settled() bool {
	return p.ProvisioningState == poolSucceeded || p.stopped()
}

func surgeMachines(pool aksPoolProfile) int {
	surge := pool.UpgradeSettings.MaxSurge
	if surge == "" {
		return 1
	}
	share, percent := strings.CutSuffix(surge, "%")
	machines, _ := strconv.Atoi(share)
	if machines == 0 {
		return 0
	}
	if percent {
		machines = int(math.Ceil(float64(pool.machines()*machines) / 100))
	}
	return max(min(machines, pool.machines()), 1)
}

type sizeAction int

const (
	leaveSize sizeAction = iota
	finishSize
	findSize
)

// systemPool is a System pool with what the connect record holds of it, if it is there: the size zoorikctl left on it,
// or connect found, and the one it asked Azure for since.
type systemPool struct {
	aksPoolProfile
	recorded *aksRecordPool
	left     string
	asked    string
}

// sizeCase says what connect does with a System pool's machine size, and why it leaves it.
func sizeCase(pool systemPool) (sizeAction, string) {
	switch {
	case pool.recorded != nil && pool.recorded.VMSize == "":
		return leaveSize, ""
	case pool.asked != "" && strings.EqualFold(pool.VMSize, pool.asked) && pool.ProvisioningState != poolSucceeded:
		return finishSize, ""
	case pool.Type != scaleSetPool:
		return leaveSize, "its type is " + pool.Type + ", and only scale-set pools change size in place"
	case pool.windows():
		return leaveSize, "it runs Windows"
	case pool.ProvisioningState != poolSucceeded:
		return leaveSize, "Azure reports it " + pool.ProvisioningState + ", not " + poolSucceeded
	case surgeMachines(pool.aksPoolProfile) == 0:
		return leaveSize, "its max surge is 0, and Azure needs an extra machine to change the size"
	case pool.ScaleSetPriority == "Spot":
		return leaveSize, "it runs spot machines"
	case pool.CapacityReservationGroupID != "":
		return leaveSize, "it uses a capacity reservation group"
	case pool.HostGroupID != "":
		return leaveSize, "it runs on a dedicated host group"
	case pool.recorded != nil && !strings.EqualFold(pool.VMSize, pool.left) && !strings.EqualFold(pool.VMSize, pool.asked):
		return leaveSize, "zoorikctl left " + pool.left + " on it, and someone has changed it since"
	}
	return findSize, ""
}

func unswappable(pool aksPoolProfile, region string, market sizeMarket) string {
	current, listed := market.sizes[strings.ToLower(pool.VMSize)]
	switch {
	case !listed:
		return "Azure does not list " + pool.VMSize + " in " + region + " for this subscription"
	case current.architecture() != "x64":
		return "it runs " + current.architecture() + " machines, and zoorikctl changes only x64 pools"
	case current.number("GPUs") > 0:
		return "it runs GPU machines"
	case market.prices[strings.ToLower(pool.VMSize)] == 0:
		return "Azure's price list has no Linux pay-as-you-go price for " + pool.VMSize + " in " + region
	}
	return ""
}

// replaces says that Azure can put to in place of current on the pool's machines, and current back later, and that
// the pool keeps what it has. The disk controllers are the same on both, as a pool that reached an NVMe size cannot go
// back to an old SCSI one. PremiumIO is too, as AKS picks the OS disk's class, and its price, by it.
func replaces(pool aksPoolProfile, current, to vmSize, volumes int) bool {
	name := strings.ToLower(to.name)
	switch {
	case !to.soldIn(pool.AvailabilityZones), to.architecture() != "x64", to.number("GPUs") > 0,
		strings.HasPrefix(name, "standard_b"), strings.HasSuffix(name, "_promo"),
		to.cores() < systemCores, to.memoryGB() < systemMemoryGB,
		to.cores() > current.cores(), to.memoryGB() > current.memoryGB(),
		!within(current.set("HyperVGenerations"), to.set("HyperVGenerations")),
		!within(current.diskControllers(), to.diskControllers()),
		!within(to.diskControllers(), current.diskControllers()),
		to.has("PremiumIO") != current.has("PremiumIO"),
		to.has("TrustedLaunchDisabled") && !current.has("TrustedLaunchDisabled"),
		to.capabilities["ConfidentialComputingType"] != current.capabilities["ConfidentialComputingType"],
		to.number("MaxDataDiskCount") < float64(volumes):
		return false
	}
	for _, capability := range []string{"AcceleratedNetworkingEnabled", "EncryptionAtHostSupported"} {
		if current.has(capability) && !to.has(capability) {
			return false
		}
	}
	if pool.OSDiskType != "Ephemeral" && pool.KubeletDiskType != "Temporary" {
		return true
	}
	for _, capability := range []string{"CachedDiskBytes", "MaxResourceVolumeMB", "NvmeDiskSizeInMiB"} {
		if to.number(capability) < current.number(capability) {
			return false
		}
	}
	return to.has("EphemeralOSDiskSupported")
}

// cheaperSize is the cheapest size that can take the place of the pool's: one with the same CPU and memory, or,
// with smaller, any that everything on the pool's machines fits on. Its family's quota holds every machine; the
// region's already counts those running.
func cheaperSize(pool aksPoolProfile, market sizeMarket, load kube.PoolLoad, smaller bool) (vmSize, bool) {
	current := market.sizes[strings.ToLower(pool.VMSize)]
	surge := surgeMachines(pool)
	var best vmSize
	for key, to := range market.sizes {
		price, priced := market.prices[key]
		if !priced || math.Round(market.monthlySaving(pool.VMSize, to.name)*100) < 1 ||
			market.left[strings.ToLower(to.family)] < (pool.machines()+surge)*to.vcpus() ||
			market.left[totalCores] < surge*to.vcpus() ||
			!replaces(pool, current, to, load.Volumes) {
			continue
		}
		if !sameShape(current, to) {
			if _, _, fit := fits(pool, current, to, load); !smaller || !fit {
				continue
			}
		}
		lowest := market.prices[strings.ToLower(best.name)]
		if best.name == "" || price < lowest || (price == lowest && to.name < best.name) {
			best = to
		}
	}
	return best, best.name != ""
}

func sameShape(current, to vmSize) bool {
	return to.cores() == current.cores() && to.memoryGB() == current.memoryGB()
}

// fits says whether everything on the pool's machines fits on one machine of size to, and the CPU (millicores) and
// memory (bytes) that machine offers: AKS's formula, less what the formula overstates on the machines running now.
func fits(pool aksPoolProfile, current, to vmSize, load kube.PoolLoad) (int64, int64, bool) {
	if pool.MaxPods == nil || load.Machines < 1 || load.Pods > *pool.MaxPods {
		return 0, 0, false
	}
	nowCPU, nowMemory, nowKnown := aksAllocatable(current.cores(), current.memoryGB(), *pool.MaxPods)
	toCPU, toMemory, toKnown := aksAllocatable(to.cores(), to.memoryGB(), *pool.MaxPods)
	if !nowKnown || !toKnown {
		return 0, 0, false
	}
	offerCPU := toCPU - max(nowCPU-load.AllocatableMilliCPU, 0)
	offerMemory := toMemory - max(nowMemory-load.AllocatableMemory, 0)
	return offerCPU, offerMemory, load.MilliCPU <= offerCPU && load.Memory <= offerMemory
}

var aksReservedMilliCPU = []struct{ cores, milliCPU int }{{1, 60}, {2, 100}, {4, 140}, {8, 180}, {16, 260}, {32, 420},
	{64, 740}}

// aksAllocatable is what a machine offers its pods after AKS's own reservations, from Kubernetes 1.29 on:
// https://learn.microsoft.com/en-us/azure/aks/node-resource-reservations
func aksAllocatable(cores int, memoryGB float64, maxPods int) (int64, int64, bool) {
	for _, reserved := range aksReservedMilliCPU {
		if cores <= reserved.cores {
			total := int64(memoryGB * (1 << 30))
			kept := min(int64(20*maxPods+50)<<20, total/4) + 100<<20
			return int64(cores*1000 - reserved.milliCPU), total - kept, true
		}
	}
	return 0, 0, false
}

func systemSizeSteps(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster, shown aksCluster,
	showCommand Command, plan *Plan) []Step {
	recorded, _, err := kube.RecordedPools(ctx, target)
	var record aksConnectRecord
	if raw := recorded[aksRecordKey]; err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &record)
	}
	if err != nil {
		plan.note(sizeUnread("the connect record", err))
		return nil
	}
	var changes []sizeChange
	var candidates []systemPool
	for _, pool := range shown.pools() {
		if pool.Mode != aksSystemMode {
			continue
		}
		system := systemPool{aksPoolProfile: pool, recorded: record.pool(pool.Name)}
		system.left, system.asked = kube.PoolSize(recorded, pool.Name)
		if system.left == "" && system.recorded != nil {
			system.left = system.recorded.VMSize
		}
		switch action, reason := sizeCase(system); {
		case action == findSize:
			candidates = append(candidates, system)
		case action == finishSize:
			changes = append(changes, finishChange(system))
		case reason != "":
			plan.note(sizeKept(pool, reason))
		}
	}
	if len(candidates) > 0 {
		changes = append(changes, cheaperChanges(ctx, runner, target, cluster, shown.Location, candidates, plan)...)
	}
	return sizeSteps(ctx, runner, target, cluster, showCommand, plan, changes)
}

func cheaperChanges(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster, region string,
	candidates []systemPool, plan *Plan) []sizeChange {
	market, unread, err := readSizeMarket(ctx, runner, cluster, region)
	if err != nil {
		plan.note(sizeUnread(unread, err))
		return nil
	}
	var changes []sizeChange
	for _, pool := range candidates {
		if reason := unswappable(pool.aksPoolProfile, region, market); reason != "" {
			plan.note(sizeKept(pool.aksPoolProfile, reason))
			continue
		}
		load, err := kube.AKSPoolLoad(ctx, target, pool.Name)
		if err != nil {
			plan.note(sizeUnread("the pods on node pool "+pool.Name, err))
			continue
		}
		if load.Budget != "" {
			plan.note(sizeKept(pool.aksPoolProfile, "the PodDisruptionBudget "+load.Budget+" lets none of its pods leave"))
			continue
		}
		smaller := pool.recorded != nil && load.Sized
		if to, found := cheaperSize(pool.aksPoolProfile, market, load, smaller); found {
			changes = append(changes, cheaperChange(pool, to, market, load, region))
		}
	}
	return changes
}

func (r aksConnectRecord) pool(name string) *aksRecordPool {
	for i := range r.Pools {
		if r.Pools[i].Name == name {
			return &r.Pools[i]
		}
	}
	return nil
}

func sizeKept(pool aksPoolProfile, reason string) string {
	return "System node pool " + pool.Name + " keeps its machine size " + pool.VMSize + ": " + reason + "."
}

func sizeUnread(what string, err error) string {
	return "The system pool keeps its machine size: " + what + " could not be read (" + text.OneLine(err.Error()) + ")."
}

func connectChange(pool systemPool, to, back string) sizeChange {
	return sizeChange{
		pool:  pool.Name,
		from:  pool.VMSize,
		to:    to,
		back:  back,
		after: "The rest of connect goes on, and the next " + connectCommand + " tries again.",
		next:  connectCommand + " again",
	}
}

func finishChange(pool systemPool) sizeChange {
	change := connectChange(pool, pool.VMSize, pool.left)
	change.title = "Finish changing system node pool " + pool.Name + " to " + pool.VMSize
	change.why = "An earlier run started this change, and Azure reports the pool " + pool.ProvisioningState +
		". zoorikctl waits until Azure is done, and runs the same command again if the change stopped part-way. " +
		heldMeanwhile + " " + sizeBackOnStop(pool.left)
	change.tooOld = "System node pool " + pool.Name + " has not finished changing to " + pool.VMSize + ":"
	return change
}

func sizeBackOnStop(size string) string {
	return "If Azure cannot finish, zoorikctl puts " + size + " back and goes on."
}

func cheaperChange(pool systemPool, to vmSize, market sizeMarket, load kube.PoolLoad, region string) sizeChange {
	change := connectChange(pool, to.name, pool.VMSize)
	saving := fmt.Sprintf("$%.2f a month", market.monthlySaving(pool.VMSize, to.name))
	original := pool.VMSize
	if pool.recorded != nil {
		original = pool.recorded.VMSize
	}
	saves := "Saves " + saving
	moves := "Azure starts a machine of the new size, moves the pods onto it and removes the old one, so the pool has " +
		"one extra machine for about 5 minutes."
	if machines := pool.machines(); machines > 1 {
		saves += fmt.Sprintf(" on each of its %d machines", machines)
		moves = fmt.Sprintf("Azure replaces its %d machines in turn, %d extra at a time: it starts a machine of the "+
			"new size, moves the pods onto it and removes an old one, about 5 minutes each.", machines,
			surgeMachines(pool.aksPoolProfile))
	}
	room := "The new size has the same CPU and memory."
	if current := market.sizes[strings.ToLower(pool.VMSize)]; !sameShape(current, to) {
		offerCPU, offerMemory, _ := fits(pool.aksPoolProfile, current, to, load)
		room = fmt.Sprintf("Everything on the pool's machines fits on one %s: the pods request %.2f CPU and %.1f GiB "+
			"memory, and it offers %.2f and %.1f GiB.", to.name, float64(load.MilliCPU)/1000, gibibytes(load.Memory),
			float64(offerCPU)/1000, gibibytes(offerMemory))
	}
	change.title = "Change system node pool " + pool.Name + " from " + pool.VMSize + " to " + to.name
	change.why = strings.Join([]string{
		saves + " at Azure's list price for Linux, pay as you go, in " + region + ".",
		room,
		moves,
		heldMeanwhile,
		"Each pod on an old machine restarts on a new one, within its PodDisruptionBudget.",
		sizeBackOnStop(pool.VMSize),
		"If Terraform or Bicep sets this pool's size, change vm_size (Terraform) or vmSize (Bicep) to " + to.name +
			" there too, or its next run changes the pool back.",
		"zoorikctl disconnect puts " + original + " back.",
	}, " ")
	change.tooOld = "System node pool " + pool.Name + " could change from " + pool.VMSize + " to " + to.name +
		" and save " + saving + ", but"
	return change
}

func gibibytes(bytes int64) float64 {
	return float64(bytes) / (1 << 30)
}

// sizeSteps turns the changes into steps, or into one note each when this Azure CLI cannot make them.
func sizeSteps(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster, showCommand Command,
	plan *Plan, changes []sizeChange) []Step {
	if len(changes) == 0 {
		return nil
	}
	var steps []Step
	version, resizes := azResizes(ctx, runner)
	for _, change := range changes {
		if !resizes {
			plan.note(change.tooOld + " this Azure CLI is " + text.OrText(version, "of an unknown version") +
				", and changing a pool's machine size needs " + azureResizeVersion + " or later. " + azureUpgrade() +
				", then " + change.next + ".")
			continue
		}
		steps = append(steps, sizeStep(runner, target, cluster, showCommand, change))
	}
	return steps
}

func sizeStep(runner *Runner, target *kube.Target, cluster AzureCluster, showCommand Command,
	change sizeChange) Step {
	kept := ""
	return Step{
		Title:    change.title,
		Why:      change.why,
		Commands: []string{cluster.sizeCommand(change.pool, change.to).String()},
		Check: azureReports(runner, showCommand, func(shown aksCluster) bool {
			now, exists := shown.pool(change.pool)
			return !exists || now.runs(change.to)
		}),
		Apply: func(ctx context.Context, note func(string)) error {
			if change.from == "" {
				kept = changeSize(ctx, runner, target, cluster, showCommand, change, note)
				return ctx.Err()
			}
			var unopened error
			kept, unopened = changeSizeHeld(ctx, runner, target, cluster, showCommand, change, note)
			if ctx.Err() != nil {
				return errors.Join(ctx.Err(), unopened)
			}
			if unopened != nil {
				kept = strings.TrimSpace(kept + " " + unopened.Error())
			}
			return nil
		},
		Kept: func() string { return kept },
	}
}

// changeSizeHeld makes the change while node auto provisioning is held from adding a system machine. It opens what it
// closed however the change ended, Ctrl-C included, and its error names each NodePool that stays closed.
func changeSizeHeld(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster,
	showCommand Command, change sizeChange, note func(string)) (string, error) {
	closed, err := kube.CloseSystemPools(ctx, target)
	kept := ""
	if err != nil {
		kept = "it stays " + change.from + ": " + err.Error() + ". " + change.after
	} else {
		kept = changeSize(ctx, runner, target, cluster, showCommand, change, note)
		if len(closed) > 0 {
			kube.AwaitSystemPods(ctx, target, systemPodsWait)
		}
	}
	opening, cancel := context.WithTimeout(context.WithoutCancel(ctx), openWait)
	defer cancel()
	return kept, kube.OpenSystemPools(opening, target, closed)
}

// changeSize returns why the pool did not get the new size, or nothing when it did. It takes back a change Azure
// stopped part-way, because the next change to the cluster would carry it on and stop where it stopped.
func changeSize(ctx context.Context, runner *Runner, target *kube.Target, cluster AzureCluster, showCommand Command,
	change sizeChange, note func(string)) string {
	reason := "it reported no error"
	now, exists, err := awaitSettled(ctx, runner, showCommand, change.pool, note)
	if err == nil && exists && !now.runs(change.to) {
		if err := kube.NotePoolSize(ctx, target, change.pool, change.back, change.to); err != nil {
			return "it stays " + now.VMSize + ": the connect record could not be written (" + text.OneLine(err.Error()) +
				"). " + change.after
		}
		note("az aks nodepool update is running; Azure starts the new machine, moves the pods and removes the old one")
		failed := runner.Run(ctx, cluster.sizeCommand(change.pool, change.to))
		now, exists, err = awaitSettled(ctx, runner, showCommand, change.pool, note)
		switch {
		case failed != nil:
			reason = text.OneLine(failed.Error())
		case now.stopped():
			reason = "the pool did not reach " + poolSucceeded
		}
		if now.stopped() {
			note("Azure stopped part-way; putting " + change.back + " back")
			_ = runner.Run(ctx, cluster.sizeCommand(change.pool, change.back))
			now, exists, err = awaitSettled(ctx, runner, showCommand, change.pool, note)
		}
	}
	if exists && now.ProvisioningState == poolSucceeded {
		_ = kube.NotePoolSize(ctx, target, change.pool, now.VMSize, "")
	}
	switch {
	case err != nil:
		return "whether Azure made the change could not be read (" + text.OneLine(err.Error()) + "). " + change.after
	case exists && !now.runs(change.to):
		return "Azure did not make the change: " + reason + ". Node pool " + change.pool + " is " + now.VMSize + ", " +
			now.ProvisioningState + ". " + change.after
	}
	return ""
}

// awaitSettled waits until Azure is not changing the pool. It gives up when Azure cannot be read for unreadWait.
func awaitSettled(ctx context.Context, runner *Runner, showCommand Command, name string, note func(string)) (
	aksPoolProfile, bool, error) {
	deadline := time.Now().Add(unreadWait)
	for {
		var shown aksCluster
		err := runner.JSON(ctx, showCommand, &shown)
		pool, exists := shown.pool(name)
		switch {
		case err != nil && time.Now().After(deadline):
			return aksPoolProfile{}, false, err
		case err != nil:
			note("Azure could not be read; trying again")
		case !exists || pool.settled():
			return pool, exists, nil
		default:
			note("Azure reports node pool " + name + " " + pool.ProvisioningState)
			deadline = time.Now().Add(unreadWait)
		}
		select {
		case <-ctx.Done():
			return aksPoolProfile{}, false, ctx.Err()
		case <-time.After(settlePoll):
		}
	}
}

func azResizes(ctx context.Context, runner *Runner) (string, bool) {
	var versions struct {
		CLI string `json:"azure-cli"`
	}
	if runner.JSON(ctx, Cmd(azureCLI, "version", "-o", "json"), &versions) != nil {
		return "", false
	}
	return versions.CLI, slices.Compare(versionNumbers(versions.CLI), versionNumbers(azureResizeVersion)) >= 0
}

func versionNumbers(version string) []int {
	var major, minor, patch int
	_, _ = fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch)
	return []int{major, minor, patch}
}

func readSizeMarket(ctx context.Context, runner *Runner, cluster AzureCluster, region string) (sizeMarket, string,
	error) {
	var market sizeMarket
	var err error
	if market.sizes, err = readVMSizes(ctx, runner, cluster, region); err != nil {
		return market, "Azure's machine sizes for " + region, err
	}
	if market.left, err = readQuota(ctx, runner, cluster, region); err != nil {
		return market, "the subscription's quota in " + region, err
	}
	if market.prices, err = readPrices(ctx, region); err != nil {
		return market, "Azure's price list", err
	}
	return market, "", nil
}

// readVMSizes asks Azure for this region's sizes only. az vm list-skus reads every region's and takes minutes.
func readVMSizes(ctx context.Context, runner *Runner, cluster AzureCluster, region string) (map[string]vmSize, error) {
	sizes := map[string]vmSize{}
	command := Cmd(azureCLI, "rest", "--method", "get", "--url", "/subscriptions/"+cluster.Subscription+
		"/providers/Microsoft.Compute/skus", "--url-parameters", "api-version="+azureSKUsVersion,
		"$filter=location eq '"+region+"'", "-o", "json")
	for {
		var page struct {
			Value []struct {
				ResourceType string `json:"resourceType"`
				Name         string `json:"name"`
				Family       string `json:"family"`
				LocationInfo []struct {
					Location string   `json:"location"`
					Zones    []string `json:"zones"`
				} `json:"locationInfo"`
				Restrictions []struct {
					Type string `json:"type"`
					Info struct {
						Zones []string `json:"zones"`
					} `json:"restrictionInfo"`
				} `json:"restrictions"`
				Capabilities []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"capabilities"`
			} `json:"value"`
			Next string `json:"nextLink"`
		}
		if err := runner.JSON(ctx, command, &page); err != nil {
			return nil, err
		}
		for _, sku := range page.Value {
			if sku.ResourceType != "virtualMachines" || len(sku.LocationInfo) == 0 ||
				!strings.EqualFold(sku.LocationInfo[0].Location, region) {
				continue
			}
			size := vmSize{name: sku.Name, family: sku.Family, zones: sku.LocationInfo[0].Zones,
				capabilities: map[string]string{}}
			for _, restriction := range sku.Restrictions {
				size.closed = size.closed || restriction.Type == "Location"
				size.blocked = append(size.blocked, restriction.Info.Zones...)
			}
			for _, capability := range sku.Capabilities {
				size.capabilities[capability.Name] = capability.Value
			}
			sizes[strings.ToLower(size.name)] = size
		}
		if page.Next == "" {
			return sizes, nil
		}
		command = Cmd(azureCLI, "rest", "--method", "get", "--url", page.Next, "-o", "json")
	}
}

func readQuota(ctx context.Context, runner *Runner, cluster AzureCluster, region string) (map[string]int, error) {
	var usages []struct {
		Name struct {
			Value string `json:"value"`
		} `json:"name"`
		Current json.Number `json:"currentValue"`
		Limit   json.Number `json:"limit"`
	}
	if err := runner.JSON(ctx, Cmd(azureCLI, "vm", "list-usage", "--subscription", cluster.Subscription, "--location",
		region, "-o", "json"), &usages); err != nil {
		return nil, err
	}
	left := map[string]int{}
	for _, usage := range usages {
		current, currentErr := usage.Current.Int64()
		limit, limitErr := usage.Limit.Int64()
		if err := errors.Join(currentErr, limitErr); err != nil {
			return nil, err
		}
		left[strings.ToLower(usage.Name.Value)] = max(int(limit-current), 0)
	}
	return left, nil
}

// readPrices reads the Linux pay-as-you-go price an hour of each VM size in the region. A size the list prices more
// than once has no one price, so it is left out.
func readPrices(ctx context.Context, region string) (map[string]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, priceListWait)
	defer cancel()
	filter := "serviceName eq 'Virtual Machines' and armRegionName eq '" + region + "' and priceType eq 'Consumption' " +
		"and contains(productName, 'Windows') eq false and contains(productName, 'Cloud') eq false " +
		"and contains(skuName, 'Spot') eq false and contains(skuName, 'Low Priority') eq false"
	prices := map[string]float64{}
	rows := map[string]int{}
	for next := azurePriceList + "?" + (url.Values{"$filter": {filter}}).Encode(); next != ""; {
		var page pricePage
		if err := readPricePage(ctx, next, &page); err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			if item.Unit != "1 Hour" || item.Price <= 0 || item.Size == "" {
				continue
			}
			key := strings.ToLower(item.Size)
			prices[key] = item.Price
			rows[key]++
		}
		next = page.Next
	}
	for key, count := range rows {
		if count > 1 {
			delete(prices, key)
		}
	}
	return prices, nil
}

type pricePage struct {
	Items []struct {
		Size  string  `json:"armSkuName"`
		Price float64 `json:"retailPrice"`
		Unit  string  `json:"unitOfMeasure"`
	} `json:"Items"`
	Next string `json:"NextPageLink"`
}

func readPricePage(ctx context.Context, address string, page *pricePage) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "zoorikctl")
	response, err := http.DefaultClient.Do(request)
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("it answered " + response.Status)
	}
	return json.NewDecoder(response.Body).Decode(page)
}
