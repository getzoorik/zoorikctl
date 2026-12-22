package cloud

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	awsCLI = "aws"

	helmCLI = "helm"

	DefaultKarpenterVersion = "1.8.1"

	karpenterChart = "oci://public.ecr.aws/karpenter/karpenter"

	karpenterRelease = "karpenter"

	helmTimeout = 10 * time.Minute

	discoveryTag = "karpenter.sh/discovery"

	nodeRolePrefix = "KarpenterNodeRole-"

	controllerRolePrefix = "KarpenterControllerRole-"

	fargateRolePrefix = "KarpenterFargateRole-"

	fargateProfile = "karpenter"

	fargatePodPolicy = "AmazonEKSFargatePodExecutionRolePolicy"

	// roleNotSettled is EKS's refusal of a pod execution role IAM has only just created.
	roleNotSettled = "Misconfigured PodExecutionRole"

	autoNodePolicy = "AmazonEKSAutoNodePolicy"

	karpenterSelector = "app.kubernetes.io/name=karpenter"

	roleARNValue = `serviceAccount.annotations.eks\.amazonaws\.com/role-arn=`

	controllerPolicyName = "KarpenterControllerPolicy"

	queuePrefix = "Karpenter-"

	podIdentityAddon = "eks-pod-identity-agent"

	queueTargetID = "KarpenterInterruptionQueueTarget"

	iamNameLimit = 64

	queueNameLimit = 80

	ruleNameLimit = 64

	eksAMIAlias = "al2023@latest"

	accessModeAPI = "API"

	accessModeAPIAndConfigMap = "API_AND_CONFIG_MAP"

	helmLibrary = "zoorikctl does this with Helm's library, so no helm binary is needed; the command is the helm " +
		"equivalent."
)

var nodeRolePolicies = []string{
	"AmazonEKSWorkerNodePolicy",
	"AmazonEKS_CNI_Policy",
	"AmazonEC2ContainerRegistryPullOnly",
	"AmazonSSMManagedInstanceCore",
}

var interruptionRules = []struct {
	suffix  string
	pattern map[string]any
}{
	{"-ScheduledChange", map[string]any{"source": []string{"aws.health"}, "detail-type": []string{"AWS Health Event"}}},
	{"-SpotInterruption", map[string]any{"source": []string{"aws.ec2"},
		"detail-type": []string{"EC2 Spot Instance Interruption Warning"}}},
	{"-Rebalance", map[string]any{"source": []string{"aws.ec2"},
		"detail-type": []string{"EC2 Instance Rebalance Recommendation"}}},
	{"-InstanceStateChange", map[string]any{"source": []string{"aws.ec2"},
		"detail-type": []string{"EC2 Instance State-change Notification"}}},
}

type EKSCluster struct {
	Partition string
	Region    string
	Account   string
	Name      string
}

func (c EKSCluster) ARN() string {
	return "arn:" + c.Partition + ":eks:" + c.Region + ":" + c.Account + ":cluster/" + c.Name
}

type eksNames struct {
	nodeRole       string
	controllerRole string
	fargateRole    string
	queue          string
	rulePrefix     string
}

func namesFor(cluster EKSCluster) eksNames {
	return eksNames{
		nodeRole:       boundedName(nodeRolePrefix, cluster.Name, iamNameLimit),
		controllerRole: boundedName(controllerRolePrefix, cluster.Name, iamNameLimit),
		fargateRole:    boundedName(fargateRolePrefix, cluster.Name, iamNameLimit),
		queue:          boundedName(queuePrefix, cluster.Name, queueNameLimit),
		rulePrefix:     boundedName(queuePrefix, cluster.Name, ruleNameLimit-len("-InstanceStateChange")),
	}
}

type eksDescription struct {
	Cluster eksClusterInfo `json:"cluster"`
}

type eksClusterInfo struct {
	Arn                string `json:"arn"`
	Version            string `json:"version"`
	Endpoint           string `json:"endpoint"`
	Status             string `json:"status"`
	ResourcesVpcConfig struct {
		VpcID                  string   `json:"vpcId"`
		SubnetIDs              []string `json:"subnetIds"`
		ClusterSecurityGroupID string   `json:"clusterSecurityGroupId"`
	} `json:"resourcesVpcConfig"`
	AccessConfig struct {
		AuthenticationMode string `json:"authenticationMode"`
	} `json:"accessConfig"`
	ComputeConfig *struct {
		Enabled     bool     `json:"enabled"`
		NodePools   []string `json:"nodePools"`
		NodeRoleArn string   `json:"nodeRoleArn"`
	} `json:"computeConfig"`
	Identity struct {
		OIDC struct {
			Issuer string `json:"issuer"`
		} `json:"oidc"`
	} `json:"identity"`
	Logging struct {
		ClusterLogging []struct {
			Types   []string `json:"types"`
			Enabled bool     `json:"enabled"`
		} `json:"clusterLogging"`
	} `json:"logging"`
}

func (i eksClusterInfo) auditLogged() bool {
	for _, setting := range i.Logging.ClusterLogging {
		if setting.Enabled && stringList(setting.Types).has(eksAuditLogType) {
			return true
		}
	}
	return false
}

func (d eksDescription) autoModeOn() bool {
	return d.Cluster.ComputeConfig != nil && d.Cluster.ComputeConfig.Enabled
}

func (d eksDescription) autoModeRole() string {
	if !d.autoModeOn() {
		return ""
	}
	return d.Cluster.ComputeConfig.NodeRoleArn
}

func (d eksDescription) autoModeReport() string {
	if !d.autoModeOn() {
		return "AWS reports EKS Auto Mode's compute off"
	}
	return "AWS reports EKS Auto Mode's compute on, built-in NodePools " +
		text.OrText(strings.Join(d.Cluster.ComputeConfig.NodePools, ", "), "none") + ", node role " +
		text.OrText(d.autoModeRole(), "none")
}

func PlanEKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: ProvisionerKarpenter, Credential: "your AWS CLI credentials (aws)"}
	found := input.Found
	if found.NodePoolsServed {
		plan.Found = describeFound(found)
	}
	if found.NodePoolsServed && !found.EC2ClassesServed && !found.AutoModeServed {
		plan.block("This cluster serves karpenter.sh NodePools without EC2NodeClass, so a provisioner other than "+
			"Karpenter runs its machines.", "On EKS, Zoorik runs machines only through Karpenter or EKS Auto Mode. "+
			"Nothing has been changed.")
		return plan
	}
	var autoscalers []kube.AutoscalerDeployment
	if found.ClusterAutoscaler {
		groups, _ := kube.AutoscaledNodeGroups(ctx, input.Target)
		switchable, reason, err := switchableAutoscalers(ctx, input.Target, autoscalerStatus(found))
		if err != nil {
			blockRefused(&plan, err)
			return plan
		}
		if reason != "" {
			plan.block(reason, "Nothing has been changed.")
			return plan
		}
		autoscalers = switchable
		plan.Found = append(plan.Found, autoscalerFound(autoscalers, groups)...)
	}

	cluster, described, ok := signInEKS(ctx, runner, &plan, input, eksProvisioner)
	if !ok {
		return plan
	}
	info := described.Cluster
	plan.Found = append(plan.Found, "EKS "+text.OrText(info.Version, "version unknown")+", status "+
		text.OrText(info.Status, "unknown")+", authentication mode "+
		text.OrText(info.AccessConfig.AuthenticationMode, "CONFIG_MAP"), described.autoModeReport())
	groups, autoscaling, err := readNodeGroups(ctx, runner, cluster)
	if err != nil {
		plan.block("AWS would not read the node groups of "+cluster.ARN()+": "+err.Error(), "Check that your "+
			"credentials may list and describe its node groups and Auto Scaling groups, and run this again. "+
			"Nothing has been changed.")
		return plan
	}
	install, err := installsKarpenter(ctx, runner, cluster, described, found)
	switch {
	case err != nil:
		plan.block("AWS would not describe the Fargate profile "+fargateProfile+": "+err.Error(), "Check that your "+
			"credentials may describe it, and run this again. Nothing has been changed.")
		return plan
	case !install && !described.autoModeOn() && !found.KarpenterRunning():
		plan.block("Karpenter's resources are served, but no Karpenter controller pod is ready.", "zoorikctl finds "+
			"the controller by the label app.kubernetes.io/name=karpenter, or by an image whose repository contains "+
			kube.KarpenterControllerImageMark+". Check the controller, then run "+connectCommand+" again. Nothing "+
			"has been changed.")
		return plan
	}
	var held []string
	if found.KarpenterRunning() {
		if held, err = karpenterGroups(ctx, runner, input.Target, cluster); err != nil {
			plan.block("The node group that runs Karpenter could not be read: "+err.Error(), "Check that your "+
				"credentials may read the cluster's pods and nodes and describe Auto Scaling instances, and run "+
				"this again. Nothing has been changed.")
			return plan
		}
	}
	plan.RecordKey, plan.RecordPools = eksRecord(described, groups, autoscaling)
	switch {
	case described.autoModeOn():
		plan.Provisioner = ProvisionerAutoMode
		if builtIn := described.Cluster.ComputeConfig.NodePools; len(builtIn) > 0 {
			plan.BuiltIn = builtIn
			plan.SwitchOff = func(pinned []string) []Step {
				var kept []string
				for _, pool := range builtIn {
					if slices.Contains(pinned, pool) {
						kept = append(kept, pool)
					}
				}
				if len(kept) == len(builtIn) {
					return nil
				}
				return []Step{autoModeBuiltInPoolsOffStep(runner, cluster, described.autoModeRole(), kept)}
			}
		}
	case install:
		if !planKarpenterInstall(ctx, runner, &plan, input.Target, cluster, info) {
			return plan
		}
	}
	if len(autoscalers) > 0 {
		plan.Steps = append(plan.Steps, autoscalerSwitchSteps(input.Target, autoscalers,
			found.ClusterAutoscalerNamespace)...)
	}
	for _, group := range groups {
		if config := group.ScalingConfig; !slices.Contains(held, group.Name) && config.MinSize != nil &&
			*config.MinSize > 0 && config.MaxSize != nil && config.DesiredSize != nil {
			plan.Steps = append(plan.Steps, nodegroupMinimumStep(runner, cluster, group))
		}
	}
	for _, group := range autoscaling {
		if !slices.Contains(held, group.Name) && group.MinSize > 0 {
			plan.Steps = append(plan.Steps, autoScalingGroupMinimumStep(runner, cluster, group))
		}
	}
	plan.Summary = eksSummary(plan.Provisioner, len(held) > 0)
	return plan
}

// installsKarpenter is also true for an install of Karpenter that zoorikctl began and that stopped half-way: its
// Fargate profile runs with zoorikctl's own role.
func installsKarpenter(ctx context.Context, runner *Runner, cluster EKSCluster, described eksDescription,
	found kube.Autoprovisioner) (bool, error) {
	switch {
	case described.autoModeOn():
		return false, nil
	case !found.NodePoolsServed || !found.EC2ClassesServed:
		return true, nil
	case found.KarpenterRunning() && found.Has(kube.KindEC2NodeClass, kube.DefaultProvisionerName):
		return false, nil
	}
	profile, err := karpenterProfile(ctx, runner, cluster)
	return profile.RoleARN == fargateRoleARN(cluster, namesFor(cluster)), err
}

func eksSummary(provisioner string, held bool) string {
	builtIn := " Zoorik switches off EKS Auto Mode's built-in pools, except one that an app needs, and empties every " +
		"other pool and node group onto zoorik"
	if provisioner == ProvisionerKarpenter {
		builtIn = " Zoorik empties every other pool and node group onto zoorik"
	}
	summary := "Zoorik sets up its own node pool, zoorik, and decides its machine types, spot and when idle machines " +
		"go. " + provisioner + " starts, replaces and removes its machines." + builtIn + ", one machine at a time, " +
		"each app's new copy first."
	if held {
		summary += " The node group that runs Karpenter keeps the machines Karpenter needs."
	}
	return summary + " No pool or node group is deleted, and zoorikctl disconnect puts every one back."
}

func planKarpenterInstall(ctx context.Context, runner *Runner, plan *Plan, target *kube.Target, cluster EKSCluster,
	info eksClusterInfo) bool {
	if info.ResourcesVpcConfig.ClusterSecurityGroupID == "" {
		plan.block("The cluster has no cluster security group, so Karpenter's nodes have no security group to "+
			"discover.", "Tag the node security group with "+discoveryTag+"="+cluster.Name+" by hand, or report "+
			"this. Nothing has been changed.")
	}
	chartCheck := Cmd(helmCLI, "show", "chart", karpenterChart, "--version", DefaultKarpenterVersion)
	if err := runner.HelmChart(chartCheck, karpenterChart, DefaultKarpenterVersion); err != nil {
		plan.block("The Karpenter chart "+DefaultKarpenterVersion+" could not be read: "+err.Error(),
			"Check that this machine can reach public.ecr.aws. A stale login there needs its public.ecr.aws entry "+
				"removed from "+helmRegistryConfig()+" (or `docker logout public.ecr.aws`, where Docker holds the "+
				"login). Nothing has been changed.")
	}
	private, err := privateSubnets(ctx, runner, cluster, info.ResourcesVpcConfig.VpcID,
		info.ResourcesVpcConfig.SubnetIDs)
	switch {
	case err != nil:
		plan.block("AWS would not describe the route tables of "+info.ResourcesVpcConfig.VpcID+": "+err.Error(),
			"Check that your credentials may run ec2 describe-route-tables, and run this again. Nothing has been "+
				"changed.")
	case len(private) == 0:
		plan.block("None of the cluster's subnets is private, and Fargate runs Karpenter's controller only in "+
			"private subnets.", "Give the cluster a private subnet (one whose route table has no internet gateway "+
			"route), then run "+connectCommand+" again. Nothing has been changed.")
	}
	if len(plan.Blockers) > 0 {
		return false
	}
	plan.Found = append(plan.Found, "Karpenter chart "+DefaultKarpenterVersion+" resolves at "+karpenterChart)

	subnets, subnetSource := nodeSubnets(ctx, runner, cluster, info.ResourcesVpcConfig.SubnetIDs)
	plan.note("Discovery tags go on the " + subnetSource + " and the cluster security group " +
		info.ResourcesVpcConfig.ClusterSecurityGroupID + ". Karpenter launches nodes only into subnets and " +
		"security groups tagged " + discoveryTag + "=" + cluster.Name + ".")

	names := namesFor(cluster)
	hostPath := strings.TrimPrefix(info.Identity.OIDC.Issuer, "https://")
	nodeClass := map[string]any{
		"role":             names.nodeRole,
		"amiSelectorTerms": []any{map[string]any{"alias": eksAMIAlias}},
		"subnetSelectorTerms": []any{map[string]any{"tags": map[string]any{
			discoveryTag: cluster.Name}}},
		"securityGroupSelectorTerms": []any{map[string]any{"tags": map[string]any{
			discoveryTag: cluster.Name}}},
	}
	plan.Steps = append(plan.Steps,
		nodeRoleStep(runner, cluster, names),
		oidcProviderStep(runner, cluster, info.Identity.OIDC.Issuer),
		controllerRoleStep(runner, cluster, names, hostPath),
		queueStep(runner, cluster, names),
		rulesStep(runner, cluster, names),
		tagsStep(runner, cluster, append(subnets, info.ResourcesVpcConfig.ClusterSecurityGroupID)))
	if !acceptsAccessEntries(info.AccessConfig.AuthenticationMode) {
		plan.Steps = append(plan.Steps, authenticationModeStep(runner, cluster))
	}
	plan.Steps = append(plan.Steps,
		accessEntryStep(runner, cluster, names),
		fargateRoleStep(runner, cluster, names),
		fargateProfileStep(runner, cluster, names, private),
		helmStep(runner, target, cluster, names),
		karpenterObjectStep(target, kube.EC2NodeClassGroup, kube.KindEC2NodeClass, kube.DefaultProvisionerName,
			nodeClass, "Zoorik copies this class for its own node class zoorik: Amazon Linux 2023, the node role "+
				"and the discovery tags above. It is not a pool and starts no machine."),
	)
	return true
}

