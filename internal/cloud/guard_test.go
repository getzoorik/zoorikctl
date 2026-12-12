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
	if grant.CannotRun == nil || !strings.Contains(grant.CannotRun.What, "not an ECR registry") {
		t.Fatalf("cannot run = %+v", grant.CannotRun)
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
"securityProfile":{"workloadIdentity":{"enabled":true}},"identityProfile":{"kubeletidentity":{"objectId":"kubelet"}}}' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
"role assignment list"*"--assignee-object-id kubelet "*) echo '[{"roleDefinitionName":"AcrPull"}]' ;;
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
