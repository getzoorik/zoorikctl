package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/ui"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestConnectGuardNeedsARegistry(t *testing.T) {
	options, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--guard",
		"--guard-registry= Apps.AzureCR.io/Team/ "}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if options.GuardRegistry != "apps.azurecr.io/team" {
		t.Fatalf("options = %+v", options)
	}
	for _, registry := range []string{"", "ghcr.io/getzoorik"} {
		if _, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--guard", "--guard-registry=" + registry},
			io.Discard, io.Discard); err == nil {
			t.Fatalf("--guard with --guard-registry=%q was accepted", registry)
		}
	}
}

func TestWithoutStepsDropsWhatTheMachinesGrantAlreadyHolds(t *testing.T) {
	steps := []cloud.Step{{Title: "Create the role zoorik-agent-shop"}, {Title: "Allow Guard"},
		{Title: "Give zoorik-agent/zoorik-agent the role zoorik-agent-shop"}}
	done := []cloud.Step{{Title: "Create the role zoorik-agent-shop"}, {Title: "Allow node removal"},
		{Title: "Give zoorik-agent/zoorik-agent the role zoorik-agent-shop"}}
	var titles []string
	for _, step := range withoutSteps(steps, done) {
		titles = append(titles, step.Title)
	}
	if want := []string{"Allow Guard"}; !reflect.DeepEqual(titles, want) {
		t.Fatalf("steps = %v, want %v", titles, want)
	}
}

func guardTarget() *kube.Target {
	return &kube.Target{ServerURL: "https://shop.example:443", Clientset: fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "apps.azurecr.io/web:1"}}}})}
}

func guardOptions() *connectOptions {
	return &connectOptions{ClusterResourceGiven: true, ClusterResourceID: "/subscriptions/00000000-0000-0000-0000-" +
		"000000000000/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop"}
}

func TestGuardOffAddsNoGuardStep(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var printed bytes.Buffer
	g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, false, false)
	if err != nil || g.unfinished || len(g.grant.Steps) > 0 {
		t.Fatalf("unfinished %v, %d step(s), %v", g.unfinished, len(g.grant.Steps), err)
	}
	line := "Guard is off, so Zoorik does not scan the images your pods run"
	if !strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line) {
		t.Fatalf("%q is not in\n%s", line, printed.String())
	}
}

func TestGuardOnMakesTheCloudChangesWithoutAsking(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(`#!/bin/sh
echo "$*" >> `+ran+`
case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
*" create "*) exit 1 ;;
"acr list"*) echo '[{"id":"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/`+
		`Microsoft.ContainerRegistry/registries/apps","loginServer":"apps.azurecr.io"}]' ;;
*) echo '[]' ;;
esac`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var printed bytes.Buffer
	_, _ = askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, true, false)
	commands, err := os.ReadFile(ran)
	if err != nil || !strings.Contains(string(commands), " create ") {
		t.Fatalf("no change was made with no terminal and no question:\n%s\n%s", commands, printed.String())
	}
}

func TestConnectNamesThreatsOnlyWhenTheSetupHoldsTheSensor(t *testing.T) {
	line := "Threats is on, so a sensor runs on each Linux machine, in namespace zoorik-threat-sensor"
	for name, test := range map[string]struct {
		docs  []setup.Document
		named bool
	}{
		"Guard alone": {guardSetup(), false},
		"Guard and Threats": {append(guardSetup(), setupDoc("apps/v1", "DaemonSet", kube.ThreatSensorNamespace,
			"zoorik-threat-sensor", kube.ThreatsGrant, nil)), true},
	} {
		var printed bytes.Buffer
		if _, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
			kube.Identity{Cloud: kube.CloudLocal}, kube.Occupant{}, guardOptions(), &nodeManager{}, true,
			kube.SetupHasThreats(test.docs)); err != nil {
			t.Fatal(err)
		}
		if named := strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line); named != test.named {
			t.Errorf("%s: Threats named %v, want %v\n%s", name, named, test.named, printed.String())
		}
	}
}