type eksRecordGroup struct {
	Name        string `json:"name"`
	MinSize     *int   `json:"minSize,omitempty"`
	MaxSize     *int   `json:"maxSize,omitempty"`
	DesiredSize *int   `json:"desiredSize,omitempty"`
}

type eksRecordAutoScalingGroup struct {
	Name            string `json:"name"`
	MinSize         int    `json:"minSize"`
	MaxSize         int    `json:"maxSize"`
	DesiredCapacity int    `json:"desiredCapacity"`
}

type eksRecordAutoMode struct {
	NodePools   []string `json:"nodePools"`
	NodeRoleArn string   `json:"nodeRoleArn"`
}

type eksConnectRecord struct {
	AutoMode          *eksRecordAutoMode          `json:"autoMode,omitempty"`
	NodeGroups        []eksRecordGroup            `json:"nodeGroups"`
	AutoscalingGroups []eksRecordAutoScalingGroup `json:"autoscalingGroups"`
}

func eksRecord(described eksDescription, groups []managedNodegroup, autoscaling []autoScalingGroup) (string,
	string) {
	record := eksConnectRecord{NodeGroups: []eksRecordGroup{}, AutoscalingGroups: []eksRecordAutoScalingGroup{}}
	if described.autoModeOn() {
		record.AutoMode = &eksRecordAutoMode{NodePools: append([]string{}, described.Cluster.ComputeConfig.NodePools...),
			NodeRoleArn: described.autoModeRole()}
	}
	for _, group := range groups {
		config := group.ScalingConfig
		record.NodeGroups = append(record.NodeGroups, eksRecordGroup{Name: group.Name, MinSize: config.MinSize,
			MaxSize: config.MaxSize, DesiredSize: config.DesiredSize})
	}
	for _, group := range autoscaling {
		record.AutoscalingGroups = append(record.AutoscalingGroups, eksRecordAutoScalingGroup{Name: group.Name,
			MinSize: group.MinSize, MaxSize: group.MaxSize, DesiredCapacity: group.DesiredCapacity})
	}
	return eksRecordKey, compactJSON(record)
}

func readNodeGroups(ctx context.Context, runner *Runner, cluster EKSCluster) ([]managedNodegroup, []autoScalingGroup,
	error) {
	var listed struct {
		Nodegroups []string `json:"nodegroups"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "list-nodegroups", "--cluster-name",
		cluster.Name)...), &listed); err != nil {
		return nil, nil, err
	}
	var groups []managedNodegroup
	for _, name := range listed.Nodegroups {
		group, exists, err := describeNodegroup(ctx, runner, cluster, name)
		if err != nil {
			return nil, nil, err
		}
		if exists {
			groups = append(groups, group)
		}
	}
	var autoscaling []autoScalingGroup
	for _, filter := range []string{"Name=tag-key,Values=kubernetes.io/cluster/" + cluster.Name,
		"Name=tag:eks:cluster-name,Values=" + cluster.Name} {
		var described struct {
			AutoScalingGroups []autoScalingGroup `json:"AutoScalingGroups"`
		}
		if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "autoscaling", "describe-auto-scaling-groups",
			"--filters", filter)...), &described); err != nil {
			return nil, nil, err
		}
		for _, group := range described.AutoScalingGroups {
			if group.ofCluster(cluster.Name) && !slices.ContainsFunc(autoscaling, func(listed autoScalingGroup) bool {
				return listed.Name == group.Name
			}) {
				autoscaling = append(autoscaling, group)
			}
		}
	}
	sort.Slice(autoscaling, func(i, j int) bool { return autoscaling[i].Name < autoscaling[j].Name })
	return groups, autoscaling, nil
}

// karpenterGroups names the node groups whose machines run a Karpenter controller pod. Karpenter's chart keeps it
// off machines a NodePool made, so these groups keep the machines it runs on.
func karpenterGroups(ctx context.Context, runner *Runner, target *kube.Target, cluster EKSCluster) ([]string,
	error) {
	groups, instances, err := kube.KarpenterNodeGroups(ctx, target)
	if err != nil || len(instances) == 0 {
		return groups, err
	}
	var described struct {
		AutoScalingInstances []struct {
			AutoScalingGroupName string `json:"AutoScalingGroupName"`
		} `json:"AutoScalingInstances"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, append([]string{"autoscaling",
		"describe-auto-scaling-instances", "--instance-ids"}, instances...)...)...), &described); err != nil {
		return nil, err
	}
	for _, instance := range described.AutoScalingInstances {
		if !slices.Contains(groups, instance.AutoScalingGroupName) {
			groups = append(groups, instance.AutoScalingGroupName)
		}
	}
	return groups, nil
}

