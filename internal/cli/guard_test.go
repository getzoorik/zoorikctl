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
	"github.com/getzoorik/zoorikctl/internal/ui"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, false)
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
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, true)
	commands, err := os.ReadFile(ran)
	if err != nil || !strings.Contains(string(commands), " create ") {
		t.Fatalf("no change was made with no terminal and no question:\n%s\n%s", commands, printed.String())
	}
}

func TestConnectWithGuardOnKeepsTheExistingInstallsGuardRegistry(t *testing.T) {
	target := &kube.Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: kube.AgentConfigMap, Namespace: kube.AgentNamespace},
		Data:       map[string]string{kube.AgentGuardRegistryKey: "apps.azurecr.io/team"}})}
	occupant, err := kube.InspectOccupant(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		guard   bool
		options connectOptions
		want    string
	}{
		{true, connectOptions{}, "apps.azurecr.io/team"},
		{false, connectOptions{}, ""},
		{true, connectOptions{Guard: true, GuardRegistry: "other.azurecr.io"}, ""},
	} {
		if got := keptGuardRegistry(&test.options, occupant, test.guard); got != test.want {
			t.Errorf("guard %v, --guard %v: kept %q, want %q", test.guard, test.options.Guard, got, test.want)
		}
	}
}

func TestConnectRefusesGuardFlagWhenTheTokenHasGuardOff(t *testing.T) {
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"setup":"kind: Namespace"}`))
	}))
	defer control.Close()
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`{"apiVersion":"v1","kind":"Config","current-context":"shop",`+
		`"contexts":[{"name":"shop","context":{"cluster":"shop","user":"me"}}],"users":[{"name":"me","user":{}}],`+
		`"clusters":[{"name":"shop","cluster":{"server":"https://127.0.0.1:1"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var printed bytes.Buffer
	err := runConnect(context.Background(), []string{"--connect-token=zoorik_v1_x", "--api-url=" + control.URL,
		"--kubeconfig=" + kubeconfig, "--guard", "--guard-registry=apps.azurecr.io"},
		&session{out: ui.New(&printed), errs: ui.New(&printed)})
	if refusal.ExitCode(err) != int(refusal.CodeUsage) || !strings.Contains(err.Error(), "Guard off") {
		t.Fatalf("err = %v\n%s", err, printed.String())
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

func oneLine(printed bytes.Buffer) string {
	return strings.Join(strings.Fields(printed.String()), " ")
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
		if err := guardRegistryOfThisCloud(kube.Identity{Cloud: test.cloud}, options); err == nil {
			t.Errorf("%s, %s: accepted right after the cluster is identified", test.cloud, test.registry)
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
		if !strings.Contains(oneLine(printed), test.want) {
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
	if !strings.Contains(oneLine(printed), want) {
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
	if want := "The nodes pull from patched.azurecr.io, so Guard can patch into it"; !strings.Contains(oneLine(printed),
		want) {
		t.Fatalf("%q is not in\n%s", want, printed.String())
	}
}

func TestGuardOffOnAKSPlansTheRemovalOfEveryGuardPush(t *testing.T) {
	ran := fakeAzure(t, "shop.example", agentPushes)
	var printed bytes.Buffer
	g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, guardOptions(), &nodeManager{}, false)
	if err != nil || len(g.removal.Steps) != 2 {
		t.Fatalf("%v, removal %+v\n%s", err, g.removal, printed.String())
	}
	if want := "2 change(s) to make once the agent runs"; !strings.Contains(oneLine(printed), want) {
		t.Fatalf("%q is not in\n%s", want, printed.String())
	}
	if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
		t.Fatalf("planning changed something: %v", changed)
	}

	ran = fakeAzure(t, "shop.example", agentPushes)
	options := guardOptions()
	options.CloudIdentity = "11111111-1111-1111-1111-111111111111"
	if g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, options, &nodeManager{}, false); err != nil ||
		len(g.removal.Steps) != 0 {
		t.Fatalf("with --cloud-identity-client-id: %v, removal %+v", err, g.removal)
	}
	if commands := ranCommands(t, ran); len(commands) > 0 {
		t.Fatalf("with --cloud-identity-client-id az ran: %v", commands)
	}
}

func TestGuardGivingUpPlansNoRemoval(t *testing.T) {
	ran := fakeAzure(t, "shop.example", `"role assignment list"*"--role AcrPull "*) exit 1 ;;
`+agentPushes)
	var printed bytes.Buffer
	out := ui.New(&printed)
	options := guardOptions()
	options.Guard, options.GuardRegistry = true, "patched.azurecr.io"
	g, err := askGuard(context.Background(), &session{out: out}, guardTarget(), kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{}, options, &nodeManager{}, true)
	if err != nil || !g.unfinished || len(g.removal.Steps) > 0 {
		t.Fatalf("%v, unfinished %v, removal %+v\n%s", err, g.unfinished, g.removal, printed.String())
	}
	if err := g.removeStalePush(context.Background(), out, guardTarget(), "", true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(oneLine(printed), "once the agent runs") {
		t.Fatalf("a removal was printed:\n%s", printed.String())
	}
	if changed := changes(ranCommands(t, ran)); len(changed) > 0 {
		t.Fatalf("the cloud changed: %v", changed)
	}
}

// fakeCluster serves the Kubernetes API of the AKS cluster shop: one amd64 node of its subscription, the app pod web
// on apps.azurecr.io, and a Ready agent pod, which a restart of the agent replaces. It keeps what connect applies,
// refuses it when refuseApply is set, and takes the config maps connect writes. refuseRestart refuses the restart,
// and hidePods the agent's pods.
type fakeCluster struct {
	refuseApply       bool
	refuseRestart     bool
	hidePods          bool
	installedRegistry string
	mu                sync.Mutex
	applied           []string
	restartedAt       string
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
	case path == "/api/v1/namespaces/zoorik-agent/configmaps/zoorik-agent-config" && c.installedRegistry != "":
		fmt.Fprint(w, `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"zoorik-agent-config",`+
			`"namespace":"zoorik-agent"},"data":{"`+kube.AgentGuardRegistryKey+`":"`+c.installedRegistry+`"}}`)
	case path == "/api/v1/namespaces/zoorik-agent/pods" && c.hidePods:
		forbidden()
	case path == "/api/v1/namespaces/zoorik-agent/pods":
		c.mu.Lock()
		restartedAt := c.restartedAt
		c.mu.Unlock()
		fmt.Fprint(w, list("PodList", `{"metadata":{"name":"zoorik-agent-1","namespace":"zoorik-agent","labels":`+
			`{"app.kubernetes.io/name":"zoorik-agent"},"annotations":{"`+kube.RestartedAtAnnotation+`":"`+
			restartedAt+`"}},"spec":{"containers":[{"name":"agent","image":"agent"}]},`+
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
	return oneLine(printed), err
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

func TestConnectInstallsNoUncheckedGuardRegistry(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cluster := &fakeCluster{}
	printed, _ := connectShop(t, cluster, true, "--guard", "--guard-registry=patched.azurecr.io")
	if want := "Guard does not patch images this run: The Azure CLI (az) is not installed"; !strings.Contains(printed,
		want) {
		t.Fatalf("%q is not in\n%s", want, printed)
	}
	applied := strings.Join(cluster.applied, "\n")
	if !strings.Contains(applied, "zoorik-agent-config") || strings.Contains(applied, "guardRegistry") {
		t.Fatalf("applied:\n%s", applied)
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
		"the restart is refused":          {refuseRestart: true, installedRegistry: "old.azurecr.io"},
		"the agent's pods cannot be read": {hidePods: true, installedRegistry: "old.azurecr.io"}} {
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
	cluster := &fakeCluster{installedRegistry: "old.azurecr.io"}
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

func TestConnectRemovesGuardsOldPushAtOnceWhenTheAgentsRegistryDoesNotChange(t *testing.T) {
	ran := fakeAzure(t, "127.0.0.1", agentPushes)
	cluster := &fakeCluster{}
	printed, _ := connectShop(t, cluster, false)
	removed := 0
	for _, command := range changes(ranCommands(t, ran)) {
		if strings.HasPrefix(command, "role assignment delete") {
			removed++
		}
	}
	if removed != 2 || cluster.restartedAt != "" || strings.Contains(printed,
		"The agent runs without Guard's old registry") {
		t.Fatalf("%d removal(s), restart %q:\n%s", removed, cluster.restartedAt, printed)
	}
}
