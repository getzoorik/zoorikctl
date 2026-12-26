package cloud

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

var testEKS = EKSCluster{Partition: "aws", Region: "eu-west-1", Account: "111122223333", Name: "shop"}

var testAKS = AzureCluster{Subscription: "sub", ResourceGroup: "rg", Name: "shop"}

func intPointer(value int) *int {
	return &value
}

func TestNodeRemovalPolicyKeepsSevenStatements(t *testing.T) {
	karpenter := "arn:aws:iam::111122223333:role/KarpenterControllerRole-shop"
	document := nodeRemovalPolicy(testEKS, "zoorik-agent-shop", []string{karpenter})
	var policy struct {
		Statement []struct {
			Sid      string `json:"Sid"`
			Action   any    `json:"Action"`
			Resource any    `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(document), &policy); err != nil {
		t.Fatal(err)
	}
	var sids []string
	for _, statement := range policy.Statement {
		sids = append(sids, statement.Sid)
	}
	want := []string{"DescribeGroupsAndInstances", "ReadMachineOffers", "ConfirmOwnGrant", "CheckKarpenterRole",
		"TerminateInThisClustersGroups", "TerminateInThisClustersNodeGroups", "ReadVCPUQuotas"}
	if !reflect.DeepEqual(sids, want) {
		t.Fatalf("statements = %v, want %v", sids, want)
	}
	reads := policy.Statement[1]
	if !reflect.DeepEqual(reads.Action, []any{"ec2:DescribeInstanceTypeOfferings", "ec2:DescribeInstanceTypes",
		"ec2:GetSpotPlacementScores", "ec2:DescribeAvailabilityZones"}) || reads.Resource != "*" {
		t.Fatalf("read statement = %+v", reads)
	}
	if check := policy.Statement[3]; check.Action != "iam:SimulatePrincipalPolicy" ||
		!reflect.DeepEqual(check.Resource, []any{karpenter}) {
		t.Fatalf("Karpenter role statement = %+v", check)
	}
	quotas, _ := policy.Statement[6].Resource.([]any)
	if policy.Statement[6].Action != "servicequotas:GetServiceQuota" || len(quotas) != 18 ||
		!slices.Contains(quotas, any("arn:aws:servicequotas:eu-west-1:111122223333:ec2/L-1216C47A")) ||
		!slices.Contains(quotas, any("arn:aws:servicequotas:eu-west-1:111122223333:ec2/L-34B43A08")) {
		t.Fatalf("quota statement = %+v", policy.Statement[6])
	}
	if strings.Contains(nodeRemovalPolicy(testEKS, "zoorik-agent-shop", nil), "CheckKarpenterRole") {
		t.Fatal("the policy checks a Karpenter role it was not given")
	}
}

func TestOfferReaderRoleOnlyReads(t *testing.T) {
	var role struct {
		Name             string
		Actions          []string
		NotActions       []string
		DataActions      []string
		NotDataActions   []string
		AssignableScopes []string
	}
	if err := json.Unmarshal([]byte(offerReader.definition("sub")), &role); err != nil {
		t.Fatal(err)
	}
	if role.Name != "Zoorik Machine Offer Reader v2" ||
		!reflect.DeepEqual(role.Actions, []string{"Microsoft.Compute/skus/read",
			"Microsoft.Compute/locations/usages/read", "Microsoft.Compute/locations/placementScores/generate/action",
			"Microsoft.PolicyInsights/checkPolicyRestrictions/read"}) ||
		!reflect.DeepEqual(role.AssignableScopes, []string{"/subscriptions/sub"}) ||
		len(role.NotActions)+len(role.DataActions)+len(role.NotDataActions) != 0 {
		t.Fatalf("role = %+v", role)
	}
}

func TestConnectAssignsTheOfferReaderRoleOnTheSubscriptionByID(t *testing.T) {
	const subscription = "00000000-0000-0000-0000-000000000000"
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/" + subscription +
		"/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
"role definition list"*"--name Zoorik Machine Offer Reader v2 "*) echo "${OFFER_ROLE:-[]}" ;;
"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-offer "*) echo "${OFFER_ASSIGNED:-[]}" ;;
"role assignment create"*) [ -z "$DENIED" ] || { echo "ERROR: (AuthorizationFailed) no access" >&2; exit 1; } ;;
*) echo '[]' ;;
esac`)
	var ran []Command
	runner := &Runner{OnRun: func(command Command) { ran = append(ran, command) }}
	input := Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
	grant := PlanNodeDeletionAKS(context.Background(), runner, input)
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	titles := titlesOf(grant.Steps)
	want := []string{
		`Define the role "Zoorik Node Manager v1" in subscription ` + subscription,
		`Assign "Zoorik Node Manager v1" to zoorik-agent-shop on shop only`,
		`Define the role "Zoorik Machine Offer Reader v2" in subscription ` + subscription,
		`Assign "Zoorik Machine Offer Reader v2" to zoorik-agent-shop on subscription ` + subscription,
	}
	if len(titles) < len(want) || !reflect.DeepEqual(titles[len(titles)-len(want):], want) {
		t.Fatalf("steps = %v, want them to end with %v", titles, want)
	}
	assign := grant.Steps[len(grant.Steps)-1]
	if !strings.HasSuffix(assign.Commands[0], "--scope /subscriptions/"+subscription+" -o none") {
		t.Fatalf("assignment command = %s", assign.Commands[0])
	}

	t.Setenv("OFFER_ROLE", `[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-offer","permissions":[{"actions":["Microsoft.Compute/skus/read",`+
		`"Microsoft.Compute/locations/usages/read","Microsoft.Compute/locations/placementScores/generate/action",`+
		`"Microsoft.PolicyInsights/checkPolicyRestrictions/read"]}]}]`)
	ran = nil
	if err := assign.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	var created *Command
	for i := range ran {
		if strings.Join(ran[i].Args[:3], " ") == "role assignment create" {
			created = &ran[i]
		}
	}
	if created == nil || argAfter(*created, "--role") != "/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-offer" ||
		argAfter(*created, "--scope") != "/subscriptions/"+subscription ||
		argAfter(*created, "--assignee-object-id") != "agent" {
		t.Fatalf("assigned with %v", created)
	}
	if kept := assign.Kept(); kept != "" {
		t.Fatalf("kept = %q", kept)
	}
	t.Setenv("OFFER_ROLE", "[]")
	t.Setenv("OFFER_ASSIGNED", `[{"principalId":"agent","scope":"/subscriptions/`+subscription+`"}]`)
	if inPlace, err := assign.Check(context.Background()); err != nil || !inPlace {
		t.Fatalf("in place = %v, %v after assigning, while Azure does not list the role by name", inPlace, err)
	}

	t.Setenv("DENIED", "yes")
	if err := assign.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatalf("a sign-in that may not assign on the subscription stopped the grant: %v", err)
	}
	if kept := assign.Kept(); !strings.HasPrefix(kept, "not granted, as your sign-in may not assign \"Zoorik "+
		"Machine Offer Reader v2\" on subscription "+subscription) {
		t.Fatalf("kept = %q", kept)
	}
}

