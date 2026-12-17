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

func TestPlanGuardWithNothingPrivateChangesNothing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	registries := Registries{Images: []string{"docker.io", "ghcr.io"}}
	grant, removal := PlanGuardAKS(context.Background(), &Runner{}, Input{}, registries)
	if len(grant.Steps)+len(grant.Blockers)+len(removal.Steps)+len(removal.Notes) != 0 || grant.Bind != nil {
		t.Fatalf("AKS plan = %+v, removal = %+v", grant.Plan, removal)
	}
	if grant, removal := PlanGuardEKS(context.Background(), &Runner{}, Input{}, registries); len(grant.Steps)+
		len(grant.Blockers)+len(removal.Steps) != 0 || grant.Bind != nil {
		t.Fatalf("EKS plan = %+v, removal = %+v", grant.Plan, removal)
	}
}

const guardSubscription = "00000000-0000-0000-0000-000000000000"

var (
	guardRegistries = "/subscriptions/" + guardSubscription + "/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/"

	guardCluster = AzureCluster{Subscription: guardSubscription, ResourceGroup: "rg", Name: "shop"}
)

func roleID(id string) string {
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
		"a direct AcrPull": kubeletOnPatched + `"--include-groups"*) echo '[{"roleDefinitionId":"` +
			roleID("7f951dda-4ed3-4680-a7ca-43fe172d538d") + `"}]' ;;`,
		"a role held through a group": kubeletOnPatched + `"--include-groups"*) echo '[{"principalId":"team",` +
			`"roleDefinitionId":"` + roleID("b93aa761-3e63-49ed-ac28-beffa264f7ac") + `"}]' ;;`,
		"a custom role that pulls": kubeletOnPatched + `) echo '[{"roleDefinitionId":"` + roleID("custom") + `"}]' ;;
"role definition list"*"--name custom "*) echo '[{"permissions":[{"actions":["Microsoft.ContainerRegistry/*/read"],
"notActions":[]}]}]' ;;`,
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
echo '[{"roleDefinitionId":"`+roleID("7f951dda-4ed3-4680-a7ca-43fe172d538d")+`"}]' ;;
"role assignment list"*"--assignee-object-id kubelet "*"registries/patched "*)
echo '[{"roleDefinitionId":"`+roleID("custom")+`"}]' ;;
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
		return `{"id":"` + id + `","scope":"` + guardRegistries + registry + `","roleDefinitionId":"` + roleID(role) +
			`","description":"` + description + `"}`
	}
	mine := guardDescription(guardCluster)
	return `"role assignment list"*"--assignee-object-id agent --all"*) echo '[` +
		assignment("push-patched", "patched", acrPushRoleID, mine) + "," +
		assignment("push-old", "Old", acrPushRoleID, mine) + "," +
		assignment("pull-apps", "apps", "7f951dda-4ed3-4680-a7ca-43fe172d538d", mine) + "," +
		assignment("push-mine", "mine", acrPushRoleID, "mine") + `]' ;;`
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
	push := grant.Steps[len(grant.Steps)-1].Commands[0]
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
		"Guard off":          {},
		"Guard's fixing off": {Images: []string{"apps.azurecr.io"}},
	} {
		input, _ := guardAz(t, guardPushes())
		grant, removal := PlanGuardAKS(context.Background(), &Runner{}, input, registries)
		if len(grant.Blockers) != 0 || slices.ContainsFunc(grant.Steps, func(step Step) bool {
			return strings.Contains(step.Title, acrPushRole)
		}) {
			t.Fatalf("%s: grant = %+v", name, grant.Plan)
		}
		if titles := titlesOf(removal.Steps); !reflect.DeepEqual(titles, want) {
			t.Fatalf("%s: removal = %v, want %v", name, titles, want)
		}
	}
}

func TestStalePushNotCheckedInTheClustersSubscriptionSaysSo(t *testing.T) {
	input, _ := guardAz(t, `"role assignment list"*"--assignee-object-id agent --all"*) exit 1 ;;`)
	_, removal := PlanGuardAKS(context.Background(), &Runner{}, input, Registries{})
	if len(removal.Steps) != 0 || len(removal.Notes) != 1 || !strings.Contains(removal.Notes[0],
		"Guard's push access to the registries of subscription "+guardSubscription+" was not checked") {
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

func TestCheckGuardRegistryAKSReadsTheServicePrincipalsObjectID(t *testing.T) {
	const servicePrincipal = `"aks show"*) echo '{"fqdn":"shop.example",
"servicePrincipalProfile":{"clientId":"sp-client"}}' ;;
`
	input, ran := guardAz(t, servicePrincipal+`"ad sp show --id sp-client --query id -o tsv") echo sp-object ;;
"role assignment list"*"--assignee-object-id sp-object "*"registries/patched "*) echo '[{"roleDefinitionId":"`+
		roleID("7f951dda-4ed3-4680-a7ca-43fe172d538d")+`"}]' ;;`)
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
			input, ran := guardAws(t, guardRegistryPolicy("aws", []string{guardECR}, guardECR+"/old"), "")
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

	input, _ := guardAws(t, guardRegistryPolicy("aws", []string{guardECR}, guardECR+"/new"), "")
	if _, removal := PlanGuardEKS(context.Background(), &Runner{}, input, Registries{Push: guardECR + "/new",
		Images: []string{guardECR}}); len(removal.Steps) > 0 {
		t.Fatalf("the same Guard registry plans a removal: %v", titlesOf(removal.Steps))
	}
}

func TestStalePushPolicyRefusedLeavesThePushAndCarriesOn(t *testing.T) {
	guardAws(t, guardRegistryPolicy("aws", nil, guardECR+"/old"),
		`"iam put-role-policy"*) echo 'AccessDenied' >&2; exit 1 ;;`)
	step := stalePushPolicyStep(&Runner{}, testEKS, "zoorik-agent-shop", guardPolicyOf(testEKS),
		guardRegistryPolicy("aws", nil, ""), []string{guardRepositoryARN + "old/guard/*"})
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatalf("a refused removal stopped the connect: %v", err)
	}
	if kept := step.Kept(); !strings.HasPrefix(kept, "left in place until the next connect: ") {
		t.Fatalf("kept = %q", kept)
	}
}

func TestStalePushPolicyRemovedStaysInPlaceThoughTheReadBackFails(t *testing.T) {
	put := filepath.Join(t.TempDir(), "put")
	policy := guardRegistryPolicy("aws", nil, guardECR+"/old")
	guardAws(t, policy, `"iam put-role-policy"*) : > `+put+` ;;
"iam get-role-policy"*) if [ -f `+put+` ]; then echo 'Throttling: Rate exceeded' >&2; exit 1; fi
echo '{"PolicyDocument":`+policy+`}' ;;`)
	step := stalePushPolicyStep(&Runner{}, testEKS, "zoorik-agent-shop", guardPolicyOf(testEKS),
		guardRegistryPolicy("aws", nil, ""), []string{guardRepositoryARN + "old/guard/*"})
	if err := step.Apply(context.Background(), func(string) {}); err != nil || step.Kept() != "" {
		t.Fatalf("apply: %v, kept %q", err, step.Kept())
	}
	if in, err := step.Check(context.Background()); !in || err != nil {
		t.Fatalf("a removal that was put reads back as %v, %v", in, err)
	}
}
