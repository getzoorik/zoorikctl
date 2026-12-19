package kube

import (
	"context"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	GuardNamespace = "zoorik-guard"

	GuardGrant = "guard"

	GuardScanningGrant = "guard-scanning"

	GuardPodsPolicy = "zoorik-agent-guard-pods"

	dockerHubRegistry = "docker.io"
)

func GuardInstalled(ctx context.Context, target *Target) (bool, error) {
	return zoorikNamespace(ctx, target, GuardNamespace)
}

// GuardLeftBehind says whether an earlier install's Guard is here for connect to remove: the chart does not own it.
func GuardLeftBehind(ctx context.Context, target *Target, chart bool) (bool, error) {
	return leftBehind(ctx, target, GuardNamespace, chart)
}

func RemoveGuard(ctx context.Context, target *Target) (string, error) {
	return deleteNamespaceNamed(ctx, target, GuardNamespace)
}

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

func guardRemoved(detail string) string {
	return "Guard's scan and patch pods: " + detail + "; the patched images stay in your registry"
}
