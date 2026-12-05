package kube

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/setup"
)

func guardDoc(kind, name, grant string) setup.Document {
	doc := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": kind,
		"metadata": map[string]any{"name": name}}}
	if grant != "" {
		doc.SetLabels(map[string]string{GrantLabel: grant})
	}
	return doc
}

func guardDocNames(docs []setup.Document) []string {
	names := make([]string, 0, len(docs))
	for _, doc := range docs {
		names = append(names, doc.GetName())
	}
	return names
}

func TestWithoutGuardGrantsKeepsOnlyTheLanesTurnedOn(t *testing.T) {
	docs := []setup.Document{guardDoc("ClusterRole", "agent", ""),
		guardDoc("Namespace", GuardNamespace, GuardScanningGrant),
		guardDoc("ClusterRole", "fixing", GuardGrant),
		guardDoc("ClusterRole", "nodes", NodeManagerGrant)}
	for _, test := range []struct {
		scanning, fixing bool
		want             []string
	}{
		{false, false, []string{"agent", "nodes"}},
		{true, false, []string{"agent", GuardNamespace, "nodes"}},
		{true, true, []string{"agent", GuardNamespace, "fixing", "nodes"}},
	} {
		if got := guardDocNames(WithoutGuardGrants(docs, test.scanning, test.fixing)); !reflect.DeepEqual(got,
			test.want) {
			t.Fatalf("scanning=%v fixing=%v kept %v, want %v", test.scanning, test.fixing, got, test.want)
		}
	}
}

func TestRenderGuardFixingMakesTheNamespacePrivileged(t *testing.T) {
	namespace := guardDoc("Namespace", GuardNamespace, GuardScanningGrant)
	namespace.SetLabels(map[string]string{GrantLabel: GuardScanningGrant, PodSecurityEnforceLabel: "restricted"})
	other := guardDoc("Namespace", AgentNamespace, "")
	RenderGuardFixing([]setup.Document{namespace, other})
	if got := namespace.GetLabels()[PodSecurityEnforceLabel]; got != PodSecurityPrivileged {
		t.Fatalf("%s enforce = %q", GuardNamespace, got)
	}
	if got := other.GetLabels()[PodSecurityEnforceLabel]; got != "" {
		t.Fatalf("%s enforce = %q", AgentNamespace, got)
	}
}

func TestImageRegistry(t *testing.T) {
	for image, want := range map[string]string{
		"nginx":                              dockerHubRegistry,
		"library/nginx:1.27":                 dockerHubRegistry,
		"ghcr.io/getzoorik/coral/agent:1":    "ghcr.io",
		"Apps.AzureCR.io/shop/web@sha256:ab": "apps.azurecr.io",
		"localhost:5000/web":                 "localhost:5000",
		"localhost/web":                      "localhost",
		"111122223333.dkr.ecr.eu-west-1.amazonaws.com/shop/web:2": "111122223333.dkr.ecr.eu-west-1.amazonaws.com",
	} {
		if got := imageRegistry(image); got != want {
			t.Fatalf("imageRegistry(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestImageRegistriesListsEveryContainerOnce(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: "init", Image: "apps.azurecr.io/init:1"}},
		Containers:     []corev1.Container{{Name: "web", Image: "apps.azurecr.io/web:1"}, {Name: "proxy", Image: "envoy"}},
		EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name: "debug", Image: "ghcr.io/tools/debug:1"}}},
	}}
	target := &Target{Clientset: fake.NewSimpleClientset(pod)}
	got, err := ImageRegistries(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"apps.azurecr.io", dockerHubRegistry, "ghcr.io"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registries = %v, want %v", got, want)
	}
}