func TestDisconnectRemovesTheSpotQuotaRoleOfThisCluster(t *testing.T) {
	fakeCLI(t, azureCLI, `
cluster=/subscriptions/sub/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop
case "$*" in
"role definition list"*"--name Zoorik Node Manager v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-manager"}]' ;;
"role definition list"*"--name Zoorik Spot Quota Reader v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-quota"}]' ;;
"role definition list"*"--name Zoorik Spot Capacity Reader v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-capacity"}]' ;;
"role assignment list"*"--scope $cluster --role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-manager "*)
	echo "[{\"id\":\"as-manager\",\"principalId\":\"agent\",\"scope\":\"$cluster\"}]" ;;
"role assignment list"*"--scope /subscriptions/sub --role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-quota "*)
	echo '[{"id":"as-quota","principalId":"agent","scope":"/subscriptions/sub"},
{"id":"as-other","principalId":"other","scope":"/subscriptions/sub"}]' ;;
"role assignment list"*"--scope /subscriptions/sub --role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-capacity "*)
	echo '[{"id":"as-capacity","principalId":"agent","scope":"/subscriptions/sub"}]' ;;
"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-quota --all"*) echo "$QUOTA_ALL" ;;
"identity show"*) echo "ERROR: (ResourceNotFound) was not found" >&2; exit 3 ;;
*) echo '[]' ;;
esac`)
	quotaRemoval := `Remove the "Zoorik Spot Quota Reader v1" assignment of the agent's identity on subscription sub`
	quotaDeletion := `Delete the role "Zoorik Spot Quota Reader v1"`
	for _, test := range []struct {
		name      string
		all       string
		deleted   bool
		otherNote string
	}{
		{"only this cluster", `[{"id":"as-quota","principalId":"agent","scope":"/subscriptions/sub"}]`, true, ""},
		{"another cluster too", `[{"id":"as-quota","principalId":"agent","scope":"/subscriptions/sub"},` +
			`{"id":"as-other","principalId":"other","scope":"/subscriptions/sub"}]`, false,
			`The role "Zoorik Spot Quota Reader v1" stays: 1 other assignment(s) in subscription sub still use it.`},
	} {
		t.Setenv("QUOTA_ALL", test.all)
		var ran []Command
		runner := &Runner{OnRun: func(command Command) { ran = append(ran, command) }}
		var plan Plan
		planCleanupAKS(context.Background(), runner, &plan, testAKS, aksCluster{})
		if len(plan.Blockers) > 0 {
			t.Fatalf("%s: blocked: %+v", test.name, plan.Blockers)
		}
		want := []string{quotaRemoval,
			`Remove the "Zoorik Spot Capacity Reader v1" assignment of the agent's identity on subscription sub`,
			`Remove the "Zoorik Node Manager v1" assignments on shop`, `Delete the role "Zoorik Node Manager v1"`}
		if test.deleted {
			want = append(want, quotaDeletion)
		}
		want = append(want, `Delete the role "Zoorik Spot Capacity Reader v1"`)
		if got := titlesOf(plan.Steps); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: steps = %v, want %v", test.name, got, want)
		}
		if test.otherNote != "" && !slices.Contains(plan.Notes, test.otherNote) {
			t.Fatalf("%s: notes = %v", test.name, plan.Notes)
		}
		removal, removeQuota := plan.Steps[0], "az role assignment delete --subscription sub --ids as-quota -o none"
		if !reflect.DeepEqual(removal.Commands, []string{removeQuota}) {
			t.Fatalf("%s: removal = %v", test.name, removal.Commands)
		}
		if why := plan.Steps[1].Why; why != "It let the identity read spot vCPU quotas and spot placement scores in "+
			"this subscription; it was made for the agent. Other clusters' assignments of the role stay." {
			t.Fatalf("%s: the earlier role's removal says %q", test.name, why)
		}
		ran = nil
		if err := removal.Apply(context.Background(), func(string) {}); err != nil {
			t.Fatal(err)
		}
		if last := ran[len(ran)-1].String(); last != removeQuota {
			t.Fatalf("%s: removed with %s", test.name, last)
		}
	}
}

