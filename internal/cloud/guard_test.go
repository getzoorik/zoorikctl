package cloud

import (
	"context"
	"encoding/json"
	"reflect"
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

func TestGuardRegistryPolicyReadsSourcesAndPushesUnderGuard(t *testing.T) {
	document := guardRegistryPolicy("aws", []string{"111122223333.dkr.ecr.eu-west-1.amazonaws.com",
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
	if want := []string{"SignInToRegistries", "ReadAppImages", "PushPatchedImages"}; !reflect.DeepEqual(sids, want) {
		t.Fatalf("statements = %v, want %v", sids, want)
	}
	if got := string(policy.Statement[0].Resource); got != `"*"` {
		t.Fatalf("sign-in resource = %s", got)
	}
	var read []string
	if err := json.Unmarshal(policy.Statement[1].Resource, &read); err != nil {
		t.Fatal(err)
	}
	if want := []string{"arn:aws:ecr:eu-west-1:111122223333:repository/*",
		"arn:aws:ecr:us-west-2:602401143452:repository/*"}; !reflect.DeepEqual(read, want) {
		t.Fatalf("read resources = %v, want %v", read, want)
	}
	if got := string(policy.Statement[2].Resource); got != `"arn:aws:ecr:eu-west-1:111122223333:repository/team/guard/*"` {
		t.Fatalf("push resource = %s", got)
	}
	if !strings.Contains(string(policy.Statement[2].Action), "ecr:CreateRepository") {
		t.Fatalf("push actions = %s", policy.Statement[2].Action)
	}
	if strings.Contains(document, "Delete") {
		t.Fatal("the policy may delete")
	}
}

func TestGuardRegistryPolicyWithoutPushOnlyReads(t *testing.T) {
	document := guardRegistryPolicy("aws", nil, "")
	if strings.Contains(document, "PushPatchedImages") || strings.Contains(document, "ReadAppImages") {
		t.Fatalf("policy = %s", document)
	}
}

func TestPlanGuardEKSRefusesAnAzureRegistry(t *testing.T) {
	grant := PlanGuardEKS(context.Background(), &Runner{}, Input{},
		Registries{Push: "apps.azurecr.io", Images: []string{"apps.azurecr.io"}})
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "not an ECR registry") {
		t.Fatalf("blockers = %+v", grant.Blockers)
	}
}

func TestPlanGuardWithNothingPrivateChangesNothing(t *testing.T) {
	registries := Registries{Images: []string{"docker.io", "ghcr.io"}}
	if grant := PlanGuardAKS(context.Background(), &Runner{}, Input{}, registries); len(grant.Steps)+
		len(grant.Blockers) != 0 || grant.Bind != nil {
		t.Fatalf("AKS plan = %+v", grant.Plan)
	}
	if grant := PlanGuardEKS(context.Background(), &Runner{}, Input{}, registries); len(grant.Steps)+
		len(grant.Blockers) != 0 || grant.Bind != nil {
		t.Fatalf("EKS plan = %+v", grant.Plan)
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
	push := grant.Steps[len(grant.Steps)-1].Commands[0]
	cluster := AzureCluster{Subscription: subscription, ResourceGroup: "rg", Name: "shop"}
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
"role assignment list"*"--role AcrPull "*) echo '[{"id":"pull-mine","description":"`+mine+`"},
{"id":"pull-other","description":"Zoorik Guard for /subscriptions/sub/resourceGroups/rg/providers/x/other"}]' ;;
"role assignment list"*"--role AcrPush "*) echo '[{"id":"push-mine","description":"`+mine+`"}]' ;;
*) echo '[]' ;;
esac`)
	var plan Plan
	if !planGuardCleanupAKS(context.Background(), &Runner{}, &plan, testAKS) {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	want := []string{"Remove Guard's registry role assignments in subscription sub"}
	if got := titlesOf(plan.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if command := plan.Steps[0].Commands[0]; !strings.Contains(command, "--ids pull-mine push-mine -o none") {
		t.Fatalf("command = %s", command)
	}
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
"role assignment list"*"--role AcrPull "*) echo '[{"scope":"`+registry+`apps","principalId":"agent"}]' ;;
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
	if want := []string{"read on apps.azurecr.io", "push to patched.azurecr.io"}; !reflect.DeepEqual(
		heldWhats(grant.Held), want) {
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
	grant := PlanNodeDeletionAKS(context.Background(), &Runner{}, input)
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
}

func TestPlanGuardEKSLeavesATerraformRolesRightsAndNamesWhatItLacks(t *testing.T) {
	cluster := EKSCluster{Partition: "aws", Region: "eu-west-1", Account: "111122223333", Name: "shop"}
	clusterResource, parsed := kube.ParseClusterResource(cluster.ARN())
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	role := "arn:aws:iam::111122223333:role/zoorik-agent-shop"
	apps, other := "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "444455556666.dkr.ecr.eu-west-1.amazonaws.com"
	fakeCLI(t, awsCLI, `case "$*" in
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"`+cluster.ARN()+`","endpoint":"https://shop.example",
"status":"ACTIVE","identity":{"oidc":{"issuer":"https://oidc.eks.eu-west-1.amazonaws.com/id/ABC"}}}}' ;;
"eks list-pod-identity-associations"*) echo '{"associations":[{"associationId":"a-1"}]}' ;;
"eks describe-pod-identity-association"*) echo '{"association":{"associationId":"a-1","roleArn":"`+role+`"}}' ;;
"eks describe-addon"*) echo '{}' ;;
"iam get-role-policy"*) echo '{"PolicyDocument":`+guardRegistryPolicy("aws", []string{apps}, "")+`}' ;;
"iam get-role "*) echo '{"Role":{"Arn":"`+role+`","AssumeRolePolicyDocument":`+agentPodIdentityTrust(cluster)+`,
"Tags":[{"Key":"zoorik-cluster","Value":"`+cluster.ARN()+`"},{"Key":"zoorik-created-by","Value":"terraform"}]}}' ;;
*) exit 1 ;;
esac`)
	input := Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
	grant := PlanGuardEKS(context.Background(), &Runner{}, input, Registries{Push: apps + "/team",
		Images: []string{apps, other, "docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if grant.Module != "zoorik-agent-shop" {
		t.Fatalf("module %q", grant.Module)
	}
	for _, step := range grant.Steps {
		for _, command := range step.Commands {
			if strings.Contains(command, "put-role-policy") || strings.Contains(command, "pod-identity-association") {
				t.Fatalf("connect changes the module's role: %s", command)
			}
		}
	}
	want := []string{
		"read on " + other + ": add the registry to the Terraform module's app_registries",
		"push to " + apps + "/team: set the Terraform module's guard_registry to the registry",
	}
	if got := lackingOf(t, grant.Held); !reflect.DeepEqual(got, want) {
		t.Fatalf("lacking %v, want %v", got, want)
	}
}