func TestConnectWithThreatsOffRemovesTheSensorsNamespace(t *testing.T) {
	ctx := context.Background()
	for name, test := range map[string]struct {
		annotations map[string]string
		gone        bool
		printed     string
	}{
		"an earlier connect's": {nil, true, "Removed Threats from an earlier install (namespace zoorik-threat-sensor " +
			"deleted), as this connect does not turn it on"},
		"the chart's": {chartOwned, false, ""},
	} {
		target := &kube.Target{Clientset: fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: kube.ThreatSensorNamespace, Annotations: test.annotations,
			Labels: map[string]string{kube.PartOfLabelKey: kube.PartOfLabelValue}}})}
		var printed bytes.Buffer
		removeLeftBehind(ctx, ui.New(&printed), target, false, "Threats", kube.ThreatSensorNamespace, "")
		_, err := target.Clientset.CoreV1().Namespaces().Get(ctx, kube.ThreatSensorNamespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) != test.gone {
			t.Errorf("%s: namespace gone %v, want %v", name, apierrors.IsNotFound(err), test.gone)
		}
		if got := strings.Join(strings.Fields(printed.String()), " "); !strings.Contains(got, test.printed) ||
			(test.printed == "" && got != "") {
			t.Errorf("%s: printed %q", name, got)
		}
	}
}

func TestConnectRemovesTheSensorBeforeItInstallsASetupWithoutOne(t *testing.T) {
	ctx := context.Background()
	docs := []setup.Document{setupDoc("v1", "ConfigMap", kube.AgentNamespace, kube.AgentConfigMap, "", nil)}
	for _, threatsOn := range []bool{false, true} {
		target := chartTarget()
		target.Clientset = fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: kube.ThreatSensorNamespace, Labels: map[string]string{kube.PartOfLabelKey: kube.PartOfLabelValue}}})
		var here []bool
		target.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("patch", "*",
			func(k8stesting.Action) (bool, runtime.Object, error) {
				_, err := target.Clientset.CoreV1().Namespaces().Get(ctx, kube.ThreatSensorNamespace, metav1.GetOptions{})
				here = append(here, err == nil)
				return true, &unstructured.Unstructured{Object: map[string]any{}}, nil
			})
		if err := installSetup(ctx, ui.New(io.Discard), target, docs, false, threatsOn, ""); err != nil {
			t.Fatal(err)
		}
		if len(here) == 0 || here[0] != threatsOn {
			t.Errorf("Threats on %v: the sensor's namespace at the first apply: %v", threatsOn, here)
		}
	}
}

func TestGuardFlagFollowsTheTokenOrTheChart(t *testing.T) {
	for name, test := range map[string]struct {
		route   string
		guard   bool
		refused bool
		kept    bool
		printed string
	}{
		"zoorikctl's install, the token's Guard off": {"", false, true, true, ""},
		"zoorikctl's install, the token's Guard on":  {"", true, false, true, ""},
		"the chart's Guard off": {"helm", false, false, false,
			"--guard is set aside: the agent's chart has Guard off, so Guard gets no push access"},
		"the chart's Guard on": {"eks-addon", true, false, true, ""},
	} {
		options := &connectOptions{Guard: true, GuardRegistry: "apps.azurecr.io"}
		var printed bytes.Buffer
		err := guardFlag(ui.New(&printed), options, kube.Occupant{Present: true, Route: test.route}, test.guard)
		if refused := refusal.ExitCode(err) == int(refusal.CodeUsage) && strings.Contains(err.Error(),
			"Guard off"); refused != test.refused || options.Guard != test.kept {
			t.Errorf("%s: err %v, --guard kept %v", name, err, options.Guard)
		}
		if got := strings.Join(strings.Fields(printed.String()), " "); !strings.Contains(got, test.printed) ||
			(test.printed == "" && got != "") {
			t.Errorf("%s: printed %q", name, got)
		}
	}
}

func TestConnectRefusesAnAgentConfigurationItCannotRead(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	clientset.PrependReactor("get", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, kube.AgentConfigMap,
			errors.New("no access"))
	})
	_, err := readOccupant(context.Background(), &kube.Target{Clientset: clientset})
	if refusal.ExitCode(err) != int(refusal.CodePermission) {
		t.Fatalf("err = %v", err)
	}
	var refused *refusal.Refusal
	if !errors.As(err, &refused) || !strings.Contains(refused.Next, "Nothing has been applied") {
		t.Fatalf("refusal = %+v", refused)
	}
}