func nodegroupMinimumStep(runner *Runner, cluster EKSCluster, group managedNodegroup) Step {
	update := func(now managedNodegroup) Command {
		return Cmd(awsCLI, awsArgs(cluster, "eks", "update-nodegroup-config", "--cluster-name", cluster.Name,
			"--nodegroup-name", group.Name, "--scaling-config", fmt.Sprintf("minSize=0,maxSize=%d,desiredSize=%d",
				*now.ScalingConfig.MaxSize, *now.ScalingConfig.DesiredSize))...)
	}
	lowered := func(ctx context.Context) (bool, error) {
		now, exists, err := describeNodegroup(ctx, runner, cluster, group.Name)
		return !exists || (now.ScalingConfig.MinSize != nil && *now.ScalingConfig.MinSize == 0), err
	}
	return Step{
		Title: "Set the minimum of node group " + group.Name + " to 0",
		Why: fmt.Sprintf("Its minimum goes from %d to 0, so Coral can empty it one machine at a time. Its maximum "+
			"and its machines stay, and the connect record keeps %d for zoorikctl disconnect.",
			*group.ScalingConfig.MinSize, *group.ScalingConfig.MinSize),
		Commands: []string{update(group).String()},
		Check:    lowered,
		Apply: func(ctx context.Context, note func(string)) error {
			now, exists, err := describeNodegroup(ctx, runner, cluster, group.Name)
			if err != nil || !exists || now.ScalingConfig.MaxSize == nil || now.ScalingConfig.DesiredSize == nil {
				return err
			}
			if err := runner.Run(ctx, update(now)); err != nil {
				return err
			}
			note("EKS is updating the node group; it usually takes a minute")
			done, err := waitFor(ctx, func() (bool, error) { return lowered(ctx) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("EKS did not report minimum 0 on node group %s within %s; run %s again",
					group.Name, crdWait, connectCommand)
			}
			return nil
		},
	}
}

func autoScalingGroupMinimumStep(runner *Runner, cluster EKSCluster, group autoScalingGroup) Step {
	update := Cmd(awsCLI, awsArgs(cluster, "autoscaling", "update-auto-scaling-group", "--auto-scaling-group-name",
		group.Name, "--min-size", "0")...)
	describe := Cmd(awsCLI, awsArgs(cluster, "autoscaling", "describe-auto-scaling-groups",
		"--auto-scaling-group-names", group.Name)...)
	return Step{
		Title: "Set the minimum of Auto Scaling group " + group.Name + " to 0",
		Why: fmt.Sprintf("Its minimum goes from %d to 0, so Coral can empty it one machine at a time. Its maximum "+
			"and its machines stay, and the connect record keeps %d for zoorikctl disconnect.", group.MinSize,
			group.MinSize),
		Commands: []string{update.String()},
		Check: func(ctx context.Context) (bool, error) {
			var described struct {
				AutoScalingGroups []autoScalingGroup `json:"AutoScalingGroups"`
			}
			if err := runner.JSON(ctx, describe, &described); err != nil {
				return false, err
			}
			for _, now := range described.AutoScalingGroups {
				if now.Name == group.Name {
					return now.MinSize == 0, nil
				}
			}
			return true, nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			return runner.Run(ctx, update)
		},
	}
}

func autoModeBuiltInPoolsOffStep(runner *Runner, cluster EKSCluster, role string, kept []string) Step {
	update := autoModeBuiltInPoolsCommand(cluster, "", []string{})
	title := "Switch off EKS Auto Mode's built-in pools"
	if len(kept) > 0 {
		update = autoModeBuiltInPoolsCommand(cluster, role, kept)
		title += ", keeping " + strings.Join(kept, " and ") + " for its apps"
	}
	switched := autoModeRuns(runner, cluster, kept)
	entry := Cmd(awsCLI, awsArgs(cluster, "eks", "describe-access-entry", "--cluster-name", cluster.Name,
		"--principal-arn", role)...)
	create := Cmd(awsCLI, awsArgs(cluster, "eks", "create-access-entry", "--cluster-name", cluster.Name,
		"--principal-arn", role, "--type", "EC2")...)
	associate := Cmd(awsCLI, awsArgs(cluster, "eks", "associate-access-policy", "--cluster-name", cluster.Name,
		"--principal-arn", role, "--policy-arn", "arn:"+cluster.Partition+":eks::aws:cluster-access-policy/"+
			autoNodePolicy, "--access-scope", "type=cluster")...)
	entryExists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, entry)
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title: title,
		Why: "EKS deletes the built-in NodePools and their node class default, and drains their machines onto " +
			"zoorik; the gate holds each eviction until the app's new copy is Ready. zoorikctl checks the apps once " +
			"more just before: a pool stays on while one is pinned to it, or can't move off its machines without " +
			"stopping. EKS takes compute, load balancing and block storage together, so the last two are stated on, " +
			"as they are. zoorik's node class uses the node role " + role + ", so zoorikctl checks its EC2 access " +
			"entry before and after, and creates it again with " + autoNodePolicy + " if the switch-off removed it. " +
			"zoorikctl disconnect switches the pools back on.",
		Commands: []string{update.String(), entry.String(), create.String(), associate.String()},
		Check:    switched,
		Apply: func(ctx context.Context, note func(string)) error {
			before, err := entryExists(ctx)
			if err != nil {
				return err
			}
			if err := runner.Run(ctx, update); err != nil {
				return err
			}
			// Once the pools are off, the node role leaves the compute config, so a later connect cannot check
			// the access entry: every failure from here names the check and the fix.
			unchecked := func(err error) error {
				if err == nil || !before {
					return err
				}
				return fmt.Errorf("%w. Check the access entry of %s, which zoorik's machines join with: `%s`; if "+
					"it is gone, run `%s` and `%s`", err, role, entry, create, associate)
			}
			note("EKS is updating the cluster; it usually takes a few minutes")
			done, err := waitFor(ctx, func() (bool, error) { return switched(ctx) })
			if err != nil {
				return unchecked(err)
			}
			if !done {
				return unchecked(fmt.Errorf("EKS did not finish switching off the built-in pools of %s within %s; "+
					"run %s again", cluster.Name, crdWait, connectCommand))
			}
			after, err := entryExists(ctx)
			if err != nil || !before || after {
				return unchecked(err)
			}
			note("creating the access entry of " + role + " again")
			if err := runner.Run(ctx, create); err != nil {
				return unchecked(err)
			}
			return unchecked(runner.Run(ctx, associate))
		},
	}
}

func oidcProviderStep(runner *Runner, cluster EKSCluster, issuer string) Step {
	provider := oidcProviderARN(cluster, strings.TrimPrefix(issuer, "https://"))
	create := Cmd(awsCLI, awsArgs(cluster, "iam", "create-open-id-connect-provider", "--url", issuer,
		"--client-id-list", stsAudience)...)
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-open-id-connect-provider",
			"--open-id-connect-provider-arn", provider)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title: "Add the cluster's OIDC provider to IAM",
		Why: "Karpenter's controller runs on Fargate, where EKS Pod Identity does not work, so it signs in with its " +
			"service account token (IRSA). IAM trusts that token only through this provider.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

type fargateProfileState struct {
	Status  string `json:"status"`
	RoleARN string `json:"podExecutionRoleArn"`
}

func karpenterProfile(ctx context.Context, runner *Runner, cluster EKSCluster) (fargateProfileState, error) {
	var described struct {
		FargateProfile fargateProfileState `json:"fargateProfile"`
	}
	err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-fargate-profile", "--cluster-name",
		cluster.Name, "--fargate-profile-name", fargateProfile)...), &described)
	if NotFound(err) {
		return fargateProfileState{}, nil
	}
	return described.FargateProfile, err
}

func fargateRoleARN(cluster EKSCluster, names eksNames) string {
	return "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + names.fargateRole
}

