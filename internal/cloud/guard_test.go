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

func TestOtherCloudGuardRegistryRefusesTheOtherCloud(t *testing.T) {
	for _, test := range []struct {
		cloud, registry, want string
	}{
		{kube.CloudAWS, "apps.azurecr.io/team", "is not an ECR registry, and this is an EKS cluster"},
		{kube.CloudAzure, "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "is not an Azure container registry, " +
			"and this is an AKS cluster"},
		{kube.CloudAzure, "apps.azurecr.io", ""},
		{kube.CloudAWS, "111122223333.dkr.ecr.eu-west-1.amazonaws.com/team", ""},
		{kube.CloudLocal, "apps.azurecr.io", ""},
	} {
		blocker := OtherCloudGuardRegistry(test.cloud, test.registry)
		switch {
		case test.want == "" && blocker != nil:
			t.Errorf("%s, %s: refused: %+v", test.cloud, test.registry, blocker)
		case test.want != "" && (blocker == nil || !strings.Contains(blocker.What, test.want) ||
			!strings.HasSuffix(blocker.Remedy, "Nothing has been applied.")):
			t.Errorf("%s, %s: %+v, want %q", test.cloud, test.registry, blocker, test.want)
		}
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
	grant, _ := PlanGuardAKS(context.Background(), runner, input, Registries{Images: []string{"docker.io", "ghcr.io"}})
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
	grant, _ := PlanGuardEKS(context.Background(), &Runner{}, input, Registries{Images: []string{"docker.io"}})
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

const guardSubscription = "00000000-0000-0000-0000-000000000000"

var (
	guardRegistries = "/subscriptions/" + guardSubscription + "/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/"

	guardCluster = AzureCluster{Subscription: guardSubscription, ResourceGroup: "rg", Name: "shop"}
)

func definitionID(id string) string {
	return "/subscriptions/" + guardSubscription + "/providers/Microsoft.Authorization/roleDefinitions/" + id
}

// guardAz puts a fake az alone on PATH, for the AKS cluster shop whose kubelet identity is kubelet and whose tenant
// holds the registries apps, patched and old. cases answer before the defaults; every command is logged to the
// returned file.
func guardAz(t *testing.T, cases string) (Input, string) {
	t.Helper()
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	script := `#!/bin/sh
echo "$*" >> ` + ran + `
case "$*" in
` + cases + `
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}},"identityProfile":{"kubeletidentity":{"objectId":"kubelet"}}}' ;;
"identity list"*) echo '[{"name":"zoorik-agent-shop","resourceGroup":"rg","principalId":"agent",
"tags":{"zoorik-cluster":"` + guardCluster.ID() + `"}}]' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
"acr list"*) echo '[{"id":"` + guardRegistries + `apps","loginServer":"apps.azurecr.io"},
{"id":"` + guardRegistries + `patched","loginServer":"patched.azurecr.io"},
{"id":"` + guardRegistries + `old","loginServer":"old.azurecr.io"}]' ;;
*) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, azureCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	resource, parsed := kube.ParseClusterResource(guardCluster.ID())
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	return Input{Resource: &resource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}, ran
}

func ranCommands(t *testing.T, ran string) string {
	t.Helper()
	commands, err := os.ReadFile(ran)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(commands)
}

func TestCheckGuardRegistryAKSAcceptsARegistryTheNodesPullFrom(t *testing.T) {
	const kubeletOnPatched = `"role assignment list"*"--assignee-object-id kubelet "*"registries/patched "*`
	for name, cases := range map[string]string{
		"a direct AcrPull, on the registry or inherited": kubeletOnPatched + `"--include-inherited "*) ` +
			`echo '[{"roleDefinitionId":"` + definitionID("7f951dda-4ed3-4680-a7ca-43fe172d538d") + `"}]' ;;`,
		"a role held through a group": kubeletOnPatched + `"--include-groups"*) echo '[{"principalId":"team",` +
			`"roleDefinitionId":"` + definitionID("b93aa761-3e63-49ed-ac28-beffa264f7ac") + `"}]' ;;`,
		"a custom role that pulls": kubeletOnPatched + `) echo '[{"roleDefinitionId":"` + definitionID("custom") + `"}]' ;;
"role definition list"*"--name custom "*) echo '[{"permissions":[{"actions":["Microsoft.ContainerRegistry/*/read"],
"notActions":[]}]}]' ;;`,
		"a custom role whose data actions pull": kubeletOnPatched + `) echo '[{"roleDefinitionId":"` +
			definitionID("custom") + `"}]' ;;
"role definition list"*"--name custom "*) echo '[{"permissions":[{"actions":[],
"dataActions":["Microsoft.ContainerRegistry/registries/repositories/content/read"],"notDataActions":[]}]}]' ;;`,
		"anonymous pull": `"acr list"*) echo '[{"id":"` + guardRegistries + `patched","loginServer":"patched.azurecr.io",` +
			`"anonymousPullEnabled":true}]' ;;`,
	} {
		t.Run(name, func(t *testing.T) {
			input, ran := guardAz(t, cases)
			checked := CheckGuardRegistryAKS(context.Background(), &Runner{}, input, "patched.azurecr.io/team",
				[]string{"apps.azurecr.io", "patched.azurecr.io"})
			if checked.CannotRun != nil || len(checked.Blockers) > 0 {
				t.Fatalf("refused %+v, blocked %+v", checked.CannotRun, checked.Blockers)
			}
			for _, command := range strings.Split(ranCommands(t, ran), "\n") {
				if strings.Contains(command, " create ") || strings.Contains(command, " delete ") ||
					strings.Contains(command, " update ") {
					t.Fatalf("the check changed something: %s", command)
				}
			}
		})
	}
}