const (
	shopSubscription = "00000000-0000-0000-0000-000000000000"

	shopRegistries = "/subscriptions/" + shopSubscription + "/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/"

	shopCluster = "/subscriptions/" + shopSubscription + "/resourceGroups/rg/providers/" +
		"Microsoft.ContainerService/managedClusters/shop"

	shopGuard = "Zoorik Guard for " + shopCluster

	acrPull = "/subscriptions/" + shopSubscription + "/providers/Microsoft.Authorization/roleDefinitions/" +
		"7f951dda-4ed3-4680-a7ca-43fe172d538d"

	acrPush = "/subscriptions/" + shopSubscription + "/providers/Microsoft.Authorization/roleDefinitions/" +
		"8311e382-0749-4cb8-b61a-304f252e45ec"

	// kubeletPulls answers that the kubelet identity holds AcrPull on the registry patched.
	kubeletPulls = `"role assignment list"*"--assignee-object-id kubelet "*"registries/patched "*) ` +
		`echo '[{"roleDefinitionId":"` + acrPull + `"}]' ;;`

	// guardGrantHeld answers that Guard's grant is in place but for its push: the federated credential, the
	// cluster reader role and its assignment, and AcrPull on apps.
	guardGrantHeld = `"identity federated-credential list"*) echo '[{"name":"zoorik-agent","issuer":"https://issuer/",
"subject":"system:serviceaccount:zoorik-agent:zoorik-agent","audiences":["api://AzureADTokenExchange"]}]' ;;
"role definition list"*"--name Zoorik Cluster Reader v1 "*) echo '[{"id":"/subscriptions/` + shopSubscription +
		`/providers/Microsoft.Authorization/roleDefinitions/def-reader","assignableScopes":["/subscriptions/` +
		shopSubscription + `"],"permissions":[{"actions":["Microsoft.ContainerService/managedClusters/read"]}]}]' ;;
"role assignment list"*"--role /subscriptions/` + shopSubscription +
		`/providers/Microsoft.Authorization/roleDefinitions/def-reader "*) echo '[{"scope":"` + shopCluster +
		`","principalId":"agent"}]' ;;
"role assignment list"*"--role 7f951dda-4ed3-4680-a7ca-43fe172d538d "*) echo '[{"scope":"` + shopRegistries +
		`apps","principalId":"agent"}]' ;;
`

	// pushHeld answers that the agent's identity holds AcrPush on patched.
	pushHeld = `"role assignment list"*"--role 8311e382-0749-4cb8-b61a-304f252e45ec "*) echo '[{"scope":"` +
		shopRegistries + `patched","principalId":"agent"}]' ;;
`

	// agentPushes answers that the agent's identity holds Guard's AcrPush on patched and old.
	agentPushes = `"role assignment list"*"--assignee-object-id agent --all"*) echo '[
{"id":"push-patched","scope":"` + shopRegistries + `patched","roleDefinitionId":"` + acrPush + `","description":"` +
		shopGuard + `"},
{"id":"push-old","scope":"` + shopRegistries + `old","roleDefinitionId":"` + acrPush + `","description":"` +
		shopGuard + `"}]' ;;`
)

