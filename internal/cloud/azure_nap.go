package cloud

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	azureCLI = "az"

	napModeAuto = "Auto"

	napModeFlag = "--node-provisioning-mode"

	napDefaultPoolsAuto = "Auto"

	napDefaultPoolsNone = "None"

	napDefaultPoolsFlag = "--node-provisioning-default-pools"

	azureCredential = "your Azure CLI sign-in (az)"

	azureHomebrewUpgrade = " (with Homebrew: `brew uninstall azure-cli`, then `brew install --cask azure-cli`)"

	disableAutoscalerFlag = "--disable-cluster-autoscaler"

	connectCommand = "zoorikctl cluster connect"

	noFix = "None"

	aksManagedPoolPrefix = "aksmanaged"

	aksMachinesMode = "Machines"

	aksSystemMode = "System"
)

var operatingSystem = runtime.GOOS

func azureUpgrade() string {
	if operatingSystem == "darwin" {
		return "Run `az upgrade`" + azureHomebrewUpgrade
	}
	return "Run `az upgrade`"
}

type AzureCluster struct {
	Subscription  string
	ResourceGroup string
	Name          string
}

func (c AzureCluster) ID() string {
	return "/subscriptions/" + c.Subscription + "/resourceGroups/" + c.ResourceGroup +
		"/providers/Microsoft.ContainerService/managedClusters/" + c.Name
}

func (c AzureCluster) selector() []string {
	return []string{"--subscription", c.Subscription, "--resource-group", c.ResourceGroup, "--name", c.Name}
}

func (c AzureCluster) autoscalerOnCommand(pool string, minimum, maximum int) Command {
	return Cmd(azureCLI, "aks", "nodepool", "update", "--subscription", c.Subscription, "--resource-group",
		c.ResourceGroup, "--cluster-name", c.Name, "--name", pool, "--enable-cluster-autoscaler", "--min-count",
		strconv.Itoa(minimum), "--max-count", strconv.Itoa(maximum), "-o", "none")
}

func (c AzureCluster) autoscalerOffCommand(pool string) Command {
	return Cmd(azureCLI, "aks", "nodepool", "update", "--subscription", c.Subscription, "--resource-group",
		c.ResourceGroup, "--cluster-name", c.Name, "--name", pool, disableAutoscalerFlag, "-o", "none")
}

func (c AzureCluster) sizeCommand(pool, size string) Command {
	return Cmd(azureCLI, "aks", "nodepool", "update", "--subscription", c.Subscription, "--resource-group",
		c.ResourceGroup, "--cluster-name", c.Name, "--name", pool, "--node-vm-size", size, "--yes", "-o",
		"none")
}

type aksCluster struct {
	Location          string `json:"location"`
	FQDN              string `json:"fqdn"`
	PrivateFQDN       string `json:"privateFqdn"`
	NodeResourceGroup string `json:"nodeResourceGroup"`
	OIDCIssuerProfile *struct {
		Enabled   bool   `json:"enabled"`
		IssuerURL string `json:"issuerUrl"`
	} `json:"oidcIssuerProfile"`
	SecurityProfile struct {
		WorkloadIdentity *struct {
			Enabled bool `json:"enabled"`
		} `json:"workloadIdentity"`
	} `json:"securityProfile"`
	NodeProvisioningProfile *struct {
		Mode             string `json:"mode"`
		DefaultNodePools string `json:"defaultNodePools"`
	} `json:"nodeProvisioningProfile"`
	NetworkProfile struct {
		NetworkPlugin     string   `json:"networkPlugin"`
		NetworkPluginMode string   `json:"networkPluginMode"`
		NetworkDataplane  string   `json:"networkDataplane"`
		NetworkPolicy     string   `json:"networkPolicy"`
		IPFamilies        []string `json:"ipFamilies"`
		LoadBalancerSku   string   `json:"loadBalancerSku"`
	} `json:"networkProfile"`
	ServicePrincipalProfile *struct {
		ClientID string `json:"clientId"`
	} `json:"servicePrincipalProfile"`
	AgentPoolProfiles []aksPoolProfile `json:"agentPoolProfiles"`
}

