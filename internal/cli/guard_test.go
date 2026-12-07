package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