// fakeAzure puts a fake az alone on PATH, for the AKS cluster shop at fqdn: its kubelet identity is kubelet, the
// agent's identity zoorik-agent-shop is agent, and its tenant holds the registries apps, patched and old. cases
// answer before the defaults; every command is logged to the returned file.
func fakeAzure(t *testing.T, fqdn, cases string) string {
	t.Helper()
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	script := `#!/bin/sh
echo "$*" >> ` + ran + `
case "$*" in
` + cases + `
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"` + fqdn + `","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}},
"identityProfile":{"kubeletidentity":{"objectId":"kubelet"}}}' ;;
"identity list"*) echo '[{"name":"zoorik-agent-shop","resourceGroup":"rg","principalId":"agent",
"tags":{"zoorik-cluster":"` + shopCluster + `"}}]' ;;
"identity show"*) echo '{"principalId":"agent","clientId":"11111111-1111-1111-1111-111111111111"}' ;;
"acr list"*) echo '[{"id":"` + shopRegistries + `apps","loginServer":"apps.azurecr.io"},
{"id":"` + shopRegistries + `patched","loginServer":"patched.azurecr.io"},
{"id":"` + shopRegistries + `old","loginServer":"old.azurecr.io"}]' ;;
*) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return ran
}

func ranCommands(t *testing.T, ran string) []string {
	t.Helper()
	commands, err := os.ReadFile(ran)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var lines []string
	for _, command := range strings.Split(string(commands), "\n") {
		if command != "" {
			lines = append(lines, command)
		}
	}
	return lines
}

// changes keeps the az commands that create, delete or update something.
func changes(commands []string) []string {
	var changed []string
	for _, command := range commands {
		words := strings.Fields(command)
		if len(words) > 2 && (words[1] == "update" || words[2] == "create" || words[2] == "delete") {
			changed = append(changed, command)
		}
	}
	return changed
}

func TestGuardRegistryOfAnotherCloudIsRefused(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, test := range []struct {
		cloud, registry, identity, want string
	}{
		{kube.CloudAzure, "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "", "is not an Azure container registry"},
		{kube.CloudAzure, "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "11111111-1111-1111-1111-111111111111",
			"is not an Azure container registry"},
		{kube.CloudAWS, "apps.azurecr.io", "", "is not an ECR registry"},
		{kube.CloudAWS, "apps.azurecr.io", "arn:aws:iam::111122223333:role/agent", "is not an ECR registry"},
	} {
		var printed bytes.Buffer
		options := &connectOptions{Guard: true, GuardRegistry: test.registry, CloudIdentity: test.identity}
		err := checkGuardRegistry(context.Background(), ui.New(&printed), guardTarget(),
			kube.Identity{Cloud: test.cloud}, options)
		var refused *refusal.Refusal
		if !errors.As(err, &refused) || refused.Code != refusal.CodeUsage || !strings.Contains(refused.What, test.want) ||
			!strings.HasSuffix(refused.Next, "Nothing has been applied.") {
			t.Errorf("%s, %s, %q: %v", test.cloud, test.registry, test.identity, err)
		}
	}
}

func TestGuardPatchingStaysOffWhenTheRegistryCannotBeChecked(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, test := range []struct {
		cloud, registry, identity, want string
	}{
		{kube.CloudAzure, "patched.azurecr.io", "", "Guard does not patch images this run: The Azure CLI (az) is " +
			"not installed on this machine, so Guard's registry cannot be checked from here. Install it " +
			"(https://aka.ms/installazurecli), sign in with `az login` as someone allowed to read the cluster, its " +
			"container registries and their role assignments, and run this again with --guard --guard-registry " +
			"patched.azurecr.io"},
		{kube.CloudAzure, "patched.azurecr.io", "11111111-1111-1111-1111-111111111111", "Guard does not patch " +
			"images this run: The Azure CLI (az) is not installed"},
		{kube.CloudAWS, "111122223333.dkr.ecr.eu-west-1.amazonaws.com", "", "Guard does not patch images this " +
			"run: `aws` is not installed on this machine, so Guard's registry cannot be checked from here. Install " +
			"the AWS CLI v2, sign in as someone allowed to describe the cluster, and run this again with --guard " +
			"--guard-registry 111122223333.dkr.ecr.eu-west-1.amazonaws.com"},
	} {
		var printed bytes.Buffer
		options := guardOptions()
		options.Guard, options.GuardRegistry, options.CloudIdentity = true, test.registry, test.identity
		if test.cloud == kube.CloudAWS {
			options.ClusterResourceID = "arn:aws:eks:eu-west-1:111122223333:cluster/shop"
		}
		err := checkGuardRegistry(context.Background(), ui.New(&printed), guardTarget(),
			kube.Identity{Cloud: test.cloud}, options)
		if err != nil || options.Guard || options.GuardRegistry != "" {
			t.Errorf("%s: %v, guard %v, registry %q", test.cloud, err, options.Guard, options.GuardRegistry)
		}
		if !strings.Contains(oneLine(printed.String()), test.want) {
			t.Errorf("%q is not in\n%s", test.want, printed.String())
		}
	}
}

func TestGuardPatchingOffSaysTheBlockersOwnRemedy(t *testing.T) {
	const again = "run this again with --guard --guard-registry patched.azurecr.io"
	for _, test := range []struct {
		cloud  string
		remedy string
		want   string
	}{
		{kube.CloudAzure, "Sign in with az as someone who may read that service principal in Microsoft Entra ID, " +
			"and run this again.", "Sign in with az as someone who may read that service principal in Microsoft " +
			"Entra ID, and " + again},
		{kube.CloudAzure, "Pass --cluster-resource-id with the cluster's ARM id (/subscriptions/<id>). Nothing " +
			"has been changed.", "Pass --cluster-resource-id with the cluster's ARM id (/subscriptions/<id>). Then " +
			again},
		{kube.CloudAzure, "", "To turn patching on, sign in with az as someone who may read the cluster, its " +
			"container registries and their role assignments, and " + again},
		{kube.CloudAWS, "", "To turn patching on, sign in with aws as someone who may describe the cluster, and " +
			again},
	} {
		if got := patchingRemedy(test.cloud, cloud.Blocker{What: "x", Remedy: test.remedy},
			"patched.azurecr.io"); got != test.want {
			t.Errorf("%s, %q: got %q, want %q", test.cloud, test.remedy, got, test.want)
		}
	}
}

func TestGuardPatchingIsOffOnAClusterNotOnAKSOrEKS(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var printed bytes.Buffer
	options := &connectOptions{Guard: true, GuardRegistry: "apps.azurecr.io"}
	if err := checkGuardRegistry(context.Background(), ui.New(&printed), guardTarget(),
		kube.Identity{Cloud: kube.CloudLocal}, options); err != nil || options.Guard || options.GuardRegistry != "" {
		t.Fatalf("%v, guard %v, registry %q", err, options.Guard, options.GuardRegistry)
	}
	want := "Guard does not patch images this run: zoorikctl checks the Guard registry only on AKS and EKS"
	if !strings.Contains(oneLine(printed.String()), want) {
		t.Fatalf("%q is not in\n%s", want, printed.String())
	}
}

func TestGuardRegistryTheNodesDoNotPullFromIsRefused(t *testing.T) {
	for _, identity := range []string{"", "11111111-1111-1111-1111-111111111111"} {
		ran := fakeAzure(t, "shop.example", "")
		var printed bytes.Buffer
		options := guardOptions()
		options.Guard, options.GuardRegistry, options.CloudIdentity = true, "patched.azurecr.io", identity
		err := checkGuardRegistry(context.Background(), ui.New(&printed), guardTarget(),
			kube.Identity{Cloud: kube.CloudAzure}, options)
		var refused *refusal.Refusal
		if !errors.As(err, &refused) || refused.What != "The nodes of shop cannot pull Guard's patched images from "+
			"patched.azurecr.io." || !strings.Contains(refused.Next, "--attach-acr "+shopRegistries+"patched") {
			t.Fatalf("identity %q: %v\n%s", identity, err, printed.String())
		}
		if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
			t.Fatalf("the check changed something: %v", changed)
		}
	}
	fakeAzure(t, "shop.example", kubeletPulls)
	var printed bytes.Buffer
	options := guardOptions()
	options.Guard, options.GuardRegistry = true, "patched.azurecr.io"
	if err := checkGuardRegistry(context.Background(), ui.New(&printed), guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, options); err != nil || !options.Guard {
		t.Fatalf("%v, guard %v\n%s", err, options.Guard, printed.String())
	}
	if want := "The nodes pull from patched.azurecr.io, so Guard can patch into it"; !strings.Contains(oneLine(printed.String()),
		want) {
		t.Fatalf("%q is not in\n%s", want, printed.String())
	}
}

func TestGuardOffOnAKSPlansTheRemovalOfEveryGuardPush(t *testing.T) {
	ran := fakeAzure(t, "shop.example", agentPushes)
	var printed bytes.Buffer
	g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, false, false)
	if err != nil || len(g.removal.Steps) != 2 {
		t.Fatalf("%v, removal %+v\n%s", err, g.removal, printed.String())
	}
	if want := "2 change(s) to make once the agent runs"; !strings.Contains(oneLine(printed.String()), want) {
		t.Fatalf("%q is not in\n%s", want, printed.String())
	}
	if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
		t.Fatalf("planning changed something: %v", changed)
	}

	ran = fakeAzure(t, "shop.example", agentPushes)
	options := guardOptions()
	options.CloudIdentity = "11111111-1111-1111-1111-111111111111"
	if g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, options, &nodeManager{}, false, false); err != nil ||
		len(g.removal.Steps) != 0 {
		t.Fatalf("with --cloud-identity-client-id: %v, removal %+v", err, g.removal)
	}
	if commands := ranCommands(t, ran); len(commands) > 0 {
		t.Fatalf("with --cloud-identity-client-id az ran: %v", commands)
	}
}

func TestGuardOnAChartInstallPlansNoRemoval(t *testing.T) {
	chart := kube.Occupant{Present: true, Route: "helm"}
	for _, guard := range []bool{true, false} {
		fakeAzure(t, "shop.example", agentPushes)
		var printed bytes.Buffer
		options := guardOptions()
		options.Guard, options.GuardRegistry, options.DryRun = guard, "patched.azurecr.io", true
		g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
			kube.Identity{Cloud: kube.CloudAzure}, chart, options, &nodeManager{}, guard, false)
		if err != nil || len(g.removal.Steps) > 0 || strings.Contains(oneLine(printed.String()), "once the agent runs") {
			t.Fatalf("Guard %v: %v, removal %v\n%s", guard, err, g.removal.Steps, printed.String())
		}
	}
}

func TestGuardGivingUpPlansNoRemoval(t *testing.T) {
	ran := fakeAzure(t, "shop.example", `"role assignment list"*"--role 7f951dda-4ed3-4680-a7ca-43fe172d538d "*) exit 1 ;;