func fargateProfileStep(runner *Runner, cluster EKSCluster, names eksNames, subnets []string) Step {
	args := append([]string{"eks", "create-fargate-profile", "--cluster-name", cluster.Name, "--fargate-profile-name",
		fargateProfile, "--pod-execution-role-arn", fargateRoleARN(cluster, names), "--subnets"}, subnets...)
	create := Cmd(awsCLI, awsArgs(cluster, append(args, "--selectors", "namespace="+kube.KarpenterNamespace+
		",labels={"+karpenterSelector+"}")...)...)
	active := func(ctx context.Context) (bool, error) {
		profile, err := karpenterProfile(ctx, runner, cluster)
		return profile.Status == "ACTIVE", err
	}
	return Step{
		Title: "Run Karpenter's controller on Fargate",
		Why: "The Fargate profile " + fargateProfile + " runs the pods labelled " + karpenterSelector + " in " +
			kube.KarpenterNamespace + " in the cluster's private subnets, off the machines Karpenter manages.",
		Commands: []string{create.String()},
		Check:    active,
		Apply: func(ctx context.Context, note func(string)) error {
			profile, err := karpenterProfile(ctx, runner, cluster)
			if err != nil {
				return err
			}
			if profile.Status == "" {
				var refused error
				created, err := waitWithin(ctx, stepSettleWait, func() (bool, error) {
					refused = runner.Run(ctx, create)
					if stderrHas(refused, roleNotSettled) {
						return false, nil
					}
					return refused == nil, refused
				})
				if err != nil {
					return err
				}
				if !created {
					return refused
				}
			}
			note("EKS is creating the Fargate profile; it usually takes a few minutes")
			done, err := waitFor(ctx, func() (bool, error) { return active(ctx) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("EKS did not report the Fargate profile %s active within %s; run %s again",
					fargateProfile, crdWait, connectCommand)
			}
			return nil
		},
	}
}

func privateSubnets(ctx context.Context, runner *Runner, cluster EKSCluster, vpc string, subnets []string) ([]string,
	error) {
	var described struct {
		RouteTables []struct {
			Associations []struct {
				Main     bool   `json:"Main"`
				SubnetID string `json:"SubnetId"`
			} `json:"Associations"`
			Routes []struct {
				GatewayID string `json:"GatewayId"`
			} `json:"Routes"`
		} `json:"RouteTables"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "ec2", "describe-route-tables", "--filters",
		"Name=vpc-id,Values="+vpc)...), &described); err != nil {
		return nil, err
	}
	public := map[string]bool{}
	mainPublic := false
	for _, table := range described.RouteTables {
		internet := slices.ContainsFunc(table.Routes, func(route struct {
			GatewayID string `json:"GatewayId"`
		}) bool {
			return strings.HasPrefix(route.GatewayID, "igw-")
		})
		for _, association := range table.Associations {
			if association.Main {
				mainPublic = internet
			} else if association.SubnetID != "" {
				public[association.SubnetID] = internet
			}
		}
	}
	var private []string
	for _, subnet := range subnets {
		internet, associated := public[subnet]
		if !associated {
			internet = mainPublic
		}
		if !internet {
			private = append(private, subnet)
		}
	}
	return private, nil
}

func autoModeRuns(runner *Runner, cluster EKSCluster, pools []string) func(context.Context) (bool, error) {
	describe := Cmd(awsCLI, awsArgs(cluster, "eks", "describe-cluster", "--name", cluster.Name)...)
	return func(ctx context.Context) (bool, error) {
		var described eksDescription
		if err := runner.JSON(ctx, describe, &described); err != nil {
			return false, err
		}
		return described.autoModeOn() && described.Cluster.Status == "ACTIVE" &&
			sameSet(described.Cluster.ComputeConfig.NodePools, pools), nil
	}
}

// autoModeBuiltInPoolsCommand sets which built-in pools run. EKS refuses a node role with no pool, and the compute
// config without the load balancing and block storage configs.
func autoModeBuiltInPoolsCommand(cluster EKSCluster, role string, pools []string) Command {
	enabled := map[string]any{"enabled": true}
	compute := map[string]any{"enabled": true, "nodePools": pools}
	if role != "" {
		compute["nodeRoleArn"] = role
	}
	return Cmd(awsCLI, awsArgs(cluster, "eks", "update-cluster-config", "--name", cluster.Name,
		"--compute-config", compactJSON(compute),
		"--kubernetes-network-config", compactJSON(map[string]any{"elasticLoadBalancing": enabled}),
		"--storage-config", compactJSON(map[string]any{"blockStorage": enabled}))...)
}

func autoscalerStatus(found kube.Autoprovisioner) string {
	return found.ClusterAutoscalerNamespace + "/" + kube.ClusterAutoscalerStatus
}

func describeEKSCluster(ctx context.Context, runner *Runner, plan *Plan, cluster EKSCluster, p purpose) (
	eksDescription, bool) {
	plan.Cluster = cluster.ARN()
	region := []string{"--region", cluster.Region}

	var caller struct {
		Account string `json:"Account"`
		Arn     string `json:"Arn"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, append([]string{"sts", "get-caller-identity", "--output", "json"},
		region...)...), &caller); err != nil {
		plan.blockTooling("The AWS CLI has no usable credentials: "+err.Error(),
			"Sign in (`aws sso login`, or set AWS_PROFILE) to account "+cluster.Account+" as someone allowed to "+
				p.allowed+", and "+again(p.removal)+". Nothing has been changed.")
		return eksDescription{}, false
	}
	plan.Credential = "your AWS CLI credentials (" + caller.Arn + ")"
	if caller.Account != cluster.Account {
		plan.block("Your AWS credentials are for account "+caller.Account+", and the cluster is in account "+
			cluster.Account+".", "Switch to a profile in account "+cluster.Account+" and "+again(p.removal)+
			". Nothing has been changed.")
		return eksDescription{}, false
	}

	var described eksDescription
	describe := Cmd(awsCLI, append([]string{"eks", "describe-cluster", "--name", cluster.Name, "--output", "json"},
		region...)...)
	if err := runner.JSON(ctx, describe, &described); err != nil {
		plan.block("AWS would not describe the cluster: "+err.Error(),
			"Check that your credentials may read "+cluster.ARN()+" (`"+describe.String()+"`), and "+
				again(p.removal)+". Nothing has been changed.")
		return eksDescription{}, false
	}
	return described, true
}