func TestNodeManagerRoleCannotChangePools(t *testing.T) {
	if slices.Contains(nodeManagerActions, "Microsoft.ContainerService/managedClusters/agentPools/write") {
		t.Fatal("the Node Manager role may write agent pools")
	}
	if !slices.Contains(nodeManagerActions,
		"Microsoft.ContainerService/managedClusters/agentPools/deleteMachines/action") {
		t.Fatal("the Node Manager role cannot delete machines")
	}
	if slices.Contains(legacyNodeRemovalRoles, nodeManagerRole) {
		t.Fatal("the Node Manager role is listed as legacy")
	}
}

func argAfter(command Command, flag string) string {
	for i, arg := range command.Args {
		if arg == flag && i+1 < len(command.Args) {
			return command.Args[i+1]
		}
	}
	return ""
}

func TestAutoModeBuiltInPoolsCommand(t *testing.T) {
	role := "arn:aws:iam::111122223333:role/auto-node"
	off := autoModeBuiltInPoolsCommand(testEKS, "", []string{})
	if got := argAfter(off, "--compute-config"); got != `{"enabled":true,"nodePools":[]}` {
		t.Fatalf("all off: compute config %s", got)
	}
	kept := autoModeBuiltInPoolsCommand(testEKS, role, []string{"system"})
	want := `{"enabled":true,"nodePools":["system"],"nodeRoleArn":"` + role + `"}`
	if got := argAfter(kept, "--compute-config"); got != want {
		t.Fatalf("kept: compute config %s, want %s", got, want)
	}
	for _, command := range []Command{off, kept} {
		if argAfter(command, "--kubernetes-network-config") != `{"elasticLoadBalancing":{"enabled":true}}` ||
			argAfter(command, "--storage-config") != `{"blockStorage":{"enabled":true}}` {
			t.Fatalf("missing the load balancing or block storage config: %v", command.Args)
		}
	}
}