`+agentPushes)
	var printed bytes.Buffer
	out := ui.New(&printed)
	options := guardOptions()
	options.Guard, options.GuardRegistry = true, "patched.azurecr.io"
	g, err := askGuard(context.Background(), &session{out: out}, guardTarget(), kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{}, options, &nodeManager{}, true, false)
	if err != nil || !g.unfinished || len(g.removal.Steps) > 0 {
		t.Fatalf("%v, unfinished %v, removal %+v\n%s", err, g.unfinished, g.removal, printed.String())
	}
	if err := g.removeStalePush(context.Background(), out, guardTarget(), ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(oneLine(printed.String()), "once the agent runs") {
		t.Fatalf("a removal was printed:\n%s", printed.String())
	}
	if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
		t.Fatalf("the cloud changed: %v", changed)
	}
}

// fakeCluster serves the Kubernetes API of the AKS cluster shop: one amd64 node of its subscription, the app pod web
// on apps.azurecr.io, and a Ready agent pod, which a restart of the agent replaces with one that carries the client
// ID of zoorik-agent-shop. It keeps what connect applies,
// refuses it when refuseApply is set, and takes the config maps connect writes. refuseRestart refuses the restart,
// and hidePods the agent's pods. restarts counts the agent's restarts.
type fakeCluster struct {
	refuseApply   bool
	refuseRestart bool
	hidePods      bool
	mu            sync.Mutex
	applied       []string
	restartedAt   string
	restarts      int
}

func (c *fakeCluster) kubeconfig(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(server.Close)
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`{"apiVersion":"v1","kind":"Config","current-context":"shop",`+
		`"contexts":[{"name":"shop","context":{"cluster":"shop","user":"me"}}],"users":[{"name":"me","user":{}}],`+
		`"clusters":[{"name":"shop","cluster":{"server":"`+server.URL+`"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return kubeconfig
}

func (c *fakeCluster) serve(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	metadata := strings.Contains(request.Header.Get("Accept"), "as=PartialObjectMetadataList")
	list := func(kind, items string) string {
		if metadata {
			return `{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1","metadata":{},"items":[` +
				strings.ReplaceAll(items, `"metadata":`, `"kind":"PartialObjectMetadata","apiVersion":"meta.k8s.io/v1",`+
					`"metadata":`) + `]}`
		}
		return `{"kind":"` + kind + `","apiVersion":"v1","metadata":{},"items":[` + items + `]}`
	}
	body, _ := io.ReadAll(request.Body)
	forbidden := func() {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)
	}
	restart := request.Method == http.MethodPatch && strings.HasSuffix(request.URL.Path, "/deployments/zoorik-agent")
	switch path := request.URL.Path; {
	case request.Method == http.MethodPatch && c.refuseApply:
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"refused","code":500}`)
	case restart && c.refuseRestart:
		forbidden()
	case restart:
		var patch struct {
			Spec struct {
				Template struct {
					Metadata metav1.ObjectMeta `json:"metadata"`
				} `json:"template"`
			} `json:"spec"`
		}
		_ = json.Unmarshal(body, &patch)
		c.mu.Lock()
		c.restartedAt = patch.Spec.Template.Metadata.Annotations[kube.RestartedAtAnnotation]
		c.restarts++
		c.mu.Unlock()
		_, _ = w.Write(body)
	case request.Method == http.MethodPatch:
		c.mu.Lock()
		c.applied = append(c.applied, string(body))
		c.mu.Unlock()
		_, _ = w.Write(body)
	case request.Method == http.MethodPost || request.Method == http.MethodPut:
		fmt.Fprint(w, `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"written"}}`)
	case path == "/version":
		fmt.Fprint(w, `{"major":"1","minor":"31","gitVersion":"v1.31.0"}`)
	case path == "/api":
		fmt.Fprint(w, `{"kind":"APIVersions","versions":["v1"]}`)
	case path == "/apis":
		fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`)
	case path == "/api/v1":
		fmt.Fprint(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[`+
			`{"name":"namespaces","namespaced":false,"kind":"Namespace","verbs":["get","list","patch"]},`+
			`{"name":"nodes","namespaced":false,"kind":"Node","verbs":["get","list"]},`+
			`{"name":"pods","namespaced":true,"kind":"Pod","verbs":["get","list"]},`+
			`{"name":"configmaps","namespaced":true,"kind":"ConfigMap","verbs":["get","list","patch","create"]}]}`)
	case path == "/api/v1/nodes":
		fmt.Fprint(w, list("NodeList", `{"metadata":{"name":"aks-nodes-1","labels":{"kubernetes.io/arch":"amd64",`+
			`"topology.kubernetes.io/region":"westeurope"}},"spec":{"providerID":"azure:///subscriptions/`+
			shopSubscription+`/resourceGroups/mc_rg_shop_westeurope/providers/Microsoft.Compute/`+
			`virtualMachineScaleSets/aks-nodes-1/virtualMachines/0"}}`))
	case path == "/api/v1/pods":
		fmt.Fprint(w, list("PodList", `{"metadata":{"name":"web","namespace":"shop"},"spec":{"containers":[`+
			`{"name":"web","image":"apps.azurecr.io/web:1"}]}}`))
	case path == "/api/v1/namespaces/zoorik-agent/pods" && c.hidePods:
		forbidden()
	case path == "/api/v1/namespaces/zoorik-agent/pods":
		c.mu.Lock()
		restartedAt := c.restartedAt
		c.mu.Unlock()
		env := ""
		if restartedAt != "" {
			env = `,"env":[{"name":"AZURE_CLIENT_ID","value":"11111111-1111-1111-1111-111111111111"}]`
		}
		fmt.Fprint(w, list("PodList", `{"metadata":{"name":"zoorik-agent-1","namespace":"zoorik-agent","labels":`+
			`{"app.kubernetes.io/name":"zoorik-agent"},"annotations":{"`+kube.RestartedAtAnnotation+`":"`+
			restartedAt+`"}},"spec":{"containers":[{"name":"agent","image":"agent"`+env+`}]},`+
			`"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}`))
	default:
		http.NotFound(w, request)
	}
}

