package kube

import (
	"context"
	"sort"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	GuardNamespace = "zoorik-guard"

	GuardScanningGrant = "guard-scanning"

	GuardGrant = "guard"

	AgentGuardRegistryKey = "guardRegistry"

	dockerHubRegistry = "docker.io"
)

func WithoutGuardGrants(docs []setup.Document, scanning, fixing bool) []setup.Document {
	kept := make([]setup.Document, 0, len(docs))
	for _, doc := range docs {
		switch doc.GetLabels()[GrantLabel] {
		case GuardScanningGrant:
			if !scanning {
				continue
			}
		case GuardGrant:
			if !fixing {
				continue
			}
		}
		kept = append(kept, doc)
	}
	return kept
}

func RenderGuardFixing(docs []setup.Document) {
	for _, object := range docs {
		if object.GetKind() == kindNamespace && object.GetName() == GuardNamespace {
			_ = unstructured.SetNestedField(object.Object, PodSecurityPrivileged, "metadata", "labels",
				PodSecurityEnforceLabel)
		}
	}
}

func GuardInstalled(ctx context.Context, target *Target) (bool, error) {
	return zoorikNamespace(ctx, target, GuardNamespace)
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