func TestAutoModeSwitchOffPutsBackTheAccessEntryItRemoved(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	script := `#!/bin/sh
case "$2" in
describe-access-entry)
	[ -e "` + state + `.entry" ] && { echo '{}'; exit 0; }
	echo "An error occurred (ResourceNotFoundException)" >&2; exit 254 ;;
update-cluster-config)
	touch "` + state + `.off"; [ -n "$KEEP_ENTRY" ] || rm -f "` + state + `.entry" ;;
describe-cluster)
	pools='"general-purpose","system"'; [ -e "` + state + `.off" ] && pools=''
	echo "{\"cluster\":{\"status\":\"ACTIVE\",\"computeConfig\":{\"enabled\":true,\"nodePools\":[$pools]}}}"
	exit 0 ;;
create-access-entry)
	touch "` + state + `.entry" ;;
esac
echo '{}'
`
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	role := "arn:aws:iam::111122223333:role/auto-node"
	for _, keep := range []bool{false, true} {
		for _, file := range []string{state + ".off", state + ".entry"} {
			_ = os.Remove(file)
		}
		if err := os.WriteFile(state+".entry", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		keepEntry := ""
		if keep {
			keepEntry = "yes"
		}
		t.Setenv("KEEP_ENTRY", keepEntry)
		var ran []string
		runner := &Runner{OnRun: func(command Command) {
			ran = append(ran, command.Args[1])
			if command.Args[1] == "update-cluster-config" &&
				argAfter(command, "--compute-config") != `{"enabled":true,"nodePools":[]}` {
				t.Errorf("switch-off sent %s", argAfter(command, "--compute-config"))
			}
		}}
		if err := autoModeBuiltInPoolsOffStep(runner, testEKS, role, nil).Apply(context.Background(),
			func(string) {}); err != nil {
			t.Fatal(err)
		}
		recreated := slices.Contains(ran, "create-access-entry") && slices.Contains(ran, "associate-access-policy")
		if recreated == keep {
			t.Fatalf("entry kept by EKS %v, commands %v", keep, ran)
		}
	}
}

func TestAKSRecordLeavesOutNodeAutoProvisioningPools(t *testing.T) {
	shown := aksCluster{AgentPoolProfiles: []aksPoolProfile{
		{Name: "userpool", Mode: "User"},
		{Name: "aksmanagedap", Mode: "Machines", Count: intPointer(2)},
		{Name: "nodepool1", Mode: "System", Count: intPointer(3), EnableAutoScaling: true, MinCount: intPointer(1),
			MaxCount: intPointer(5)},
	}}
	key, value := aksRecord(shown)
	want := `{"napAtConnect":"off","defaultNodePools":"Auto","pools":[{"name":"nodepool1","mode":"System",` +
		`"count":3,"autoscaler":true,"minCount":1,"maxCount":5},{"name":"userpool","mode":"User",` +
		`"autoscaler":false}]}`
	if key != "aks.json" || value != want {
		t.Fatalf("%s = %s, want %s", key, value, want)
	}
	if _, empty := aksRecord(aksCluster{}); strings.Contains(empty, "null") {
		t.Fatalf("empty record has a null: %s", empty)
	}
}

func TestEKSRecord(t *testing.T) {
	groups := []managedNodegroup{{Name: "workers"}}
	groups[0].ScalingConfig.MinSize, groups[0].ScalingConfig.MaxSize = intPointer(2), intPointer(6)
	groups[0].ScalingConfig.DesiredSize = intPointer(3)
	autoscaling := []autoScalingGroup{{Name: "self-managed", MinSize: 1, MaxSize: 4, DesiredCapacity: 2}}

	key, value := eksRecord(eksDescription{}, groups, autoscaling)
	want := `{"nodeGroups":[{"name":"workers","minSize":2,"maxSize":6,"desiredSize":3}],"autoscalingGroups":[` +
		`{"name":"self-managed","minSize":1,"maxSize":4,"desiredCapacity":2}]}`
	if key != "eks.json" || value != want {
		t.Fatalf("%s = %s, want %s", key, value, want)
	}

	var auto eksDescription
	if err := json.Unmarshal([]byte(`{"cluster":{"computeConfig":{"enabled":true,"nodePools":["general-purpose",`+
		`"system"],"nodeRoleArn":"arn:aws:iam::111122223333:role/auto-node"}}}`), &auto); err != nil {
		t.Fatal(err)
	}
	_, value = eksRecord(auto, nil, nil)
	want = `{"autoMode":{"nodePools":["general-purpose","system"],"nodeRoleArn":` +
		`"arn:aws:iam::111122223333:role/auto-node"},"nodeGroups":[],"autoscalingGroups":[]}`
	if value != want {
		t.Fatalf("auto mode record = %s, want %s", value, want)
	}
}

func TestNAPBlocker(t *testing.T) {
	azure := func(change func(*aksCluster)) aksCluster {
		shown := aksCluster{AgentPoolProfiles: []aksPoolProfile{{Name: "nodepool1", Mode: "System"}}}
		shown.NetworkProfile.NetworkPlugin = "azure"
		change(&shown)
		return shown
	}
	cases := []struct {
		name   string
		shown  aksCluster
		what   string
		remedy string
	}{
		{"azure cni", azure(func(*aksCluster) {}), "", ""},
		{"kubenet", azure(func(c *aksCluster) { c.NetworkProfile.NetworkPlugin = "kubenet" }), "kubenet",
			"az aks update --subscription sub --resource-group rg --name shop --network-plugin azure " +
				"--network-plugin-mode overlay --pod-cidr <range>. Every machine restarts."},
		{"no plugin", azure(func(c *aksCluster) { c.NetworkProfile.NetworkPlugin = "" }),
			"The none network plugin", noFix},
		{"calico", azure(func(c *aksCluster) { c.NetworkProfile.NetworkPolicy = "calico" }), "Calico", noFix},
		{"service principal", azure(func(c *aksCluster) {
			c.ServicePrincipalProfile = &struct {
				ClientID string `json:"clientId"`
			}{ClientID: "0000"}
		}), "Service principal",
			"az aks update --subscription sub --resource-group rg --name shop --enable-managed-identity. Every " +
				"machine restarts."},
		{"managed identity", azure(func(c *aksCluster) {
			c.ServicePrincipalProfile = &struct {
				ClientID string `json:"clientId"`
			}{ClientID: "msi"}
		}), "", ""},
		{"ipv6 only", azure(func(c *aksCluster) { c.NetworkProfile.IPFamilies = []string{"IPv6"} }), "IPv6-only",
			noFix},
		{"dual stack", azure(func(c *aksCluster) { c.NetworkProfile.IPFamilies = []string{"IPv4", "IPv6"} }), "", ""},
		{"windows", azure(func(c *aksCluster) {
			c.AgentPoolProfiles = append(c.AgentPoolProfiles, aksPoolProfile{Name: "win", OSType: "Windows"})
		}), "Windows pools", noFix},
		{"basic lb custom vnet", azure(func(c *aksCluster) {
			c.NetworkProfile.LoadBalancerSku = "Basic"
			c.AgentPoolProfiles[0].VnetSubnetID = "subnet"
		}), "Basic Load Balancer in a custom VNet", noFix},
		{"basic lb own vnet", azure(func(c *aksCluster) { c.NetworkProfile.LoadBalancerSku = "basic" }), "", ""},
		{"dynamic pod subnet", azure(func(c *aksCluster) { c.AgentPoolProfiles[0].PodSubnetID = "pods" }),
			"Dynamic Pod Subnet", noFix},
	}
	for _, test := range cases {
		blocker := napBlocker(test.shown, testAKS)
		switch {
		case test.what == "" && blocker != nil:
			t.Errorf("%s: blocked by %q", test.name, blocker.What)
		case test.what != "" && (blocker == nil || blocker.What != test.what || blocker.Remedy != test.remedy):
			t.Errorf("%s: got %+v, want %q with %q", test.name, blocker, test.what, test.remedy)
		}
	}
}

// onSystem has the texts be those zoorikctl prints on this operating system.
func onSystem(t *testing.T, name string) {
	t.Helper()
	before := operatingSystem
	operatingSystem = name
	t.Cleanup(func() { operatingSystem = before })
}

func TestOldAzureCLIRemedies(t *testing.T) {
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/00000000-0000-0000-0000-000000000000/" +
		"resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
*help*) ;;
"aks show"*) echo '{"fqdn":"shop.example","networkProfile":{"networkPlugin":"azure","networkPluginMode":"overlay",
"networkDataplane":"cilium"},"identity":{"type":"SystemAssigned"}}' ;;
*) echo '{}' ;;
esac`)
	input := Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
	for system, homebrew := range map[string]string{"linux": "",
		"darwin": " (with Homebrew: `brew uninstall azure-cli`, then `brew install --cask azure-cli`)"} {
		onSystem(t, system)
		for what, test := range map[string]struct {
			plan Plan
			want string
		}{
			"node auto provisioning": {PlanAKS(context.Background(), &Runner{}, input), "Run `az upgrade`" + homebrew +
				", or `az extension add --name aks-preview`, and run this again. Nothing has been changed."},
			"workload identity": {PlanNodeDeletionAKS(context.Background(), &Runner{}, input).Plan, "Run `az upgrade`" +
				homebrew + " and run this again. Nothing has been changed."},
		} {
			if blockers := test.plan.Blockers; len(blockers) != 1 || blockers[0].Remedy != test.want {
				t.Errorf("%s on %s: %v, want %s", what, system, blockers, test.want)
			}
		}
	}
}

func TestNAPOnStepLeavesBuiltInPoolsOff(t *testing.T) {
	step := napOnStep(&Runner{}, testAKS, Cmd(azureCLI), nil)
	want := "az aks update --subscription sub --resource-group rg --name shop --node-provisioning-mode Auto " +
		"--node-provisioning-default-pools None -o none"
	if !reflect.DeepEqual(step.Commands, []string{want}) {
		t.Fatalf("commands = %v", step.Commands)
	}
}

func TestConnectChangesNoMachineOfTheSystemPool(t *testing.T) {
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/00000000-0000-0000-0000-000000000000/" +
		"resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
*help*) echo '--node-provisioning-mode --node-provisioning-default-pools' ;;
"aks show"*) echo '{"fqdn":"shop.example","networkProfile":{"networkPlugin":"azure","networkPluginMode":"overlay",
"networkDataplane":"cilium"},"agentPoolProfiles":[{"name":"nodepool1","mode":"System","enableAutoScaling":true,
"count":1,"minCount":1,"maxCount":3}]}' ;;
*) echo '{}' ;;
esac`)
	plan := PlanAKS(context.Background(), &Runner{}, Input{Resource: &clusterResource,
		Found:  kube.Autoprovisioner{ClusterAutoscaler: true, ClusterAutoscalerNamespace: "kube-system"},
		Target: &kube.Target{ServerURL: "https://shop.example:443", Clientset: fake.NewSimpleClientset()}})
	want := []string{"Turn off the cluster autoscaler on node pool nodepool1",
		"Turn on node auto provisioning for shop, without its built-in pools",
		"Delete the cluster autoscaler's last status kube-system/cluster-autoscaler-status"}
	if got := titlesOf(plan.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
}