// connectShop runs connect against the fake cluster, with a control plane whose token carries the given Guard and
// Node optimization switches and whose connect token has expired by the time the agent should register.
func connectShop(t *testing.T, cluster *fakeCluster, guard bool, args ...string) (string, error) {
	t.Helper()
	agentSetup, _ := json.Marshal(map[string]any{"guard": guard, "setup": "apiVersion: v1\nkind: Namespace\n" +
		"metadata:\n  name: zoorik-agent\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " +
		"zoorik-agent-config\n  namespace: zoorik-agent\ndata:\n  clusterName: shop\n"})
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/install/v1/connect-token" {
			_, _ = w.Write([]byte(`{"phase":"EXPIRED"}`))
			return
		}
		_, _ = w.Write(agentSetup)
	}))
	t.Cleanup(control.Close)
	kubeconfig := cluster.kubeconfig(t)
	var printed bytes.Buffer
	err := runConnect(context.Background(), append([]string{"--connect-token=zoorik_v1_x", "--api-url=" + control.URL,
		"--kubeconfig=" + kubeconfig, "--cluster-resource-id=" + shopCluster}, args...),
		&session{out: ui.New(&printed), errs: ui.New(&printed)})
	return oneLine(printed.String()), err
}

func TestConnectRefusesAGuardRegistryBeforeTheMachinesChangeAnything(t *testing.T) {
	ran := fakeAzure(t, "127.0.0.1", "")
	printed, err := connectShop(t, &fakeCluster{}, true, "--guard", "--guard-registry=patched.azurecr.io")
	var refused *refusal.Refusal
	if !errors.As(err, &refused) || !strings.Contains(refused.What, "cannot pull Guard's patched images") {
		t.Fatalf("err = %v\n%s", err, printed)
	}
	if strings.Contains(printed, "Machines") || strings.Contains(printed, "Install Zoorik Agent") {
		t.Fatalf("the connect went on past the refusal:\n%s", printed)
	}
	if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
		t.Fatalf("the cloud changed before the refusal: %v", changed)
	}
}