type aksPoolProfile struct {
	Name                       string   `json:"name"`
	Mode                       string   `json:"mode"`
	Type                       string   `json:"type"`
	ProvisioningState          string   `json:"provisioningState"`
	OSType                     string   `json:"osType"`
	VMSize                     string   `json:"vmSize"`
	OSDiskType                 string   `json:"osDiskType"`
	KubeletDiskType            string   `json:"kubeletDiskType"`
	AvailabilityZones          []string `json:"availabilityZones"`
	MaxPods                    *int     `json:"maxPods"`
	ScaleSetPriority           string   `json:"scaleSetPriority"`
	CapacityReservationGroupID string   `json:"capacityReservationGroupId"`
	HostGroupID                string   `json:"hostGroupId"`
	VnetSubnetID               string   `json:"vnetSubnetId"`
	PodSubnetID                string   `json:"podSubnetId"`
	EnableAutoScaling          bool     `json:"enableAutoScaling"`
	Count                      *int     `json:"count"`
	MinCount                   *int     `json:"minCount"`
	MaxCount                   *int     `json:"maxCount"`
	UpgradeSettings            struct {
		MaxSurge string `json:"maxSurge"`
	} `json:"upgradeSettings"`
}

func (p aksPoolProfile) windows() bool {
	return strings.EqualFold(p.OSType, "Windows")
}

func (p aksPoolProfile) nodes() string {
	if p.Count == nil {
		return ""
	}
	return strconv.Itoa(*p.Count) + " node(s)"
}

func (p aksPoolProfile) autoscalerRange() string {
	if p.MinCount == nil || p.MaxCount == nil {
		return ""
	}
	return strconv.Itoa(*p.MinCount) + " to " + strconv.Itoa(*p.MaxCount)
}

func (p aksPoolProfile) autoscalerOnCommand(cluster AzureCluster) string {
	if p.MinCount == nil || p.MaxCount == nil {
		return ""
	}
	return cluster.autoscalerOnCommand(p.Name, *p.MinCount, *p.MaxCount).String()
}

func (p aksPoolProfile) found() string {
	line := "Node pool " + p.Name + ": cluster autoscaler on"
	if span := p.autoscalerRange(); span != "" {
		line += ", " + span + " nodes"
	}
	if p.Count != nil {
		line += ", " + strconv.Itoa(*p.Count) + " now"
	}
	return line
}

func (c aksCluster) napMode() string {
	if c.NodeProvisioningProfile == nil || c.NodeProvisioningProfile.Mode == "" {
		return "Manual"
	}
	return c.NodeProvisioningProfile.Mode
}

func (c aksCluster) napDefaultPools() string {
	if c.NodeProvisioningProfile == nil || c.NodeProvisioningProfile.DefaultNodePools == "" {
		return "Auto"
	}
	return c.NodeProvisioningProfile.DefaultNodePools
}

func (c aksCluster) napOn() bool {
	return strings.EqualFold(c.napMode(), napModeAuto)
}

func (c aksCluster) defaultPoolsOn() bool {
	return strings.EqualFold(c.napDefaultPools(), napDefaultPoolsAuto)
}

func (c aksCluster) defaultPoolsOff() bool {
	return strings.EqualFold(c.napDefaultPools(), napDefaultPoolsNone)
}

func (c aksCluster) napReport() string {
	return "Azure reports node provisioning mode " + c.napMode() + ", default NodePools " + c.napDefaultPools()
}

func (c aksCluster) servicePrincipal() bool {
	return c.ServicePrincipalProfile != nil && c.ServicePrincipalProfile.ClientID != "" &&
		!strings.EqualFold(c.ServicePrincipalProfile.ClientID, "msi")
}

func (c aksCluster) issuer() string {
	if c.OIDCIssuerProfile == nil || !c.OIDCIssuerProfile.Enabled {
		return ""
	}
	return c.OIDCIssuerProfile.IssuerURL
}

func (c aksCluster) workloadIdentity() bool {
	return c.SecurityProfile.WorkloadIdentity != nil && c.SecurityProfile.WorkloadIdentity.Enabled
}

// pools leaves out the pool AKS keeps for node auto provisioning's machines (aksmanagedap, mode Machines), which
// AKS says not to touch.
func (c aksCluster) pools() []aksPoolProfile {
	var pools []aksPoolProfile
	for _, pool := range c.AgentPoolProfiles {
		if pool.Mode != aksMachinesMode && !strings.HasPrefix(pool.Name, aksManagedPoolPrefix) {
			pools = append(pools, pool)
		}
	}
	sort.Slice(pools, func(i, j int) bool { return pools[i].Name < pools[j].Name })
	return pools
}

func (c aksCluster) autoscaledProfiles() []aksPoolProfile {
	var autoscaled []aksPoolProfile
	for _, pool := range c.pools() {
		if pool.EnableAutoScaling {
			autoscaled = append(autoscaled, pool)
		}
	}
	return autoscaled
}