func TestEKSSummary(t *testing.T) {
	held := eksSummary(ProvisionerKarpenter, true)
	if !strings.Contains(held, "The node group that runs Karpenter keeps the machines Karpenter needs.") {
		t.Fatalf("held summary: %s", held)
	}
	auto := eksSummary(ProvisionerAutoMode, false)
	if !strings.Contains(auto, "EKS Auto Mode's built-in pools, except one that an app needs, and") ||
		strings.Contains(auto, "Karpenter needs") || strings.Contains(auto, "system pool") {
		t.Fatalf("auto mode summary: %s", auto)
	}
}

func TestSwitchOffSaysThePoolsAreDecidedJustBefore(t *testing.T) {
	stay := ", or can't move off its machines without stopping"
	for what, test := range map[string]struct{ why, want string }{
		"AKS": {napBuiltInPoolsOffStep(&Runner{}, testAKS, Cmd(azureCLI)).Why, "zoorikctl checks the apps once more just " +
			"before: while one is pinned to either pool" + stay + ", both stay on."},
		"EKS Auto Mode": {autoModeBuiltInPoolsOffStep(&Runner{}, testEKS, "role", nil).Why, "zoorikctl checks the apps " +
			"once more just before: a pool stays on while one is pinned to it" + stay + "."},
		"the AKS summary": {aksSummary, "built-in pools, unless an app needs one, and"},
		"a pool kept on": {autoModeBuiltInPoolsOffStep(&Runner{}, testEKS, "role", []string{"system"}).Title,
			"Switch off EKS Auto Mode's built-in pools, keeping system for its apps"},
	} {
		if !strings.Contains(test.why, test.want) {
			t.Errorf("%s: %q does not say %q", what, test.why, test.want)
		}
	}
}