// connect judges --guard by the token or the chart before its registry, so a chart with Guard off sets --guard aside
// whatever the registry.
func TestConnectJudgesGuardBeforeItsRegistry(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := connectShop(t, &fakeCluster{}, false, "--guard",
		"--guard-registry=111122223333.dkr.ecr.eu-west-1.amazonaws.com")
	if err == nil || !strings.Contains(err.Error(), "--guard needs Guard on") {
		t.Fatalf("err = %v", err)
	}
}

// Without a checked --guard-registry connect does not know the registry the console names, so it gives Guard no push
// access and removes none.
func TestConnectChangesNoGuardPushWithoutACheckedRegistry(t *testing.T) {
	const unread = `"role assignment list"*"--assignee-object-id kubelet "*) echo 'ERROR: (AuthorizationFailed) no' >&2
exit 1 ;;`
	for name, test := range map[string]struct {
		kubelet string
		args    []string
		printed string
	}{
		"the check cannot be read": {unread, []string{"--guard", "--guard-registry=patched.azurecr.io"},
			"Guard does not patch images this run: Azure would not list the role assignments on patched.azurecr.io"},
		"no --guard": {kubeletPulls, nil, "Guard is on"},
	} {
		ran := fakeAzure(t, "127.0.0.1", test.kubelet+"\n"+guardGrantHeld+agentPushes)
		printed, _ := connectShop(t, &fakeCluster{}, true, test.args...)
		if !strings.Contains(printed, test.printed) || !strings.Contains(printed, "Agent is running") {
			t.Fatalf("%s:\n%s", name, printed)
		}
		for _, command := range changes(ranCommands(t, ran)) {
			if strings.HasPrefix(command, "role assignment delete") || (strings.HasPrefix(command,
				"role assignment create") && strings.Contains(command, "8311e382-0749-4cb8-b61a-304f252e45ec")) {
				t.Fatalf("%s: %s ran", name, command)
			}
		}
	}
}

