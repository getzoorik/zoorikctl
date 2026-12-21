package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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
	config := setupDoc("v1", "ConfigMap", kube.AgentNamespace, kube.AgentConfigMap, "", nil)
	sensor := setupDoc("v1", "ConfigMap", kube.ThreatSensorNamespace, "zoorik-agent-ca", kube.ThreatsGrant, nil)
	for name, test := range map[string]struct {
		docs []setup.Document
		here bool
	}{
		"Threats off": {[]setup.Document{config}, false},
		"Threats on":  {[]setup.Document{config, sensor}, true},
	} {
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
		if err := installSetup(ctx, ui.New(io.Discard), target, test.docs, false, ""); err != nil {
			t.Fatal(err)
		}
		if len(here) == 0 || here[0] != test.here {
			t.Errorf("%s: the sensor's namespace at the first apply: %v, want %v", name, here, test.here)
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
