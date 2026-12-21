package kube

import (
	"context"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/setup"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"
)

func TestSetupHasContainmentWhenItCarriesTheGrant(t *testing.T) {
	grant := &unstructured.Unstructured{}
	grant.SetLabels(map[string]string{GrantLabel: ContainmentGrant})
	threats := &unstructured.Unstructured{}
	threats.SetLabels(map[string]string{GrantLabel: ThreatsGrant})
	if !SetupHasContainment([]setup.Document{threats, grant}) {
		t.Fatal("a setup with the containment grant has no containment")
	}
	if SetupHasContainment([]setup.Document{threats}) {
		t.Fatal("a setup without the containment grant has containment")
	}
}

func TestInspectOccupantReadsTheSnapshotStorage(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace},
		Data:       map[string]string{AgentSnapshotStorageKey: " https://acme.blob.core.windows.net/snapshots "}})}
	occupant, err := InspectOccupant(context.Background(), target)
	if err != nil || occupant.SnapshotStorage != "https://acme.blob.core.windows.net/snapshots" {
		t.Fatalf("occupant = %+v, %v", occupant, err)
	}
}