func TestConnectRemovesGuardsOldPushOnlyOnceTheRestartedAgentRuns(t *testing.T) {
	deletes := func(commands []string) int {
		count := 0
		for _, command := range changes(commands) {
			if strings.HasPrefix(command, "role assignment delete") {
				count++
			}
		}
		return count
	}
	ran := fakeAzure(t, "127.0.0.1", agentPushes)
	printed, err := connectShop(t, &fakeCluster{refuseApply: true}, false)
	if err == nil || !strings.Contains(printed, "2 change(s) to make once the agent runs") {
		t.Fatalf("err = %v\n%s", err, printed)
	}
	if removed := deletes(ranCommands(t, ran)); removed != 0 {
		t.Fatalf("%d removal(s) ran though the install stopped", removed)
	}

	for name, cluster := range map[string]*fakeCluster{
		"the restart is refused":          {refuseRestart: true},
		"the agent's pods cannot be read": {hidePods: true}} {
		ran = fakeAzure(t, "127.0.0.1", agentPushes)
		printed, _ = connectShop(t, cluster, false)
		if removed := deletes(ranCommands(t, ran)); removed != 0 ||
			!strings.Contains(printed, "Guard's old push access stays until the next connect") {
			t.Fatalf("%s: %d removal(s) ran\n%s", name, removed, printed)
		}
	}

	ran = fakeAzure(t, "127.0.0.1", `"role assignment delete"*"--ids push-old "*)
echo 'ERROR: (AuthorizationFailed) no' >&2; exit 1 ;;
`+agentPushes)
	cluster := &fakeCluster{}
	printed, err = connectShop(t, cluster, false)
	var refused *refusal.Refusal
	if !errors.As(err, &refused) || refused.Code != refusal.CodeCredential {
		t.Fatalf("err = %v\n%s", err, printed)
	}
	if removed := deletes(ranCommands(t, ran)); removed != 2 {
		t.Fatalf("%d removal(s) ran, want 2:\n%s", removed, printed)
	}
	for _, want := range []string{"Agent is running", "For your cloud admin",
		"Guard's push access to old.azurecr.io: your sign-in may not delete it",
		"az role assignment delete --subscription", "--ids push-old -o none"} {
		if !strings.Contains(printed, want) {
			t.Fatalf("%q is not in\n%s", want, printed)
		}
	}
	running, restarted := strings.Index(printed, "Agent is running"), strings.Index(printed,
		"The agent runs without Guard's old registry")
	if cluster.restartedAt == "" || running > restarted || restarted > strings.Index(printed,
		"] Remove Guard's push access to old") {
		t.Fatalf("a removal ran before the restarted agent was running (restart %q):\n%s", cluster.restartedAt,
			printed)
	}
}

func TestConnectRestartsTheAgentOnceBeforeItRemovesGuardsOldPush(t *testing.T) {
	for name, test := range map[string]struct {
		guard   bool
		cases   string
		args    []string
		removed []string
	}{
		"Guard off": {false, agentPushes, nil, []string{"push-patched", "push-old"}},
		"Guard on, its credentials injected by the restart": {true, kubeletPulls + "\n" + guardGrantHeld + pushHeld +
			agentPushes, []string{"--guard", "--guard-registry=patched.azurecr.io"}, []string{"push-old"}},
	} {
		ran := fakeAzure(t, "127.0.0.1", test.cases)
		cluster := &fakeCluster{}
		printed, _ := connectShop(t, cluster, test.guard, test.args...)
		var removed []string
		for _, command := range changes(ranCommands(t, ran)) {
			if ids, ok := strings.CutPrefix(command, "role assignment delete --subscription "+shopSubscription+
				" --ids "); ok {
				removed = append(removed, strings.TrimSuffix(ids, " -o none"))
			}
		}
		if !reflect.DeepEqual(removed, test.removed) || cluster.restarts != 1 || !strings.Contains(printed,
			"The agent runs without Guard's old registry") {
			t.Fatalf("%s: removed %v, %d restart(s):\n%s", name, removed, cluster.restarts, printed)
		}
	}
}