func (c aksCluster) pool(name string) (aksPoolProfile, bool) {
	for _, pool := range c.AgentPoolProfiles {
		if pool.Name == name {
			return pool, true
		}
	}
	return aksPoolProfile{}, false
}

func (c aksCluster) poolAutoscaled(name string) bool {
	pool, _ := c.pool(name)
	return pool.EnableAutoScaling
}

func autoscalerOffStep(runner *Runner, cluster AzureCluster, showCommand Command, pool aksPoolProfile,
	first bool) Step {
	off := cluster.autoscalerOffCommand(pool.Name)
	why := "The pool keeps the nodes it has, at that fixed count"
	if nodes := pool.nodes(); nodes != "" {
		why = "The pool keeps its " + nodes + " at that fixed count"
	}
	if span := pool.autoscalerRange(); span != "" {
		why += " (its autoscaler range was " + span + ")"
	}
	why += "."
	if first {
		why = "AKS turns Node Auto Provisioning on only when no node pool uses the cluster autoscaler, and from " +
			"then on refuses the autoscaler on any pool while Node Auto Provisioning is on. " + why
	}
	return Step{
		Title:    "Turn off the cluster autoscaler on node pool " + pool.Name,
		Why:      why,
		Commands: []string{off.String()},
		Check: azureReports(runner, showCommand, func(shown aksCluster) bool {
			return !shown.poolAutoscaled(pool.Name)
		}),
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks nodepool update is running; Azure usually takes a minute or two")
			return runner.Run(ctx, off)
		},
	}
}

var aksBuiltInPools = []string{"default", kube.SystemSurgeNodePool}

const aksSummary = "Zoorik sets up its own node pool, zoorik, and decides its machine types, spot and when idle " +
	"machines go. Node auto provisioning starts, replaces and removes its machines. Zoorik switches off node auto " +
	"provisioning's built-in pools, unless an app needs one, and empties every other pool onto zoorik, one machine at " +
	"a time, each app's new copy first. The system pool keeps one machine. No pool is deleted, and zoorikctl " +
	"disconnect puts every pool back."

func PlanAKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: ProvisionerNAP, Credential: azureCredential, Summary: aksSummary}
	found := input.Found
	if found.NodePoolsServed && !found.AKSClassesServed {
		plan.Found = describeFound(found)
		plan.block("This cluster serves karpenter.sh NodePools without AKSNodeClass, so a provisioner other than "+
			"Node Auto Provisioning runs its machines.", "On AKS, Zoorik runs machines only through Node Auto "+
			"Provisioning. Nothing has been changed.")
		return plan
	}
	cluster, shown, showCommand, ok := signInAKS(ctx, runner, &plan, input, aksProvisioner)
	if !ok {
		return plan
	}
	plan.Found = append(plan.Found, shown.napReport(),
		"Network: plugin "+text.OrText(shown.NetworkProfile.NetworkPlugin, "none")+
			modeSuffix(shown.NetworkProfile.NetworkPluginMode)+", dataplane "+
			text.OrText(shown.NetworkProfile.NetworkDataplane, "azure"))
	plan.RecordKey, plan.RecordPools = aksRecord(shown)
	builtIn := shown.napOn() && shown.defaultPoolsOn()
	var flags []string
	switch {
	case !shown.napOn():
		if blocker := napBlocker(shown, cluster); blocker != nil {
			plan.CannotRun = blocker
			return plan
		}
		flags = []string{napModeFlag, napDefaultPoolsFlag}
	case builtIn:
		flags = []string{napDefaultPoolsFlag}
	}
	if missing := missingUpdateFlags(ctx, runner, flags...); len(missing) > 0 {
		plan.block("This Azure CLI cannot set node auto provisioning: `az aks update` has no "+
			strings.Join(missing, " or ")+".", azureUpgrade()+", or `az extension add --name aks-preview`, and run this "+
			"again. Nothing has been changed.")
		return plan
	}

	autoscaled := shown.autoscaledProfiles()
	var putBack []string
	for i, pool := range autoscaled {
		plan.Found = append(plan.Found, pool.found())
		plan.Steps = append(plan.Steps, autoscalerOffStep(runner, cluster, showCommand, pool, i == 0 && !shown.napOn()))
		if command := pool.autoscalerOnCommand(cluster); command != "" {
			putBack = append(putBack, "`"+command+"`")
		}
	}
	plan.Steps = append(plan.Steps, systemSizeSteps(ctx, runner, input.Target, cluster, shown, showCommand, &plan)...)
	if !shown.napOn() {
		plan.Steps = append(plan.Steps, napOnStep(runner, cluster, showCommand, putBack))
	}
	if len(autoscaled) > 0 && found.ClusterAutoscaler {
		plan.Steps = append(plan.Steps, autoscalerStatusStep(input.Target, found.ClusterAutoscalerNamespace))
	} else {
		plan.Steps = append(plan.Steps, staleStatusSteps(ctx, input, shown)...)
	}
	if builtIn {
		plan.BuiltIn = aksBuiltInPools
		plan.SwitchOff = func(pinned []string) []Step {
			if len(pinned) > 0 {
				return nil
			}
			return []Step{napBuiltInPoolsOffStep(runner, cluster, showCommand)}
		}
	}
	return plan
}