func TestCheckGuardRegistryAKSRefusesARegistryTheNodesDoNotPullFrom(t *testing.T) {
	input, _ := guardAz(t, `"role assignment list"*"--assignee-object-id kubelet "*"registries/apps "*)
echo '[{"roleDefinitionId":"`+definitionID("7f951dda-4ed3-4680-a7ca-43fe172d538d")+`"}]' ;;
"role assignment list"*"--assignee-object-id kubelet "*"registries/patched "*)
echo '[{"roleDefinitionId":"`+definitionID("custom")+`"}]' ;;
"role definition list"*"--name custom "*) echo '[{"permissions":[{"actions":["*"],
"notActions":["Microsoft.ContainerRegistry/registries/pull/read"]}]}]' ;;`)
	checked := CheckGuardRegistryAKS(context.Background(), &Runner{}, input, "patched.azurecr.io",
		[]string{"apps.azurecr.io", "patched.azurecr.io"})
	if checked.CannotRun == nil {
		t.Fatalf("accepted; blocked %+v", checked.Blockers)
	}
	if want := "The nodes of shop cannot pull Guard's patched images from patched.azurecr.io."; checked.CannotRun.What !=
		want {
		t.Fatalf("what = %q, want %q", checked.CannotRun.What, want)
	}
	for _, want := range []string{"such as apps.azurecr.io", "az aks update --subscription " + guardSubscription +
		" --resource-group rg --name shop --attach-acr " + guardRegistries + "patched", "Nothing has been applied."} {
		if !strings.Contains(checked.CannotRun.Remedy, want) {
			t.Fatalf("%q is not in the remedy %q", want, checked.CannotRun.Remedy)
		}
	}
}

func TestCheckGuardRegistryAKSSaysWhenItCannotRead(t *testing.T) {
	for name, cases := range map[string]string{
		"the role assignments": `"role assignment list"*) echo 'ERROR: (AuthorizationFailed) no' >&2; exit 1 ;;`,
		"the registry":         `"acr list"*) echo '[]' ;;`,
		"the sign-in":          `"account show"*) echo 'ERROR: Please run az login' >&2; exit 1 ;;`,
	} {
		t.Run(name, func(t *testing.T) {
			input, _ := guardAz(t, cases)
			checked := CheckGuardRegistryAKS(context.Background(), &Runner{}, input, "patched.azurecr.io", nil)
			if checked.CannotRun != nil || len(checked.Blockers) == 0 {
				t.Fatalf("refused %+v, blocked %+v", checked.CannotRun, checked.Blockers)
			}
		})
	}
}