func TestInstallsKarpenterCarriesOnAnInstallThatStopped(t *testing.T) {
	dir := t.TempDir()
	script := `#!/bin/sh
[ -n "$PROFILE_ROLE" ] || { echo "ResourceNotFoundException" >&2; exit 254; }
printf '{"fargateProfile":{"status":"ACTIVE","podExecutionRoleArn":"%s"}}' "$PROFILE_ROLE"
`
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	zoorikctls := fargateRoleARN(testEKS, namesFor(testEKS))
	running := []kube.ControllerState{{Ready: 1}}
	classes := []kube.AutoprovisionerClass{{Kind: kube.KindEC2NodeClass, Name: kube.DefaultProvisionerName}}
	var auto eksDescription
	if err := json.Unmarshal([]byte(`{"cluster":{"computeConfig":{"enabled":true}}}`), &auto); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name      string
		described eksDescription
		found     kube.Autoprovisioner
		profile   string
		want      bool
	}{
		{"nothing runs", eksDescription{}, kube.Autoprovisioner{}, "", true},
		{"auto mode", auto, kube.Autoprovisioner{AutoModeServed: true, NodePoolsServed: true}, "", false},
		{"auto mode off, its resources left", eksDescription{}, kube.Autoprovisioner{AutoModeServed: true,
			NodePoolsServed: true}, "", true},
		{"customer's, auto mode's resources left", eksDescription{}, kube.Autoprovisioner{AutoModeServed: true,
			NodePoolsServed: true, EC2ClassesServed: true, Controllers: running, Classes: classes}, "", false},
		{"customer's, its class not named default", eksDescription{}, kube.Autoprovisioner{NodePoolsServed: true,
			EC2ClassesServed: true, Controllers: running}, "", false},
		{"customer's on Fargate, not ready", eksDescription{}, kube.Autoprovisioner{NodePoolsServed: true,
			EC2ClassesServed: true}, "arn:aws:iam::111122223333:role/customer", false},
		{"zoorikctl's, controller not ready", eksDescription{}, kube.Autoprovisioner{NodePoolsServed: true,
			EC2ClassesServed: true, Classes: classes}, zoorikctls, true},
		{"zoorikctl's, class not made", eksDescription{}, kube.Autoprovisioner{NodePoolsServed: true,
			EC2ClassesServed: true, Controllers: running}, zoorikctls, true},
		{"zoorikctl's, complete", eksDescription{}, kube.Autoprovisioner{NodePoolsServed: true,
			EC2ClassesServed: true, Controllers: running, Classes: classes}, zoorikctls, false},
	} {
		t.Setenv("PROFILE_ROLE", test.profile)
		got, err := installsKarpenter(context.Background(), &Runner{}, testEKS, test.described, test.found)
		if err != nil || got != test.want {
			t.Errorf("%s: %v, %v, want %v", test.name, got, err, test.want)
		}
	}
}