func resolveEKSCluster(ctx context.Context, runner *Runner, input Input) (EKSCluster, error) {
	if input.Resource != nil {
		return eksClusterOf(*input.Resource)
	}
	if resource, ok := kube.ParseClusterResource(input.Target.ClusterName); ok && resource.Cloud == kube.CloudAWS {
		return eksClusterOf(resource)
	}
	if input.Region == "" {
		return EKSCluster{}, fmt.Errorf("no node names its AWS region, so the EKS cluster cannot be found")
	}
	var listed struct {
		Clusters []string `json:"clusters"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, "eks", "list-clusters", "--region", input.Region, "--output", "json"),
		&listed); err != nil {
		return EKSCluster{}, fmt.Errorf("the EKS clusters in %s could not be listed: %w", input.Region, err)
	}
	server := strings.TrimRight(strings.ToLower(input.Target.ServerURL), "/")
	for _, name := range listed.Clusters {
		var described eksDescription
		if err := runner.JSON(ctx, Cmd(awsCLI, "eks", "describe-cluster", "--name", name, "--region", input.Region,
			"--output", "json"), &described); err != nil {
			continue
		}
		if strings.TrimRight(strings.ToLower(described.Cluster.Endpoint), "/") == server {
			if resource, ok := kube.ParseClusterResource(described.Cluster.Arn); ok {
				return eksClusterOf(resource)
			}
		}
	}
	return EKSCluster{}, fmt.Errorf("no EKS cluster in %s has the API server %s", input.Region, input.Target.ServerURL)
}

func eksClusterOf(resource kube.ClusterResource) (EKSCluster, error) {
	if resource.Cloud != kube.CloudAWS {
		return EKSCluster{}, fmt.Errorf("--cluster-resource-id names an AKS cluster, and this cluster runs on AWS")
	}
	partition, _, _ := strings.Cut(strings.TrimPrefix(strings.ToLower(resource.Raw), "arn:"), ":")
	return EKSCluster{Partition: partition, Region: resource.Region, Account: resource.Account, Name: resource.Name},
		nil
}

func nodeSubnets(ctx context.Context, runner *Runner, cluster EKSCluster, clusterSubnets []string) ([]string, string) {
	region := []string{"--region", cluster.Region, "--output", "json"}
	var groups struct {
		Nodegroups []string `json:"nodegroups"`
	}
	seen := map[string]bool{}
	if runner.JSON(ctx, Cmd(awsCLI, append([]string{"eks", "list-nodegroups", "--cluster-name", cluster.Name},
		region...)...), &groups) == nil {
		for _, group := range groups.Nodegroups {
			var described struct {
				Nodegroup struct {
					Subnets []string `json:"subnets"`
				} `json:"nodegroup"`
			}
			if runner.JSON(ctx, Cmd(awsCLI, append([]string{"eks", "describe-nodegroup", "--cluster-name",
				cluster.Name, "--nodegroup-name", group}, region...)...), &described) != nil {
				continue
			}
			for _, subnet := range described.Nodegroup.Subnets {
				seen[subnet] = true
			}
		}
	}
	source := "subnets of the cluster's managed node groups"
	if len(seen) == 0 {
		for _, subnet := range clusterSubnets {
			seen[subnet] = true
		}
		source = "cluster's own subnets (it has no managed node group to copy subnets from)"
	}
	subnets := make([]string, 0, len(seen))
	for subnet := range seen {
		subnets = append(subnets, subnet)
	}
	sort.Strings(subnets)
	return subnets, source
}

func awsArgs(cluster EKSCluster, args ...string) []string {
	return append(args, "--region", cluster.Region, "--output", "json")
}

func nodeRoleStep(runner *Runner, cluster EKSCluster, names eksNames) Step {
	trust := compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]any{"Service": "ec2.amazonaws.com"}, "Action": "sts:AssumeRole"}}})
	return managedRoleStep(runner, cluster, names.nodeRole, trust, nodeRolePolicies,
		"Create the node role "+names.nodeRole, "Karpenter's nodes join the cluster with this role. It carries the "+
			"four AWS-managed policies an EKS node needs, and nothing else.")
}

func fargateRoleStep(runner *Runner, cluster EKSCluster, names eksNames) Step {
	profiles := "arn:" + cluster.Partition + ":eks:" + cluster.Region + ":" + cluster.Account + ":fargateprofile/" +
		cluster.Name + "/*"
	trust := compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]any{"Service": "eks-fargate-pods.amazonaws.com"},
		"Action": "sts:AssumeRole", "Condition": map[string]any{"ArnLike": map[string]any{"aws:SourceArn": profiles}}}}})
	return managedRoleStep(runner, cluster, names.fargateRole, trust, []string{fargatePodPolicy},
		"Create the Fargate pod execution role "+names.fargateRole, "Fargate starts Karpenter's controller pods "+
			"with this role: it pulls their images and writes their logs, and nothing else.")
}

func managedRoleStep(runner *Runner, cluster EKSCluster, role, trust string, policies []string, title,
	why string) Step {
	create := Cmd(awsCLI, awsArgs(cluster, "iam", "create-role", "--role-name", role,
		"--assume-role-policy-document", trust, "--tags", "Key="+discoveryTag+",Value="+cluster.Name)...)
	commands := []string{create.String()}
	attach := make([]Command, 0, len(policies))
	for _, policy := range policies {
		command := Cmd(awsCLI, awsArgs(cluster, "iam", "attach-role-policy", "--role-name", role,
			"--policy-arn", "arn:"+cluster.Partition+":iam::aws:policy/"+policy)...)
		attach = append(attach, command)
		commands = append(commands, command.String())
	}
	roleExists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role", "--role-name", role)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	attached := func(ctx context.Context) (map[string]bool, error) {
		var listed struct {
			AttachedPolicies []struct {
				PolicyName string `json:"PolicyName"`
			} `json:"AttachedPolicies"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "list-attached-role-policies", "--role-name",
			role)...), &listed)
		if err != nil {
			return nil, err
		}
		present := map[string]bool{}
		for _, policy := range listed.AttachedPolicies {
			present[policy.PolicyName] = true
		}
		return present, nil
	}
	return Step{
		Title:    title,
		Why:      why,
		Commands: commands,
		Check: func(ctx context.Context) (bool, error) {
			exists, err := roleExists(ctx)
			if err != nil || !exists {
				return false, err
			}
			present, err := attached(ctx)
			if err != nil {
				return false, err
			}
			for _, policy := range policies {
				if !present[policy] {
					return false, nil
				}
			}
			return true, nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			exists, err := roleExists(ctx)
			if err != nil {
				return err
			}
			if !exists {
				if err := runner.Run(ctx, create); err != nil {
					return err
				}
			}
			present, err := attached(ctx)
			if err != nil {
				return err
			}
			for i, policy := range policies {
				if present[policy] {
					continue
				}
				note("attaching " + policy)
				if err := runner.Run(ctx, attach[i]); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func controllerPolicy(cluster EKSCluster, names eksNames) string {
	partition, region, account, name := cluster.Partition, cluster.Region, cluster.Account, cluster.Name
	arn := func(service, resource string) string {
		return "arn:" + partition + ":" + service + ":" + region + ":" + account + ":" + resource
	}
	ec2 := func(resource string) string { return "arn:" + partition + ":ec2:" + region + ":*:" + resource }
	clusterTag := "aws:ResourceTag/kubernetes.io/cluster/" + name
	requestClusterTag := "aws:RequestTag/kubernetes.io/cluster/" + name
	instanceProfiles := "arn:" + partition + ":iam::" + account + ":instance-profile/*"
	statements := []any{
		map[string]any{"Sid": "AllowScopedEC2InstanceAccessActions", "Effect": "Allow",
			"Action": []string{"ec2:RunInstances", "ec2:CreateFleet"},
			"Resource": []string{ec2("image/*"), ec2("snapshot/*"), ec2("security-group/*"), ec2("subnet/*"),
				ec2("capacity-reservation/*")}},
		map[string]any{"Sid": "AllowScopedEC2LaunchTemplateAccessActions", "Effect": "Allow",
			"Action": []string{"ec2:RunInstances", "ec2:CreateFleet"}, "Resource": ec2("launch-template/*"),
			"Condition": map[string]any{"StringEquals": map[string]any{clusterTag: "owned"},
				"StringLike": map[string]any{"aws:ResourceTag/karpenter.sh/nodepool": "*"}}},
		map[string]any{"Sid": "AllowScopedEC2InstanceActionsWithTags", "Effect": "Allow",
			"Action": []string{"ec2:RunInstances", "ec2:CreateFleet", "ec2:CreateLaunchTemplate"},
			"Resource": []string{ec2("fleet/*"), ec2("instance/*"), ec2("volume/*"), ec2("network-interface/*"),
				ec2("launch-template/*"), ec2("spot-instances-request/*")},
			"Condition": map[string]any{"StringEquals": map[string]any{requestClusterTag: "owned",
				"aws:RequestTag/eks:eks-cluster-name": name},
				"StringLike": map[string]any{"aws:RequestTag/karpenter.sh/nodepool": "*"}}},
		map[string]any{"Sid": "AllowScopedResourceCreationTagging", "Effect": "Allow", "Action": "ec2:CreateTags",
			"Resource": []string{ec2("fleet/*"), ec2("instance/*"), ec2("volume/*"), ec2("network-interface/*"),
				ec2("launch-template/*"), ec2("spot-instances-request/*")},
			"Condition": map[string]any{"StringEquals": map[string]any{requestClusterTag: "owned",
				"aws:RequestTag/eks:eks-cluster-name": name,
				"ec2:CreateAction":                    []string{"RunInstances", "CreateFleet", "CreateLaunchTemplate"}},
				"StringLike": map[string]any{"aws:RequestTag/karpenter.sh/nodepool": "*"}}},
		map[string]any{"Sid": "AllowScopedResourceTagging", "Effect": "Allow", "Action": "ec2:CreateTags",
			"Resource": ec2("instance/*"),
			"Condition": map[string]any{"StringEquals": map[string]any{clusterTag: "owned"},
				"StringLike":           map[string]any{"aws:ResourceTag/karpenter.sh/nodepool": "*"},
				"StringEqualsIfExists": map[string]any{"aws:RequestTag/eks:eks-cluster-name": name},
				"ForAllValues:StringEquals": map[string]any{"aws:TagKeys": []string{"eks:eks-cluster-name",
					"karpenter.sh/nodeclaim", "Name"}}}},
		map[string]any{"Sid": "AllowScopedDeletion", "Effect": "Allow",
			"Action":   []string{"ec2:TerminateInstances", "ec2:DeleteLaunchTemplate"},
			"Resource": []string{ec2("instance/*"), ec2("launch-template/*")},
			"Condition": map[string]any{"StringEquals": map[string]any{clusterTag: "owned"},
				"StringLike": map[string]any{"aws:ResourceTag/karpenter.sh/nodepool": "*"}}},
		map[string]any{"Sid": "AllowRegionalReadActions", "Effect": "Allow",
			"Action": []string{"ec2:DescribeAvailabilityZones", "ec2:DescribeCapacityReservations",
				"ec2:DescribeImages", "ec2:DescribeInstances", "ec2:DescribeInstanceTypeOfferings",
				"ec2:DescribeInstanceTypes", "ec2:DescribeLaunchTemplates", "ec2:DescribeSecurityGroups",
				"ec2:DescribeSpotPriceHistory", "ec2:DescribeSubnets"},
			"Resource":  "*",
			"Condition": map[string]any{"StringEquals": map[string]any{"aws:RequestedRegion": region}}},
		map[string]any{"Sid": "AllowSSMReadActions", "Effect": "Allow", "Action": "ssm:GetParameter",
			"Resource": "arn:" + partition + ":ssm:" + region + "::parameter/aws/service/*"},
		map[string]any{"Sid": "AllowPricingReadActions", "Effect": "Allow", "Action": "pricing:GetProducts",
			"Resource": "*"},
		map[string]any{"Sid": "AllowInterruptionQueueActions", "Effect": "Allow",
			"Action":   []string{"sqs:DeleteMessage", "sqs:GetQueueUrl", "sqs:ReceiveMessage"},
			"Resource": arn("sqs", names.queue)},
		map[string]any{"Sid": "AllowPassingInstanceRole", "Effect": "Allow", "Action": "iam:PassRole",
			"Resource": "arn:" + partition + ":iam::" + account + ":role/" + names.nodeRole,
			"Condition": map[string]any{"StringEquals": map[string]any{"iam:PassedToService": []string{
				"ec2.amazonaws.com", "ec2.amazonaws.com.cn"}}}},
		map[string]any{"Sid": "AllowScopedInstanceProfileCreationActions", "Effect": "Allow",
			"Action": "iam:CreateInstanceProfile", "Resource": instanceProfiles,
			"Condition": map[string]any{"StringEquals": map[string]any{requestClusterTag: "owned",
				"aws:RequestTag/eks:eks-cluster-name": name, "aws:RequestTag/topology.kubernetes.io/region": region},
				"StringLike": map[string]any{"aws:RequestTag/karpenter.k8s.aws/ec2nodeclass": "*"}}},
		map[string]any{"Sid": "AllowScopedInstanceProfileTagActions", "Effect": "Allow",
			"Action": "iam:TagInstanceProfile", "Resource": instanceProfiles,
			"Condition": map[string]any{"StringEquals": map[string]any{clusterTag: "owned",
				"aws:ResourceTag/topology.kubernetes.io/region": region, requestClusterTag: "owned",
				"aws:RequestTag/eks:eks-cluster-name": name, "aws:RequestTag/topology.kubernetes.io/region": region},
				"StringLike": map[string]any{"aws:ResourceTag/karpenter.k8s.aws/ec2nodeclass": "*",
					"aws:RequestTag/karpenter.k8s.aws/ec2nodeclass": "*"}}},
		map[string]any{"Sid": "AllowScopedInstanceProfileActions", "Effect": "Allow",
			"Action": []string{"iam:AddRoleToInstanceProfile", "iam:RemoveRoleFromInstanceProfile",
				"iam:DeleteInstanceProfile"},
			"Resource": instanceProfiles,
			"Condition": map[string]any{"StringEquals": map[string]any{clusterTag: "owned",
				"aws:ResourceTag/topology.kubernetes.io/region": region},
				"StringLike": map[string]any{"aws:ResourceTag/karpenter.k8s.aws/ec2nodeclass": "*"}}},
		map[string]any{"Sid": "AllowInstanceProfileReadActions", "Effect": "Allow",
			"Action": []string{"iam:GetInstanceProfile", "iam:ListInstanceProfiles"}, "Resource": "*"},
		map[string]any{"Sid": "AllowAPIServerEndpointDiscovery", "Effect": "Allow", "Action": "eks:DescribeCluster",
			"Resource": arn("eks", "cluster/"+name)},
	}
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": statements})
}

func karpenterTrust(cluster EKSCluster, hostPath string) string {
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect": "Allow", "Principal": map[string]any{"Federated": oidcProviderARN(cluster, hostPath)},
		"Action": webIdentityAction,
		"Condition": map[string]any{"StringEquals": map[string]any{
			hostPath + ":aud": stsAudience,
			hostPath + ":sub": "system:serviceaccount:" + kube.KarpenterNamespace + ":" + kube.KarpenterServiceAccount,
		}}}}})
}

