package kube

import (
	"context"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	GuardNamespace = "zoorik-guard"

	GuardGrant = "guard"

	GuardScanningGrant = "guard-scanning"

	GuardPodsPolicy = "zoorik-agent-guard-pods"

	dockerHubRegistry = "docker.io"

	kindNetworkPolicy = "NetworkPolicy"
)

// registryPolicies names, by namespace, the NetworkPolicy whose first egress rule opens the ports of the image
// registries the agent and Guard's pods read.
var registryPolicies = map[string]string{AgentNamespace: AgentWorkload, GuardNamespace: GuardNamespace}

func ImageRegistries(ctx context.Context, target *Target) ([]string, error) {
	pods, err := target.Clientset.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var registries []string
	for _, pod := range pods.Items {
		for _, image := range podImages(pod) {
			if registry := imageRegistry(image); !seen[registry] {
				seen[registry] = true
				registries = append(registries, registry)
			}
		}
	}
	sort.Strings(registries)
	return registries, nil
}

func podImages(pod corev1.Pod) []string {
	var images []string
	for _, container := range pod.Spec.InitContainers {
		images = append(images, container.Image)
	}
	for _, container := range pod.Spec.Containers {
		images = append(images, container.Image)
	}
	for _, container := range pod.Spec.EphemeralContainers {
		images = append(images, container.Image)
	}
	return images
}

func imageRegistry(image string) string {
	first, _, found := strings.Cut(image, "/")
	if !found || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return dockerHubRegistry
	}
	return strings.ToLower(first)
}

// OpenRegistryPorts adds the port of each registry that names one to the agent's and Guard's NetworkPolicies, so
// their pods reach a registry on a port other than 80 and 443. It returns the registries whose port it opened.
func OpenRegistryPorts(docs []setup.Document, registries []string) []string {
	opened := map[int64]bool{}
	var named []string
	for _, registry := range registries {
		port, ok := registryPort(registry)
		if !ok {
			continue
		}
		for _, doc := range docs {
			if doc.GetKind() == kindNetworkPolicy && registryPolicies[doc.GetNamespace()] == doc.GetName() &&
				openPort(doc, port) {
				opened[port] = true
			}
		}
		if opened[port] {
			named = append(named, registry)
		}
	}
	return named
}

func registryPort(registry string) (int64, bool) {
	_, text, err := net.SplitHostPort(registry)
	if err != nil {
		return 0, false
	}
	port, err := strconv.ParseInt(text, 10, 64)
	return port, err == nil && port > 0 && port <= 65535
}

func openPort(policy setup.Document, port int64) bool {
	egress, found, err := unstructured.NestedSlice(policy.Object, "spec", "egress")
	if err != nil || !found || len(egress) == 0 {
		return false
	}
	rule, ok := egress[0].(map[string]any)
	if !ok {
		return false
	}
	ports, _, _ := unstructured.NestedSlice(rule, "ports")
	for _, entry := range ports {
		if open, ok := entry.(map[string]any); ok && open["protocol"] == "TCP" && open["port"] == port {
			return false
		}
	}
	rule["ports"] = append(ports, map[string]any{"port": port, "protocol": "TCP"})
	egress[0] = rule
	return unstructured.SetNestedSlice(policy.Object, egress, "spec", "egress") == nil
}