func TestFargateProfileWaitsForItsNewRole(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	script := `#!/bin/sh
case "$2" in
describe-fargate-profile)
	[ -e "` + state + `.made" ] || { echo "ResourceNotFoundException" >&2; exit 254; }
	echo '{"fargateProfile":{"status":"ACTIVE"}}' ;;
create-fargate-profile)
	[ -z "$DENIED" ] || { echo "AccessDeniedException" >&2; exit 254; }
	[ -e "` + state + `.tried" ] && { touch "` + state + `.made"; exit 0; }
	touch "` + state + `.tried"
	echo "InvalidParameterException: Misconfigured PodExecutionRole Trust Policy" >&2; exit 254 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	step := fargateProfileStep(&Runner{}, testEKS, namesFor(testEKS), []string{"subnet-a"})
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatalf("the role settled: %v", err)
	}
	if err := os.Remove(state + ".made"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENIED", "yes")
	if err := step.Apply(context.Background(), func(string) {}); err == nil {
		t.Fatal("a refusal that is not the role's was retried away")
	}
}

func TestPrivateSubnets(t *testing.T) {
	dir := t.TempDir()
	tables := `{"RouteTables":[` +
		`{"Associations":[{"Main":true}],"Routes":[{"GatewayId":"local"}]},` +
		`{"Associations":[{"SubnetId":"subnet-public"}],"Routes":[{"GatewayId":"igw-1"}]},` +
		`{"Associations":[{"SubnetId":"subnet-nat"}],"Routes":[{"GatewayId":"local"}]}]}`
	script := "#!/bin/sh\ncat <<'EOF'\n" + tables + "\nEOF\n"
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	private, err := privateSubnets(context.Background(), &Runner{}, testEKS, "vpc-1",
		[]string{"subnet-public", "subnet-nat", "subnet-main"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(private, []string{"subnet-nat", "subnet-main"}) {
		t.Fatalf("private = %v", private)
	}
}

func TestPlanNodeDeletionEKSLeavesATerraformRoleAndNamesWhatItMisses(t *testing.T) {
	const agent, custom = "zoorik-agent-shop", "arn:aws:iam::111122223333:role/custom-karpenter"
	module := karpenterControllerRole(testEKS)
	karpenter := []runtime.Object{
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "karpenter", Namespace: "kube-system",
			Labels: map[string]string{"app.kubernetes.io/name": "karpenter"}},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				ServiceAccountName: "karpenter"}}}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "karpenter", Namespace: "kube-system",
			Annotations: map[string]string{kube.EKSRoleARNAnnotation: custom}}},
	}
	for name, test := range map[string]struct {
		karpenter []runtime.Object
		policy    string
		want      []string
	}{
		"Karpenter runs with a role the module does not check": {karpenter, nodeRemovalPolicy(testEKS, agent,
			[]string{module}), []string{"Karpenter's role check: iam:SimulatePrincipalPolicy on " + custom +
			`: set the Terraform module's karpenter_role_arns to ["` + custom + `"], then apply it again`}},
		"the module lists Karpenter's role": {karpenter, nodeRemovalPolicy(testEKS, agent, []string{module, custom}),
			nil},
		"the module's default role is not checked": {nil, nodeRemovalPolicy(testEKS, agent, nil), []string{
			"Karpenter's role check: iam:SimulatePrincipalPolicy on " + module + ": apply the Terraform module again"}},
		"the policy allows nothing": {nil, "{}", []string{
			"node removal and machine offers: the inline policy " + nodeRemovalPolicyOf(testEKS) + " as zoorikctl " +
				"writes it: apply the Terraform module again",
			"Karpenter's role check: iam:SimulatePrincipalPolicy on " + module + ": apply the Terraform module again"}},
	} {
		t.Run(name, func(t *testing.T) {
			input := eksAgentRole(t, createdByTerraform, test.policy)
			input.Target.Clientset = fake.NewSimpleClientset(test.karpenter...)
			var ran []string
			runner := &Runner{OnRun: func(command Command) { ran = append(ran, command.String()) }}
			grant := PlanNodeDeletionEKS(context.Background(), runner, input)
			if len(grant.Blockers) > 0 {
				t.Fatalf("blocked: %+v", grant.Blockers)
			}
			if got := lackingOf(t, grant.Held); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("lacking %v, want %v", got, test.want)
			}
			if writes := moduleWrites(append(planned(grant.Steps), ran...)); len(writes) > 0 {
				t.Fatalf("connect changes the module's role: %v", writes)
			}
		})
	}
}