func controllerRoleStep(runner *Runner, cluster EKSCluster, names eksNames, hostPath string) Step {
	trust := karpenterTrust(cluster, hostPath)
	create := Cmd(awsCLI, awsArgs(cluster, "iam", "create-role", "--role-name", names.controllerRole,
		"--assume-role-policy-document", trust, "--tags", "Key="+discoveryTag+",Value="+cluster.Name)...)
	retrust := Cmd(awsCLI, awsArgs(cluster, "iam", "update-assume-role-policy", "--role-name", names.controllerRole,
		"--policy-document", trust)...)
	put := Cmd(awsCLI, awsArgs(cluster, "iam", "put-role-policy", "--role-name", names.controllerRole,
		"--policy-name", controllerPolicyName, "--policy-document", controllerPolicy(cluster, names))...)
	policyExists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role-policy", "--role-name",
			names.controllerRole, "--policy-name", controllerPolicyName)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title: "Create the controller role " + names.controllerRole,
		Why: "Karpenter's controller assumes this role with its service account token: only " +
			kube.KarpenterNamespace + "/" + kube.KarpenterServiceAccount + " on this cluster may. Its policy is " +
			"Karpenter's own, scoped to this cluster: it launches and terminates only instances tagged for " +
			cluster.Name + ", passes only " + names.nodeRole + ", and reads only the interruption queue " +
			names.queue + ".",
		Commands: []string{create.String(), put.String()},
		Check: func(ctx context.Context) (bool, error) {
			role, exists, err := getRole(ctx, runner, cluster, names.controllerRole)
			if err != nil || !exists || !sameDocument(role.Role.AssumeRolePolicyDocument, trust) {
				return false, err
			}
			return policyExists(ctx)
		},
		Apply: func(ctx context.Context, note func(string)) error {
			role, exists, err := getRole(ctx, runner, cluster, names.controllerRole)
			switch {
			case err != nil:
				return err
			case !exists:
				if err := runner.Run(ctx, create); err != nil {
					return err
				}
			case !sameDocument(role.Role.AssumeRolePolicyDocument, trust):
				note("trusting " + kube.KarpenterNamespace + "/" + kube.KarpenterServiceAccount + " through IRSA")
				if err := runner.Run(ctx, retrust); err != nil {
					return err
				}
			}
			present, err := policyExists(ctx)
			if err != nil || present {
				return err
			}
			note("adding " + controllerPolicyName)
			return runner.Run(ctx, put)
		},
	}
}

func queueARN(cluster EKSCluster, names eksNames) string {
	return "arn:" + cluster.Partition + ":sqs:" + cluster.Region + ":" + cluster.Account + ":" + names.queue
}