func napOnStep(runner *Runner, cluster AzureCluster, showCommand Command, putBack []string) Step {
	enable := Cmd(azureCLI, append(append([]string{"aks", "update"}, cluster.selector()...), napModeFlag, napModeAuto,
		napDefaultPoolsFlag, napDefaultPoolsNone, "-o", "none")...)
	on := azureReports(runner, showCommand, func(shown aksCluster) bool {
		return shown.napOn() && shown.defaultPoolsOff()
	})
	return Step{
		Title: "Turn on node auto provisioning for " + cluster.Name + ", without its built-in pools",
		Why: "Node auto provisioning is AKS's managed Karpenter. It starts, replaces and removes the machines of " +
			"zoorik, the pool Zoorik sets up next. Its built-in pools stay off, so it starts no machine outside " +
			"zoorik. The existing node pools, their machines and their pods are not touched here.",
		Commands: []string{enable.String()},
		Check:    on,
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks update is running; Azure usually takes several minutes")
			if err := runner.Run(ctx, enable); err != nil {
				if len(putBack) > 0 {
					return fmt.Errorf("%w. To put the cluster autoscaler back on the node pools turned off above, "+
						"run %s", err, strings.Join(putBack, " and "))
				}
				return err
			}
			done, err := on(ctx)
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("az aks update finished, but Azure does not report node provisioning mode %s "+
					"with default NodePools %s; run %s again", napModeAuto, napDefaultPoolsNone, connectCommand)
			}
			return nil
		},
	}
}

func napBuiltInPoolsOffStep(runner *Runner, cluster AzureCluster, showCommand Command) Step {
	update := Cmd(azureCLI, append(append([]string{"aks", "update"}, cluster.selector()...), napDefaultPoolsFlag,
		napDefaultPoolsNone, "-o", "none")...)
	off := azureReports(runner, showCommand, aksCluster.defaultPoolsOff)
	return Step{
		Title: "Switch off node auto provisioning's built-in pools " + strings.Join(aksBuiltInPools, " and "),
		Why: "AKS deletes the two NodePools and their node classes, and node auto provisioning drains their " +
			"machines onto zoorik and zoorik-system; the gate holds each eviction until the app's new copy is " +
			"Ready. zoorikctl checks the apps once more just before: while one is pinned to either pool, or can't " +
			"move off its machines without stopping, both stay on. zoorikctl disconnect switches them back on.",
		Commands: []string{update.String()},
		Check:    off,
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks update is running; Azure usually takes several minutes")
			return runner.Run(ctx, update)
		},
	}
}

type aksRecordPool struct {
	Name       string `json:"name"`
	Mode       string `json:"mode"`
	VMSize     string `json:"vmSize,omitempty"`
	Count      *int   `json:"count,omitempty"`
	Autoscaler bool   `json:"autoscaler"`
	MinCount   *int   `json:"minCount,omitempty"`
	MaxCount   *int   `json:"maxCount,omitempty"`
}

type aksConnectRecord struct {
	NAPAtConnect     string          `json:"napAtConnect"`
	DefaultNodePools string          `json:"defaultNodePools"`
	Pools            []aksRecordPool `json:"pools"`
}

func aksRecord(shown aksCluster) (string, string) {
	record := aksConnectRecord{NAPAtConnect: onOff(shown.napOn()), DefaultNodePools: shown.napDefaultPools(),
		Pools: []aksRecordPool{}}
	for _, pool := range shown.pools() {
		recorded := aksRecordPool{Name: pool.Name, Mode: pool.Mode, Count: pool.Count,
			Autoscaler: pool.EnableAutoScaling, MinCount: pool.MinCount, MaxCount: pool.MaxCount}
		if pool.Mode == aksSystemMode {
			recorded.VMSize = pool.VMSize
		}
		record.Pools = append(record.Pools, recorded)
	}
	return aksRecordKey, compactJSON(record)
}

