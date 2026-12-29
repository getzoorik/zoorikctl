package kube

import (
	"context"
	"reflect"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
)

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

func TestOpenRegistryPortsWidensTheAgentAndGuardPolicies(t *testing.T) {
	docs, err := setup.Split(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: zoorik-agent, namespace: zoorik-agent}
spec:
  egress:
    - ports: [{port: 53, protocol: UDP}, {port: 443, protocol: TCP}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: zoorik-guard, namespace: zoorik-guard}
spec:
  egress:
    - ports: [{port: 443, protocol: TCP}]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: zoorik-lm-daemon, namespace: zoorik-lm}
spec:
  egress:
    - ports: [{port: 443, protocol: TCP}]
`)
	if err != nil {
		t.Fatal(err)
	}
	got := OpenRegistryPorts(docs, []string{dockerHubRegistry, "ghcr.io:443", "mirror.example:5000",
		"registry.example:5000", "[fd00::1]:8443"})
	want := []string{"mirror.example:5000", "registry.example:5000", "[fd00::1]:8443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("opened = %v, want %v", got, want)
	}
	for index, want := range []int{4, 3, 1} {
		egress, _, _ := unstructured.NestedSlice(docs[index].Object, "spec", "egress")
		if ports := egress[0].(map[string]any)["ports"].([]any); len(ports) != want {
			t.Fatalf("%s holds %d ports, want %d: %v", docs[index].GetName(), len(ports), want, ports)
		}
	}
}