func TestCheckGuardRegistryEKSAcceptsOnlyARegistryOfTheClustersAccountItsPodsPullFrom(t *testing.T) {
	const own, other = "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "444455556666.dkr.ecr.eu-west-1.amazonaws.com"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(`#!/bin/sh
case "$*" in
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"`+testEKS.ARN()+`","endpoint":"https://shop.example"}}' ;;
*) exit 1 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	resource, _ := kube.ParseClusterResource(testEKS.ARN())
	input := Input{Resource: &resource, Target: &kube.Target{ServerURL: "https://shop.example",
		Clientset: fake.NewSimpleClientset()}}
	images := []string{own, other, "docker.io"}
	checked := CheckGuardRegistryEKS(context.Background(), &Runner{}, input, own+"/team", images)
	if checked.CannotRun != nil || len(checked.Blockers) > 0 {
		t.Fatalf("refused %+v, blocked %+v", checked.CannotRun, checked.Blockers)
	}
	for _, registry := range []string{other, "111122223333.dkr.ecr.us-east-1.amazonaws.com"} {
		checked := CheckGuardRegistryEKS(context.Background(), &Runner{}, input, registry, images)
		if checked.CannotRun == nil || !strings.Contains(checked.CannotRun.Remedy, "such as "+own) {
			t.Fatalf("%s: refused %+v, blocked %+v", registry, checked.CannotRun, checked.Blockers)
		}
	}
	t.Setenv("PATH", t.TempDir())
	checked = CheckGuardRegistryEKS(context.Background(), &Runner{}, input, own, images)
	if checked.CannotRun != nil || len(checked.Blockers) == 0 {
		t.Fatalf("without aws: refused %+v, blocked %+v", checked.CannotRun, checked.Blockers)
	}
}

// guardPushes answers the list of the agent identity's role assignments: Guard's AcrPush on patched and old, Guard's
// AcrPull on apps, and an AcrPush on mine that is not Guard's.
func guardPushes() string {
	assignment := func(id, registry, role, description string) string {
		return `{"id":"` + id + `","scope":"` + guardRegistries + registry + `","roleDefinitionId":"` + definitionID(role) +
			`","description":"` + description + `"}`
	}
	mine := guardDescription(guardCluster)
	return `"role assignment list"*"--assignee-object-id agent --all"*) echo '[` +
		assignment("push-patched", "patched", acrPush.ID, mine) + "," +
		assignment("push-old", "Old", acrPush.ID, mine) + "," +
		assignment("pull-apps", "apps", "7f951dda-4ed3-4680-a7ca-43fe172d538d", mine) + "," +
		assignment("push-mine", "mine", acrPush.ID, "mine") + `]' ;;`
}