func napBlocker(shown aksCluster, cluster AzureCluster) *Blocker {
	update := func(flags ...string) string {
		return Cmd(azureCLI, append(append([]string{"aks", "update"}, cluster.selector()...), flags...)...).String()
	}
	restarts := " Every machine restarts."
	switch plugin := strings.ToLower(shown.NetworkProfile.NetworkPlugin); plugin {
	case "azure":
	case "kubenet":
		return &Blocker{What: "kubenet", Remedy: update("--network-plugin", "azure", "--network-plugin-mode",
			"overlay") + " --pod-cidr <range>." + restarts}
	default:
		return &Blocker{What: "The " + text.OrText(plugin, "none") + " network plugin", Remedy: noFix}
	}
	if strings.EqualFold(shown.NetworkProfile.NetworkPolicy, "calico") {
		return &Blocker{What: "Calico", Remedy: noFix}
	}
	if shown.servicePrincipal() {
		return &Blocker{What: "Service principal", Remedy: update("--enable-managed-identity") + "." + restarts}
	}
	families := shown.NetworkProfile.IPFamilies
	if len(families) == 1 && strings.EqualFold(families[0], "IPv6") {
		return &Blocker{What: "IPv6-only", Remedy: noFix}
	}
	pools := shown.pools()
	switch {
	case slices.ContainsFunc(pools, aksPoolProfile.windows):
		return &Blocker{What: "Windows pools", Remedy: noFix}
	case strings.EqualFold(shown.NetworkProfile.LoadBalancerSku, "basic") &&
		slices.ContainsFunc(pools, func(pool aksPoolProfile) bool { return pool.VnetSubnetID != "" }):
		return &Blocker{What: "Basic Load Balancer in a custom VNet", Remedy: noFix}
	case slices.ContainsFunc(pools, func(pool aksPoolProfile) bool { return pool.PodSubnetID != "" }):
		return &Blocker{What: "Dynamic Pod Subnet", Remedy: noFix}
	}
	return nil
}

// staleStatusSteps deletes a cluster-autoscaler-status that still lists node groups while no node pool uses the
// cluster autoscaler and no Deployment runs it, as after a switch that stopped once the pools were turned off.
func staleStatusSteps(ctx context.Context, input Input, shown aksCluster) []Step {
	found := input.Found
	if !found.ClusterAutoscaler || len(shown.autoscaledProfiles()) > 0 {
		return nil
	}
	if groups, err := kube.AutoscaledNodeGroups(ctx, input.Target); err != nil || len(groups) == 0 {
		return nil
	}
	deployments, err := kube.ClusterAutoscalerDeployments(ctx, input.Target)
	if err != nil {
		return nil
	}
	for _, deployment := range deployments {
		if deployment.Replicas > 0 {
			return nil
		}
	}
	return []Step{autoscalerStatusStep(input.Target, found.ClusterAutoscalerNamespace)}
}

func azureReports(runner *Runner, showCommand Command, state func(aksCluster) bool) func(context.Context) (bool,
	error) {
	return func(ctx context.Context) (bool, error) {
		var shown aksCluster
		if err := runner.JSON(ctx, showCommand, &shown); err != nil {
			return false, err
		}
		return state(shown), nil
	}
}

func missingUpdateFlags(ctx context.Context, runner *Runner, flags ...string) []string {
	help, _ := runner.Output(ctx, Cmd(azureCLI, "aks", "update", "--help"))
	var missing []string
	for _, flag := range flags {
		if !strings.Contains(string(help), flag) {
			missing = append(missing, flag)
		}
	}
	return missing
}

