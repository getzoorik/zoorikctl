package cloud

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

func TestGuardRegistryCloud(t *testing.T) {
	for registry, want := range map[string]string{
		"apps.azurecr.io":                                      kube.CloudAzure,
		"apps-x1y2.azurecr.io/team":                            kube.CloudAzure,
		"111122223333.dkr.ecr.eu-west-1.amazonaws.com":         kube.CloudAWS,
		"111122223333.dkr.ecr.cn-north-1.amazonaws.com.cn/app": kube.CloudAWS,
		"ghcr.io/getzoorik":                                    "",
		"docker.io":                                            "",
		"":                                                     "",
	} {
		if got := GuardRegistryCloud(registry); got != want {
			t.Fatalf("GuardRegistryCloud(%q) = %q, want %q", registry, got, want)
		}
	}
}

func TestGuardRegistryPolicyReadsTheClusterAndSourcesAndPushesUnderGuard(t *testing.T) {
	document := guardRegistryPolicy(testEKS, []string{"111122223333.dkr.ecr.eu-west-1.amazonaws.com",
		"602401143452.dkr.ecr.us-west-2.amazonaws.com"}, "111122223333.dkr.ecr.eu-west-1.amazonaws.com/team")
	var policy struct {
		Statement []struct {
			Sid      string          `json:"Sid"`
			Action   json.RawMessage `json:"Action"`
			Resource json.RawMessage `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal([]byte(document), &policy); err != nil {
		t.Fatal(err)
	}
	var sids []string
	for _, statement := range policy.Statement {
		sids = append(sids, statement.Sid)
	}
	if want := []string{"SignInToRegistries", "ReadOwnCluster", "ReadAppImages", "PushPatchedImages"}; !reflect.
		DeepEqual(sids, want) {
		t.Fatalf("statements = %v, want %v", sids, want)
	}
	if got := string(policy.Statement[0].Resource); got != `"*"` {
		t.Fatalf("sign-in resource = %s", got)
	}
	if action, resource := string(policy.Statement[1].Action), string(policy.Statement[1].Resource); action !=
		`"eks:DescribeCluster"` || resource != `"arn:aws:eks:eu-west-1:111122223333:cluster/shop"` {
		t.Fatalf("cluster read = %s on %s", action, resource)
	}
	var read []string
	if err := json.Unmarshal(policy.Statement[2].Resource, &read); err != nil {
		t.Fatal(err)
	}
	if want := []string{"arn:aws:ecr:eu-west-1:111122223333:repository/*",
		"arn:aws:ecr:us-west-2:602401143452:repository/*"}; !reflect.DeepEqual(read, want) {
		t.Fatalf("read resources = %v, want %v", read, want)
	}
	if got := string(policy.Statement[3].Resource); got !=
		`"arn:aws:ecr:eu-west-1:111122223333:repository/team/guard/*"` {
		t.Fatalf("push resource = %s", got)
	}
	if !strings.Contains(string(policy.Statement[3].Action), "ecr:CreateRepository") {
		t.Fatalf("push actions = %s", policy.Statement[3].Action)
	}
	if strings.Contains(document, "Delete") {
		t.Fatal("the policy may delete")
	}
}

func TestGuardRegistryPolicyWithNothingPrivateReadsOnlyTheCluster(t *testing.T) {
	cluster := EKSCluster{Partition: "aws", Region: "ap-south-1", Account: "123456789012", Name: "shop"}
	want := `{"Statement":[{"Action":"ecr:GetAuthorizationToken","Effect":"Allow","Resource":"*",` +
		`"Sid":"SignInToRegistries"},{"Action":"eks:DescribeCluster","Effect":"Allow",` +
		`"Resource":"arn:aws:eks:ap-south-1:123456789012:cluster/shop","Sid":"ReadOwnCluster"}],` +
		`"Version":"2012-10-17"}`
	if got := guardRegistryPolicy(cluster, nil, ""); got != want {
		t.Fatalf("policy\n%s\nwant\n%s", got, want)
	}
}

func TestClusterReaderRoleOnlyReadsTheCluster(t *testing.T) {
	var role struct {
		Name             string
		Description      string
		Actions          []string
		NotActions       []string
		DataActions      []string
		NotDataActions   []string
		AssignableScopes []string
	}
	if err := json.Unmarshal([]byte(clusterReader.definition("sub")), &role); err != nil {
		t.Fatal(err)
	}
	if role.Name != "Zoorik Cluster Reader v1" ||
		role.Description != "Lets the zoorik-agent of one AKS cluster read that cluster. It changes nothing." ||
		!reflect.DeepEqual(role.Actions, []string{"Microsoft.ContainerService/managedClusters/read"}) ||
		!reflect.DeepEqual(role.AssignableScopes, []string{"/subscriptions/sub"}) ||
		len(role.NotActions)+len(role.DataActions)+len(role.NotDataActions) != 0 {
		t.Fatalf("role = %+v", role)
	}
}

func TestPlanGuardEKSRefusesAnAzureRegistry(t *testing.T) {
	grant := PlanGuardEKS(context.Background(), &Runner{}, Input{},
		Registries{Push: "apps.azurecr.io", Images: []string{"apps.azurecr.io"}})
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "not an ECR registry") {
		t.Fatalf("blockers = %+v", grant.Blockers)
	}
}

func TestPlanGuardAKSWithNothingPrivateGivesReadOnTheClusterOnly(t *testing.T) {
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
*) echo '[]' ;;
esac`)
	var ran []string
	runner := &Runner{OnRun: func(command Command) { ran = append(ran, command.String()) }}
	input := Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
	grant := PlanGuardAKS(context.Background(), runner, input, Registries{Images: []string{"docker.io", "ghcr.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	titles := titlesOf(grant.Steps)
	want := []string{`Define the role "Zoorik Cluster Reader v1" in subscription ` + subscription,
		`Assign "Zoorik Cluster Reader v1" to zoorik-agent-shop on shop only`}
	if len(titles) < len(want) || !reflect.DeepEqual(titles[len(titles)-len(want):], want) {
		t.Fatalf("steps = %v, want them to end with %v", titles, want)
	}
	cluster := AzureCluster{Subscription: subscription, ResourceGroup: "rg", Name: "shop"}
	assign := grant.Steps[len(grant.Steps)-1].Commands[0]
	for _, part := range []string{"--scope " + cluster.ID(), "--assignee-principal-type ServicePrincipal",
		"--role '<id of Zoorik Cluster Reader v1>'", "--description 'Zoorik Guard for " + cluster.ID() + "'"} {
		if !strings.Contains(assign, part) {
			t.Fatalf("%q is not in %s", part, assign)
		}
	}
	for _, command := range ran {
		if strings.Contains(command, "acr list") {
			t.Fatalf("Guard listed the registries with no registry to read: %s", command)
		}
	}
	if grant.Bind == nil {
		t.Fatal("no binding")
	}
}

// eksAgentRole fakes aws for an EKS cluster whose agent role zoorik-agent-shop, created by createdBy, EKS Pod
// Identity hands the agent, with the Guard policy policy.
func eksAgentRole(t *testing.T, createdBy, policy string) Input {
	t.Helper()
	clusterResource, parsed := kube.ParseClusterResource(testEKS.ARN())
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	role := "arn:aws:iam::111122223333:role/zoorik-agent-shop"
	fakeCLI(t, awsCLI, `case "$*" in
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"`+testEKS.ARN()+`","endpoint":"https://shop.example",
"status":"ACTIVE","identity":{"oidc":{"issuer":"https://oidc.eks.eu-west-1.amazonaws.com/id/ABC"}}}}' ;;
"eks list-pod-identity-associations"*) echo '{"associations":[{"associationId":"a-1"}]}' ;;
"eks describe-pod-identity-association"*) echo '{"association":{"associationId":"a-1","roleArn":"`+role+`"}}' ;;
"eks describe-addon"*) echo '{}' ;;
"iam get-role-policy"*) echo '{"PolicyDocument":`+policy+`}' ;;
"iam get-role "*) echo '{"Role":{"Arn":"`+role+`","AssumeRolePolicyDocument":`+agentPodIdentityTrust(testEKS)+`,
"Tags":[{"Key":"zoorik-cluster","Value":"`+testEKS.ARN()+`"},{"Key":"zoorik-created-by","Value":"`+createdBy+`"}]}}' ;;
*) exit 1 ;;
esac`)
	return Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
}

func TestPlanGuardEKSWithNothingPrivateGivesReadOnTheClusterOnly(t *testing.T) {
	input := eksAgentRole(t, createdByZoorikctl, "{}")
	grant := PlanGuardEKS(context.Background(), &Runner{}, input, Registries{Images: []string{"docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	var policy string
	for _, step := range grant.Steps {
		if step.Title == "Allow zoorik-agent-shop to read this cluster" {
			policy = step.Commands[0]
		}
	}
	if !strings.Contains(policy, "--policy-name "+guardPolicyOf(testEKS)) ||
		!strings.Contains(policy, "'"+guardRegistryPolicy(testEKS, nil, "")+"'") {
		t.Fatalf("steps %v, policy step %s", titlesOf(grant.Steps), policy)
	}
}

func TestPlanGuardAKSPullsFromTheAppsRegistriesAndPushesToTheGuardRegistry(t *testing.T) {
	const subscription = "00000000-0000-0000-0000-000000000000"
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/" + subscription +
		"/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	registry := "/subscriptions/" + subscription + "/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/"
	fakeCLI(t, azureCLI, `case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
"acr list"*) echo '[{"id":"`+registry+`apps","loginServer":"apps.azurecr.io"},
{"id":"`+registry+`patched","loginServer":"Patched.azurecr.io"}]' ;;
*) echo '[]' ;;
esac`)
	input := Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
	grant := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{Push: "patched.azurecr.io/team",
		Images: []string{"apps.azurecr.io", "docker.io", "gone.azurecr.io", "patched.azurecr.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	titles := titlesOf(grant.Steps)
	want := []string{`Assign "AcrPull" to zoorik-agent-shop on apps.azurecr.io`,
		`Assign "AcrPush" to zoorik-agent-shop on patched.azurecr.io`}
	if len(titles) < len(want) || !reflect.DeepEqual(titles[len(titles)-len(want):], want) {
		t.Fatalf("steps = %v, want them to end with %v", titles, want)
	}
	pull, push := grant.Steps[len(grant.Steps)-2].Commands[0], grant.Steps[len(grant.Steps)-1].Commands[0]
	cluster := AzureCluster{Subscription: subscription, ResourceGroup: "rg", Name: "shop"}
	if !strings.Contains(pull, "--role "+acrPull.ID+" ") || !strings.Contains(push, "--role "+acrPush.ID+" ") {
		t.Fatalf("the printed commands name a role: %s / %s", pull, push)
	}
	if !strings.Contains(push, "--scope "+registry+"patched") ||
		!strings.Contains(push, "--description 'Zoorik Guard for "+cluster.ID()+"'") {
		t.Fatalf("push command = %s", push)
	}
	if notes := strings.Join(grant.Notes, " "); !strings.Contains(notes, "gone.azurecr.io") {
		t.Fatalf("notes = %v", grant.Notes)
	}
	if grant.Bind == nil {
		t.Fatal("no binding")
	}
}

func TestDisconnectRemovesTheGuardAssignmentsOfThisCluster(t *testing.T) {
	mine := guardDescription(testAKS)
	fakeCLI(t, azureCLI, `case "$*" in
"role assignment list"*"--role 7f951dda-4ed3-4680-a7ca-43fe172d538d "*) echo '[{"id":"pull-mine","description":"`+mine+`"},
{"id":"pull-other","description":"Zoorik Guard for /subscriptions/sub/resourceGroups/rg/providers/x/other"}]' ;;
"role assignment list"*"--role 8311e382-0749-4cb8-b61a-304f252e45ec "*) echo '[{"id":"push-mine","description":"`+mine+`"}]' ;;
"role definition list"*"--name Zoorik Cluster Reader v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader"}]' ;;
"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader "*) echo '[{"id":"read-mine","description":"`+mine+`"},
{"id":"read-other","description":"Zoorik Guard for /subscriptions/sub/resourceGroups/rg/providers/x/other"}]' ;;
*) echo '[]' ;;
esac`)
	var plan Plan
	if !planGuardCleanupAKS(context.Background(), &Runner{}, &plan, testAKS) {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	want := []string{"Remove Guard's role assignments in subscription sub"}
	if got := titlesOf(plan.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if command := plan.Steps[0].Commands[0]; !strings.Contains(command, "--ids pull-mine push-mine read-mine -o none") {
		t.Fatalf("command = %s", command)
	}
}

// moduleWrites lists the commands, planned or run, that would change a Terraform module's identity or role: an Azure
// identity, credential, role or assignment, an IAM role, its policies or tags, or an EKS Pod Identity association.
func moduleWrites(commands []string) []string {
	changes := []string{"identity create", "federated-credential create", "federated-credential update",
		"role definition create", "role definition update", "role assignment create", "role assignment delete",
		"iam create-", "iam update-", "iam put-", "iam delete-", "iam tag-", "iam untag-", "iam attach-", "iam detach-",
		"create-pod-identity-association", "update-pod-identity-association", "delete-pod-identity-association"}
	var writes []string
	for _, command := range commands {
		if slices.ContainsFunc(changes, func(change string) bool { return strings.Contains(command, change) }) {
			writes = append(writes, command)
		}
	}
	return writes
}

// planned lists every command the plan's steps would run.
func planned(steps []Step) []string {
	var commands []string
	for _, step := range steps {
		commands = append(commands, step.Commands...)
	}
	return commands
}

func heldWhats(held []Held) []string {
	whats := make([]string, 0, len(held))
	for _, right := range held {
		whats = append(whats, right.What)
	}
	return whats
}

func lackingOf(t *testing.T, held []Held) []string {
	t.Helper()
	var lacking []string
	for _, right := range held {
		in, err := right.Check(context.Background())
		if err != nil {
			t.Fatalf("checking %s: %v", right.What, err)
		}
		if !in {
			lacking = append(lacking, right.What+": "+right.Fix)
		}
	}
	return lacking
}

// terraformAKS fakes az for an AKS cluster whose agent identity zoorik-agent-shop the Terraform module made, with
// AcrPull on apps.azurecr.io and nothing on patched.azurecr.io.
func terraformAKS(t *testing.T) Input {
	t.Helper()
	const subscription = "00000000-0000-0000-0000-000000000000"
	clusterResource, parsed := kube.ParseClusterResource("/subscriptions/" + subscription +
		"/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	cluster := AzureCluster{Subscription: subscription, ResourceGroup: "rg", Name: "shop"}
	registry := "/subscriptions/" + subscription +
		"/resourceGroups/rg/providers/Microsoft.ContainerRegistry/registries/"
	nodeManagerJSON := compactJSON(nodeManagerActions)
	fakeCLI(t, azureCLI, `case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity list"*) echo '[{"id":"/subscriptions/`+subscription+`/resourceGroups/rg/providers/x/zoorik-agent-shop",
"name":"zoorik-agent-shop","resourceGroup":"rg","clientId":"client","principalId":"agent",
"tags":{"zoorik-cluster":"`+cluster.ID()+`","zoorik-created-by":"terraform"}}]' ;;
"identity federated-credential list"*) echo '[{"name":"zoorik-agent","issuer":"https://issuer/",
"subject":"system:serviceaccount:zoorik-agent:zoorik-agent"}]' ;;
"identity show"*) echo '{"principalId":"agent","clientId":"client"}' ;;
"acr list"*) echo '[{"id":"`+registry+`apps","loginServer":"apps.azurecr.io"},
{"id":"`+registry+`patched","loginServer":"patched.azurecr.io"}]' ;;
"role assignment list"*"--role 7f951dda-4ed3-4680-a7ca-43fe172d538d "*) echo '[{"scope":"`+registry+`apps","principalId":"agent"}]' ;;
"role definition list"*"--name Zoorik Node Manager v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-manager","permissions":[
{"actions":`+nodeManagerJSON+`}]}]' ;;
"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-manager "*) echo '[{"scope":"`+cluster.ID()+`","principalId":"agent"}]' ;;
"role definition list"*"--name Zoorik Cluster Reader v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader","permissions":[
{"actions":["Microsoft.ContainerService/managedClusters/read"]}]}]' ;;
"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader "*) echo '[{"scope":"`+cluster.ID()+`","principalId":"agent"}]' ;;
*" create "*|*" update "*|*" delete "*) exit 1 ;;
*) echo '[]' ;;
esac`)
	return Input{Resource: &clusterResource, Occupant: "client", Target: &kube.Target{
		ServerURL: "https://shop.example:443", Clientset: fake.NewSimpleClientset()}}
}

func TestPlanGuardAKSLeavesATerraformIdentitysRightsAndNamesWhatItLacks(t *testing.T) {
	input := terraformAKS(t)
	grant := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{Push: "patched.azurecr.io",
		Images: []string{"apps.azurecr.io", "docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if len(grant.Steps) != 0 || grant.Module != "zoorik-agent-shop" {
		t.Fatalf("module %q, steps %v", grant.Module, titlesOf(grant.Steps))
	}
	if want := []string{`cluster read: "Zoorik Cluster Reader v1" on shop`, "read on apps.azurecr.io",
		"push to patched.azurecr.io"}; !reflect.DeepEqual(heldWhats(grant.Held), want) {
		t.Fatalf("held %v, want %v", heldWhats(grant.Held), want)
	}
	want := []string{"push to patched.azurecr.io: set the Terraform module's guard_registry to the registry"}
	if got := lackingOf(t, grant.Held); !reflect.DeepEqual(got, want) {
		t.Fatalf("lacking %v, want %v", got, want)
	}
	if grant.Bind == nil {
		t.Fatal("no binding")
	}
}

func TestPlanNodeDeletionAKSLeavesATerraformIdentitysRights(t *testing.T) {
	input := terraformAKS(t)
	var ran []string
	runner := &Runner{OnRun: func(command Command) { ran = append(ran, command.String()) }}
	grant := PlanNodeDeletionAKS(context.Background(), runner, input)
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if len(grant.Steps) != 0 {
		t.Fatalf("steps %v", titlesOf(grant.Steps))
	}
	want := []string{`node removal: "Zoorik Node Manager v1" on shop`,
		`machine offers: "Zoorik Machine Offer Reader v2" on subscription 00000000-0000-0000-0000-000000000000`}
	if got := heldWhats(grant.Held); !reflect.DeepEqual(got, want) {
		t.Fatalf("held %v, want %v", got, want)
	}
	lacking := []string{`machine offers: "Zoorik Machine Offer Reader v2" on subscription ` +
		"00000000-0000-0000-0000-000000000000: apply the Terraform module again"}
	if got := lackingOf(t, grant.Held); !reflect.DeepEqual(got, lacking) {
		t.Fatalf("lacking %v, want %v", got, lacking)
	}
	if writes := moduleWrites(append(planned(grant.Steps), ran...)); len(writes) > 0 {
		t.Fatalf("connect changes the module's identity: %v", writes)
	}
}

func TestPlanGuardEKSLeavesATerraformRolesRightsAndNamesWhatItLacks(t *testing.T) {
	apps, other := "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "444455556666.dkr.ecr.eu-west-1.amazonaws.com"
	before := `{"Version":"2012-10-17","Statement":[{"Sid":"SignInToRegistries","Effect":"Allow",` +
		`"Action":"ecr:GetAuthorizationToken","Resource":"*"},{"Sid":"ReadAppImages","Effect":"Allow",` +
		`"Action":["ecr:BatchGetImage"],"Resource":["arn:aws:ecr:eu-west-1:111122223333:repository/*"]}]}`
	input := eksAgentRole(t, createdByTerraform, before)
	var ran []string
	runner := &Runner{OnRun: func(command Command) { ran = append(ran, command.String()) }}
	grant := PlanGuardEKS(context.Background(), runner, input, Registries{Push: apps + "/team",
		Images: []string{apps, other, "docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if grant.Module != "zoorik-agent-shop" {
		t.Fatalf("module %q", grant.Module)
	}
	want := []string{
		"cluster read: eks:DescribeCluster on shop: apply the Terraform module again",
		"read on " + other + ": add the registry to the Terraform module's app_registries",
		"push to " + apps + "/team: set the Terraform module's guard_registry to the registry",
	}
	if got := lackingOf(t, grant.Held); !reflect.DeepEqual(got, want) {
		t.Fatalf("lacking %v, want %v", got, want)
	}
	if writes := moduleWrites(append(planned(grant.Steps), ran...)); len(writes) > 0 {
		t.Fatalf("connect changes the module's role: %v", writes)
	}
}

func TestDisconnectRemovesGuardsAssignmentsInEverySubscriptionItCanRead(t *testing.T) {
	mine := guardDescription(testAKS)
	fakeCLI(t, azureCLI, `case "$*" in
"account list"*) echo '[{"id":"sub","tenantId":"t","state":"Enabled"},
{"id":"other","tenantId":"t","state":"Enabled"}]' ;;
"role definition list"*"--subscription other "*) exit 1 ;;
"role definition list"*"--name Zoorik Cluster Reader v1 "*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader"}]' ;;
"role assignment list"*"--subscription sub "*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-reader "*) echo '[{"id":"read-mine",
"description":"`+mine+`"}]' ;;
"role assignment list"*"--subscription other "*"--role 7f951dda-4ed3-4680-a7ca-43fe172d538d "*) echo '[{"id":"pull-other",
"description":"`+mine+`"}]' ;;
*) echo '[]' ;;
esac`)
	var plan Plan
	if !planGuardCleanupAKS(context.Background(), &Runner{}, &plan, testAKS) {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	want := []string{"Remove Guard's role assignments in subscription sub",
		"Remove Guard's role assignments in subscription other"}
	if got := titlesOf(plan.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if command := plan.Steps[1].Commands[0]; !strings.Contains(command, "--ids pull-other -o none") {
		t.Fatalf("command = %s", command)
	}
}