func TestPlanGuardAKSRemovesThePushOnEveryRegistryButTheGuardRegistry(t *testing.T) {
	input, ran := guardAz(t, guardPushes())
	grant, removal := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{Push: "patched.azurecr.io/team",
		Images: []string{"apps.azurecr.io", "docker.io", "gone.azurecr.io", "patched.azurecr.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	want := []string{`Assign "AcrPull" to zoorik-agent-shop on apps.azurecr.io`,
		`Assign "AcrPush" to zoorik-agent-shop on patched.azurecr.io`}
	if titles := titlesOf(grant.Steps); len(titles) < len(want) || !reflect.DeepEqual(titles[len(titles)-len(want):],
		want) {
		t.Fatalf("steps = %v, want them to end with %v", titles, want)
	}
	pull, push := grant.Steps[len(grant.Steps)-2].Commands[0], grant.Steps[len(grant.Steps)-1].Commands[0]
	if !strings.Contains(pull, "--role "+acrPull.ID+" ") || !strings.Contains(push, "--role "+acrPush.ID+" ") {
		t.Fatalf("the printed commands name a role: %s / %s", pull, push)
	}
	if !strings.Contains(push, "--scope "+guardRegistries+"patched") ||
		!strings.Contains(push, "--description 'Zoorik Guard for "+guardCluster.ID()+"'") {
		t.Fatalf("push command = %s", push)
	}
	if notes := strings.Join(grant.Notes, " "); !strings.Contains(notes, "gone.azurecr.io") {
		t.Fatalf("notes = %v", grant.Notes)
	}
	if grant.Bind == nil {
		t.Fatal("no binding")
	}
	if titles := titlesOf(removal.Steps); !reflect.DeepEqual(titles,
		[]string{"Remove Guard's push access to old.azurecr.io"}) {
		t.Fatalf("removal = %v", titles)
	}
	if command := removal.Steps[0].Commands[0]; !strings.HasSuffix(command, "--ids push-old -o none") {
		t.Fatalf("removal command = %s", command)
	}
	if lists := strings.Count(ranCommands(t, ran), "--assignee-object-id agent --all"); lists != 1 {
		t.Fatalf("the agent's assignments were listed %d times", lists)
	}
	if done, err := removal.Steps[0].Check(context.Background()); done || err != nil {
		t.Fatalf("check before the removal: %v, %v", done, err)
	}
	if lists := strings.Count(ranCommands(t, ran), "--assignee-object-id agent --all"); lists != 1 {
		t.Fatalf("the check listed the assignments again")
	}
}

func TestPlanGuardAKSWithGuardOrItsFixingOffRemovesEveryGuardPush(t *testing.T) {
	want := []string{"Remove Guard's push access to patched.azurecr.io", "Remove Guard's push access to old.azurecr.io"}
	for name, registries := range map[string]Registries{
		"Guard's fixing off":                  {Images: []string{"apps.azurecr.io"}},
		"Guard's fixing off, nothing private": {},
	} {
		input, _ := guardAz(t, guardPushes())
		grant, removal := PlanGuardAKS(context.Background(), &Runner{}, input, registries)
		if len(grant.Blockers) != 0 || slices.ContainsFunc(grant.Steps, func(step Step) bool {
			return strings.Contains(step.Title, acrPush.Name)
		}) {
			t.Fatalf("%s: grant = %+v", name, grant.Plan)
		}
		if titles := titlesOf(removal.Steps); !reflect.DeepEqual(titles, want) {
			t.Fatalf("%s: removal = %v, want %v", name, titles, want)
		}
	}
	input, ran := guardAz(t, guardPushes())
	if titles := titlesOf(PlanGuardOffAKS(context.Background(), &Runner{}, input).Steps); !reflect.DeepEqual(titles,
		want) {
		t.Fatalf("Guard off: removal = %v, want %v", titles, want)
	}
	if commands := ranCommands(t, ran); strings.Contains(commands, " create ") || strings.Contains(commands,
		" delete ") {
		t.Fatalf("Guard off: planning changed something:\n%s", commands)
	}
}

func TestStalePushNotCheckedInTheClustersSubscriptionSaysSo(t *testing.T) {
	input, _ := guardAz(t, `"role assignment list"*"--assignee-object-id agent --all"*) exit 1 ;;`)
	_, removal := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{})
	if len(removal.Steps) != 0 || len(removal.Notes) != 1 || !strings.Contains(removal.Notes[0],
		"Guard's push access in subscription "+guardSubscription+" could not be read, so connect leaves it as "+
			"it is") {
		t.Fatalf("removal = %+v", removal)
	}
}