func resolveAzureCluster(ctx context.Context, runner *Runner, input Input) (AzureCluster, error) {
	if input.Resource != nil {
		return azureClusterOf(*input.Resource)
	}
	subscription, nodeGroup, err := kube.AzureNodeResourceGroup(ctx, input.Target)
	if err != nil {
		return AzureCluster{}, fmt.Errorf("the nodes could not be listed to find the AKS cluster: %w", err)
	}
	if subscription == "" || nodeGroup == "" {
		return AzureCluster{}, fmt.Errorf("no node names its Azure subscription and resource group, so the AKS " +
			"cluster cannot be found")
	}
	var clusters []struct {
		Name              string `json:"name"`
		ResourceGroup     string `json:"resourceGroup"`
		NodeResourceGroup string `json:"nodeResourceGroup"`
	}
	if err := runner.JSON(ctx, Cmd(azureCLI, "aks", "list", "--subscription", subscription, "-o", "json"),
		&clusters); err != nil {
		return AzureCluster{}, fmt.Errorf("the AKS clusters of subscription %s could not be listed: %w",
			subscription, err)
	}
	var matched []AzureCluster
	for _, cluster := range clusters {
		if strings.EqualFold(cluster.NodeResourceGroup, nodeGroup) {
			matched = append(matched, AzureCluster{Subscription: subscription, ResourceGroup: cluster.ResourceGroup,
				Name: cluster.Name})
		}
	}
	if len(matched) != 1 {
		return AzureCluster{}, fmt.Errorf("%d AKS clusters in subscription %s use node resource group %s, so "+
			"this cluster cannot be told apart", len(matched), subscription, nodeGroup)
	}
	return matched[0], nil
}

func azureClusterOf(resource kube.ClusterResource) (AzureCluster, error) {
	if resource.Cloud != kube.CloudAzure {
		return AzureCluster{}, fmt.Errorf("--cluster-resource-id names an EKS cluster, and this cluster runs on Azure")
	}
	parts := strings.Split(strings.Trim(resource.Raw, "/"), "/")
	if len(parts) != 8 {
		return AzureCluster{}, fmt.Errorf("--cluster-resource-id %q is not an AKS cluster's ARM id", resource.Raw)
	}
	return AzureCluster{Subscription: resource.Account, ResourceGroup: parts[3], Name: parts[7]}, nil
}

func karpenterObjectStep(target *kube.Target, group, kind, name string, spec map[string]any, why string) Step {
	title := "Add the node class " + name + " (" + kind + ")"
	if kind == kube.KindNodePool {
		title = "Add the NodePool " + name
	}
	manifest := kube.KarpenterObjectManifest(kube.PreferredVersion(target, group, kind), kind, name, spec)
	return Step{
		Title:    title,
		Why:      why,
		Commands: []string{target.Kubectl("apply -f - <<'EOF'"), manifest, "EOF"},
		Check: func(ctx context.Context) (bool, error) {
			if err := target.Rediscover(); err != nil {
				return false, err
			}
			found, err := kube.DetectAutoprovisioner(ctx, target)
			if err != nil {
				return false, err
			}
			return found.Has(kind, name), nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			note("waiting for the cluster to serve " + kind)
			done, err := waitFor(ctx, func() (bool, error) {
				if err := target.Rediscover(); err != nil {
					return false, nil
				}
				found, err := kube.DetectAutoprovisioner(ctx, target)
				if err != nil {
					return false, err
				}
				gvr, served := found.Resource(kind)
				if !served {
					return false, nil
				}
				if found.Has(kind, name) {
					return true, nil
				}
				err = kube.CreateKarpenterObject(ctx, target, gvr, kind, name, spec)
				return err == nil, err
			})
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("the cluster did not serve %s within %s; run %s again", kind, crdWait, connectCommand)
			}
			return nil
		},
	}
}

func describeFound(found kube.Autoprovisioner) []string {
	var lines []string
	if found.AutoModeServed {
		lines = append(lines, "EKS Auto Mode node classes are served")
	}
	lines = append(lines, fmt.Sprintf("%d NodePool(s) served as %s", len(found.Pools),
		found.NodePools.GroupResource().String()+"/"+found.NodePools.Version))
	for _, pool := range found.Pools {
		line := "NodePool " + pool.Name
		if pool.NodeClass != "" {
			line += ", node class " + pool.NodeClass
		}
		if pool.Weight != "" {
			line += ", weight " + pool.Weight
		}
		if pool.LimitsCPU != "" {
			line += ", cpu limit " + pool.LimitsCPU
		}
		lines = append(lines, line)
	}
	for _, class := range found.Classes {
		line := class.Kind + " " + class.Name
		if class.ImageFamily != "" {
			line += ", image family " + class.ImageFamily
		}
		lines = append(lines, line)
	}
	for _, controller := range found.Controllers {
		lines = append(lines, fmt.Sprintf("Controller %s/%s: %d of %d ready (%s)", controller.Namespace,
			controller.Name, controller.Ready, controller.Desired, text.OrText(controller.Image, "image unknown")))
	}
	return lines
}

func modeSuffix(mode string) string {
	if mode == "" {
		return ""
	}
	return " (" + mode + ")"
}