func queueStep(runner *Runner, cluster EKSCluster, names eksNames) Step {
	policy := compactJSON(map[string]any{"Version": "2012-10-17", "Id": "EC2InterruptionPolicy",
		"Statement": []any{
			map[string]any{"Effect": "Allow", "Principal": map[string]any{"Service": []string{
				"events.amazonaws.com", "sqs.amazonaws.com"}}, "Action": "sqs:SendMessage",
				"Resource": queueARN(cluster, names)},
			map[string]any{"Sid": "DenyHTTP", "Effect": "Deny", "Action": "sqs:*", "Resource": queueARN(cluster, names),
				"Condition": map[string]any{"Bool": map[string]any{"aws:SecureTransport": false}},
				"Principal": "*"},
		}})
	attributes := compactJSON(map[string]string{"MessageRetentionPeriod": "300", "SqsManagedSseEnabled": "true",
		"Policy": policy})
	create := Cmd(awsCLI, awsArgs(cluster, "sqs", "create-queue", "--queue-name", names.queue, "--attributes",
		attributes, "--tags", discoveryTag+"="+cluster.Name)...)
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "sqs", "get-queue-url", "--queue-name", names.queue)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title: "Create the interruption queue " + names.queue,
		Why: "AWS sends spot interruptions, rebalance recommendations, scheduled maintenance and instance state " +
			"changes here, so Karpenter drains a node before AWS takes it away. Messages expire after 5 minutes.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func rulesStep(runner *Runner, cluster EKSCluster, names eksNames) Step {
	type rule struct {
		name    string
		put     Command
		targets Command
	}
	rules := make([]rule, 0, len(interruptionRules))
	var commands []string
	for _, entry := range interruptionRules {
		name := names.rulePrefix + entry.suffix
		put := Cmd(awsCLI, awsArgs(cluster, "events", "put-rule", "--name", name, "--event-pattern",
			compactJSON(entry.pattern), "--tags", "Key="+discoveryTag+",Value="+cluster.Name)...)
		targets := Cmd(awsCLI, awsArgs(cluster, "events", "put-targets", "--rule", name, "--targets",
			compactJSON([]map[string]string{{"Id": queueTargetID, "Arn": queueARN(cluster, names)}}))...)
		rules = append(rules, rule{name: name, put: put, targets: targets})
		commands = append(commands, put.String(), targets.String())
	}
	targeted := func(ctx context.Context, name string) (bool, error) {
		var listed struct {
			Targets []struct {
				Arn string `json:"Arn"`
			} `json:"Targets"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "events", "list-targets-by-rule", "--rule", name)...),
			&listed)
		if NotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, target := range listed.Targets {
			if target.Arn == queueARN(cluster, names) {
				return true, nil
			}
		}
		return false, nil
	}
	return Step{
		Title:    "Route interruption events to " + names.queue,
		Why:      "Four EventBridge rules send the EC2 and AWS Health events Karpenter acts on to the queue.",
		Commands: commands,
		Check: func(ctx context.Context) (bool, error) {
			for _, entry := range rules {
				done, err := targeted(ctx, entry.name)
				if err != nil || !done {
					return false, err
				}
			}
			return true, nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			for _, entry := range rules {
				done, err := targeted(ctx, entry.name)
				if err != nil {
					return err
				}
				if done {
					continue
				}
				note("rule " + entry.name)
				if err := runner.Run(ctx, entry.put); err != nil {
					return err
				}
				if err := runner.Run(ctx, entry.targets); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func tagsStep(runner *Runner, cluster EKSCluster, resources []string) Step {
	var kept []string
	for _, resource := range resources {
		if resource != "" {
			kept = append(kept, resource)
		}
	}
	untagged := func(ctx context.Context) ([]string, []string, error) {
		var described struct {
			Tags []struct {
				ResourceID string `json:"ResourceId"`
				Value      string `json:"Value"`
			} `json:"Tags"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "ec2", "describe-tags", "--filters",
			"Name=resource-id,Values="+strings.Join(kept, ","), "Name=key,Values="+discoveryTag)...), &described)
		if err != nil {
			return nil, nil, err
		}
		tagged := map[string]string{}
		for _, tag := range described.Tags {
			tagged[tag.ResourceID] = tag.Value
		}
		var missing, foreign []string
		for _, resource := range kept {
			value, present := tagged[resource]
			switch {
			case !present:
				missing = append(missing, resource)
			case value != cluster.Name:
				foreign = append(foreign, resource+" ("+value+")")
			}
		}
		return missing, foreign, nil
	}
	create := Cmd(awsCLI, awsArgs(cluster, append([]string{"ec2", "create-tags", "--resources"},
		append(append([]string{}, kept...), "--tags", "Key="+discoveryTag+",Value="+cluster.Name)...)...)...)
	return Step{
		Title: fmt.Sprintf("Tag %d subnet(s) and the cluster security group for discovery", len(kept)-1),
		Why: "Karpenter picks subnets and security groups by the tag " + discoveryTag + "=" + cluster.Name +
			". A tag is only a label; the subnets and the security group are otherwise unchanged.",
		Commands: []string{create.String()},
		Check: func(ctx context.Context) (bool, error) {
			missing, _, err := untagged(ctx)
			return err == nil && len(missing) == 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			missing, foreign, err := untagged(ctx)
			if err != nil {
				return err
			}
			if len(foreign) > 0 {
				note("left as they are, tagged for another cluster: " + strings.Join(foreign, ", "))
			}
			if len(missing) == 0 {
				return nil
			}
			return runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, append([]string{"ec2", "create-tags", "--resources"},
				append(missing, "--tags", "Key="+discoveryTag+",Value="+cluster.Name)...)...)...))
		},
	}
}

func acceptsAccessEntries(mode string) bool {
	switch strings.ToUpper(mode) {
	case accessModeAPI, accessModeAPIAndConfigMap:
		return true
	}
	return false
}

func authenticationModeStep(runner *Runner, cluster EKSCluster) Step {
	update := Cmd(awsCLI, awsArgs(cluster, "eks", "update-cluster-config", "--name", cluster.Name,
		"--access-config", "authenticationMode="+accessModeAPIAndConfigMap)...)
	describe := Cmd(awsCLI, awsArgs(cluster, "eks", "describe-cluster", "--name", cluster.Name)...)
	switched := func(ctx context.Context) (bool, error) {
		var described eksDescription
		if err := runner.JSON(ctx, describe, &described); err != nil {
			return false, err
		}
		return acceptsAccessEntries(described.Cluster.AccessConfig.AuthenticationMode), nil
	}
	return Step{
		Title: "Let " + cluster.Name + " grant node access with access entries",
		Why: "The cluster authenticates nodes only through the aws-auth ConfigMap, and Karpenter's node role is " +
			"granted access with an access entry. " + accessModeAPIAndConfigMap + " adds access entries and keeps " +
			"every aws-auth mapping; EKS does not switch a cluster back to CONFIG_MAP.",
		Commands: []string{update.String()},
		Check:    switched,
		Apply: func(ctx context.Context, note func(string)) error {
			done, err := switched(ctx)
			if err != nil || done {
				return err
			}
			if err := runner.Run(ctx, update); err != nil {
				return err
			}
			note("EKS is switching the authentication mode; it usually takes a few minutes")
			done, err = waitFor(ctx, func() (bool, error) { return switched(ctx) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("EKS did not finish switching %s to %s within %s; run "+connectCommand+" again",
					cluster.Name, accessModeAPIAndConfigMap, crdWait)
			}
			return nil
		},
	}
}

func accessEntryStep(runner *Runner, cluster EKSCluster, names eksNames) Step {
	role := "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + names.nodeRole
	create := Cmd(awsCLI, awsArgs(cluster, "eks", "create-access-entry", "--cluster-name", cluster.Name,
		"--principal-arn", role, "--type", "EC2_LINUX")...)
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-access-entry", "--cluster-name",
			cluster.Name, "--principal-arn", role)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title:    "Let nodes with " + names.nodeRole + " join the cluster",
		Why:      "An EC2_LINUX access entry lets a node that runs with the node role register itself; it grants nothing else.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func podIdentityAddonStep(runner *Runner, cluster EKSCluster, why string) Step {
	create := Cmd(awsCLI, awsArgs(cluster, "eks", "create-addon", "--cluster-name", cluster.Name, "--addon-name",
		podIdentityAddon)...)
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-addon", "--cluster-name", cluster.Name,
			"--addon-name", podIdentityAddon)...))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title:    "Add the EKS Pod Identity Agent add-on",
		Why:      why,
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func helmStep(runner *Runner, target *kube.Target, cluster EKSCluster, names eksNames) Step {
	release := helmRelease{target: target, chart: karpenterChart, version: DefaultKarpenterVersion,
		release: karpenterRelease, namespace: kube.KarpenterNamespace, values: []string{
			"settings.clusterName=" + cluster.Name,
			"settings.interruptionQueue=" + names.queue,
			roleARNValue + "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + names.controllerRole,
			"dnsPolicy=Default",
			"controller.resources.requests.cpu=1",
			"controller.resources.requests.memory=1Gi",
			"controller.resources.limits.cpu=1",
			"controller.resources.limits.memory=1Gi",
		}, wait: true, timeout: helmTimeout}
	args := []string{"upgrade", "--install", karpenterRelease, karpenterChart, "--version", DefaultKarpenterVersion,
		"--namespace", kube.KarpenterNamespace}
	args = append(args, target.HelmArgs()...)
	for _, value := range release.values {
		args = append(args, "--set", value)
	}
	install := Cmd(helmCLI, append(args, "--wait", "--timeout", helmTimeout.String())...)
	return Step{
		Title: "Install Karpenter " + DefaultKarpenterVersion + " into " + kube.KarpenterNamespace,
		Why: "The chart installs Karpenter's resource definitions and its controller (two replicas), which runs on " +
			"Fargate and signs in with the controller role. dnsPolicy=Default lets it reach AWS before CoreDNS has " +
			"machines to run on. " + helmLibrary,
		Commands: []string{install.String()},
		Check: func(ctx context.Context) (bool, error) {
			return kube.KarpenterRunning(ctx, target)
		},
		Apply: func(ctx context.Context, note func(string)) error {
			note("helm is installing Karpenter and waiting for it to be ready")
			return runner.Helm(ctx, install, release)
		},
	}
}