func TestStalePushRemovalLeavesWhatAzureRefusesAndCarriesOn(t *testing.T) {
	for name, test := range map[string]struct {
		stderr, kept string
		lock         string
	}{
		"a lock": {"ERROR: (ScopeLocked) following scope(s) are locked: '/subscriptions/s/resourcegroups/team-rg'.",
			"resource group team-rg has a delete lock", "resource group team-rg"},
		"no right": {"ERROR: (AuthorizationFailed) no access", "your sign-in may not delete it", ""},
		"anything": {"ERROR: (Conflict) busy", "Azure did not delete it", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fakeAz(t, test.stderr, 1)
			step := stalePushStep(&Runner{}, "s", guardRegistries+"old", []string{"push-old"})
			if err := step.Apply(context.Background(), func(string) {}); err != nil {
				t.Fatalf("a refused removal stopped the connect: %v", err)
			}
			left := step.Leftover()
			if left == nil || left.Lock != test.lock || left.Command != step.Commands[0] ||
				!strings.Contains(left.Command, "az role assignment delete --subscription s --ids push-old") {
				t.Fatalf("leftover = %+v", left)
			}
			if kept := step.Kept(); !strings.Contains(kept, test.kept) {
				t.Fatalf("kept = %q", kept)
			}
		})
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
"role assignment list"*"--assignee-object-id agent --all"*) echo '[{"id":"push-old","scope":"`+registry+`old",
"roleDefinitionId":"`+definitionID(acrPush.ID)+`","description":"`+guardDescription(cluster)+`"}]' ;;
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
	grant, removal := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{Push: "patched.azurecr.io",
		Images: []string{"apps.azurecr.io", "docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if len(grant.Steps)+len(removal.Steps) != 0 || grant.Module != "zoorik-agent-shop" {
		t.Fatalf("module %q, steps %v, removal %v", grant.Module, titlesOf(grant.Steps), titlesOf(removal.Steps))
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
		`"Action":["ecr:BatchGetImage"],"Resource":["arn:aws:ecr:eu-west-1:111122223333:repository/*"]},` +
		`{"Sid":"PushPatchedImages","Effect":"Allow","Action":["ecr:PutImage"],` +
		`"Resource":"arn:aws:ecr:eu-west-1:111122223333:repository/old/guard/*"}]}`
	input := eksAgentRole(t, createdByTerraform, before)
	var ran []string
	runner := &Runner{OnRun: func(command Command) { ran = append(ran, command.String()) }}
	grant, removal := PlanGuardEKS(context.Background(), runner, input, Registries{Push: apps + "/team",
		Images: []string{apps, other, "docker.io"}})
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if len(removal.Steps) > 0 {
		t.Fatalf("connect removes the module's push: %v", titlesOf(removal.Steps))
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

func TestCheckGuardRegistryAKSReadsTheServicePrincipalsObjectID(t *testing.T) {
	const servicePrincipal = `"aks show"*) echo '{"fqdn":"shop.example",
"servicePrincipalProfile":{"clientId":"sp-client"}}' ;;
`
	input, ran := guardAz(t, servicePrincipal+`"ad sp show --id sp-client --query id -o tsv") echo sp-object ;;
"role assignment list"*"--assignee-object-id sp-object "*"registries/patched "*) echo '[{"roleDefinitionId":"`+
		definitionID("7f951dda-4ed3-4680-a7ca-43fe172d538d")+`"}]' ;;`)
	checked := CheckGuardRegistryAKS(context.Background(), &Runner{}, input, "patched.azurecr.io", nil)
	if checked.CannotRun != nil || len(checked.Blockers) > 0 {
		t.Fatalf("refused %+v, blocked %+v\n%s", checked.CannotRun, checked.Blockers, ranCommands(t, ran))
	}
	if strings.Contains(ranCommands(t, ran), "--assignee sp-client") {
		t.Fatalf("the assignments were listed by client id:\n%s", ranCommands(t, ran))
	}

	input, _ = guardAz(t, servicePrincipal+`"ad sp show"*) echo 'ERROR: Insufficient privileges' >&2; exit 1 ;;`)
	checked = CheckGuardRegistryAKS(context.Background(), &Runner{}, input, "patched.azurecr.io", nil)
	if checked.CannotRun != nil || len(checked.Blockers) != 1 ||
		!strings.Contains(checked.Blockers[0].What, "service principal sp-client") ||
		!strings.Contains(checked.Blockers[0].Remedy, "Microsoft Entra ID") {
		t.Fatalf("refused %+v, blocked %+v", checked.CannotRun, checked.Blockers)
	}
}

const (
	guardECR = "111122223333.dkr.ecr.eu-west-1.amazonaws.com"

	guardRepositoryARN = "arn:aws:ecr:eu-west-1:111122223333:repository/"
)

// guardAws puts a fake aws alone on PATH, for the EKS cluster shop whose agent role zoorik-agent-shop holds the
// Guard policy given; every command is logged to the returned file.
func guardAws(t *testing.T, policy, cases string) (Input, string) {
	t.Helper()
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	script := `#!/bin/sh
echo "$*" >> ` + ran + `
case "$*" in
` + cases + `
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"` + testEKS.ARN() + `","endpoint":"https://shop.example",
"version":"1.31","identity":{"oidc":{"issuer":"https://oidc.example/id/shop"}}}}' ;;
"eks list-pod-identity-associations"*) echo '{"associations":[]}' ;;
"eks describe-addon"*) echo '{}' ;;
"iam get-role --role-name zoorik-agent-shop "*) echo '{"Role":{"Arn":"arn:aws:iam::111122223333:role/zoorik-agent-shop",
"Tags":[{"Key":"zoorik-cluster","Value":"` + testEKS.ARN() + `"}]}}' ;;
"iam get-role-policy"*) echo '{"PolicyDocument":` + policy + `}' ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, awsCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	resource, _ := kube.ParseClusterResource(testEKS.ARN())
	return Input{Resource: &resource, Target: &kube.Target{ServerURL: "https://shop.example",
		Clientset: fake.NewSimpleClientset()}}, ran
}

func TestPlanGuardEKSKeepsTheOldPushUntilTheAgentRunsWithoutIt(t *testing.T) {
	old, mine := guardRepositoryARN+"old/guard/*", guardRepositoryARN+"new/guard/*"
	for name, test := range map[string]struct {
		registries Registries
		grant      []string
	}{
		"a new Guard registry": {Registries{Push: guardECR + "/new", Images: []string{guardECR}}, []string{mine, old}},
		"Guard's fixing off":   {Registries{Images: []string{guardECR}}, []string{old}},
		"nothing to grant":     {Registries{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			input, ran := guardAws(t, guardRegistryPolicy(testEKS, []string{guardECR}, guardECR+"/old"), "")
			grant, removal := PlanGuardEKS(context.Background(), &Runner{}, input, test.registries)
			if len(grant.Blockers) > 0 {
				t.Fatalf("blocked: %+v\n%s", grant.Blockers, ranCommands(t, ran))
			}
			policy := ""
			for _, step := range grant.Steps {
				if strings.HasPrefix(step.Title, "Allow zoorik-agent-shop") {
					policy = step.Commands[0]
				}
			}
			for _, repositories := range test.grant {
				if !strings.Contains(policy, repositories) {
					t.Fatalf("the policy put before the install does not push to %s: %s", repositories, policy)
				}
			}
			if want := []string{"Remove Guard's push access to " + old}; !reflect.DeepEqual(titlesOf(removal.Steps),
				want) {
				t.Fatalf("removal = %v, want %v", titlesOf(removal.Steps), want)
			}
			if put := removal.Steps[0].Commands[0]; !strings.Contains(put, "iam put-role-policy") ||
				strings.Contains(put, old) || (test.registries.Push != "") != strings.Contains(put, mine) {
				t.Fatalf("removal command = %s", put)
			}
			if strings.Contains(ranCommands(t, ran), "put-role-policy") {
				t.Fatal("planning changed the policy")
			}
		})
	}

	input, _ := guardAws(t, guardRegistryPolicy(testEKS, []string{guardECR}, guardECR+"/new"), "")
	if _, removal := PlanGuardEKS(context.Background(), &Runner{}, input, Registries{Push: guardECR + "/new",
		Images: []string{guardECR}}); len(removal.Steps) > 0 {
		t.Fatalf("the same Guard registry plans a removal: %v", titlesOf(removal.Steps))
	}
}

func TestStalePushPolicyRefusedLeavesThePushAndCarriesOn(t *testing.T) {
	guardAws(t, guardRegistryPolicy(testEKS, nil, guardECR+"/old"),
		`"iam put-role-policy"*) echo 'AccessDenied' >&2; exit 1 ;;`)
	step := stalePushPolicyStep(&Runner{}, testEKS, "zoorik-agent-shop", guardPolicyOf(testEKS),
		guardRegistryPolicy(testEKS, nil, ""), []string{guardRepositoryARN + "old/guard/*"})
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatalf("a refused removal stopped the connect: %v", err)
	}
	if kept := step.Kept(); !strings.HasPrefix(kept, "left in place until the next connect: ") {
		t.Fatalf("kept = %q", kept)
	}
}

func TestStalePushPolicyRemovedStaysInPlaceThoughTheReadBackFails(t *testing.T) {
	put := filepath.Join(t.TempDir(), "put")
	policy := guardRegistryPolicy(testEKS, nil, guardECR+"/old")
	guardAws(t, policy, `"iam put-role-policy"*) : > `+put+` ;;
"iam get-role-policy"*) if [ -f `+put+` ]; then echo 'Throttling: Rate exceeded' >&2; exit 1; fi
echo '{"PolicyDocument":`+policy+`}' ;;`)
	step := stalePushPolicyStep(&Runner{}, testEKS, "zoorik-agent-shop", guardPolicyOf(testEKS),
		guardRegistryPolicy(testEKS, nil, ""), []string{guardRepositoryARN + "old/guard/*"})
	if err := step.Apply(context.Background(), func(string) {}); err != nil || step.Kept() != "" {
		t.Fatalf("apply: %v, kept %q", err, step.Kept())
	}
	if in, err := step.Check(context.Background()); !in || err != nil {
		t.Fatalf("a removal that was put reads back as %v, %v", in, err)
	}
}
