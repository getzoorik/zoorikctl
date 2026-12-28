package kube

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/setup"
)

func TestSetupHasLiveMigrationFollowsItsNamespace(t *testing.T) {
	object := func(kind, namespace, name string, labels map[string]string) setup.Document {
		item := &unstructured.Unstructured{}
		item.SetKind(kind)
		item.SetNamespace(namespace)
		item.SetName(name)
		item.SetLabels(labels)
		return item
	}
	nodeOff := []setup.Document{
		object(kindDeployment, AgentNamespace, AgentWorkload, nil),
		object(kindClusterRole, "", "zoorik-agent-live-migration", map[string]string{GrantLabel: "live-migration"}),
	}
	if SetupHasLiveMigration(nodeOff) {
		t.Fatal("a setup whose only live-migration object is the agent's own grant carries no daemon")
	}
	for _, carried := range []setup.Document{
		object(kindNamespace, "", LiveMigrationNamespace, nil),
		object(kindDaemonSet, LiveMigrationNamespace, LiveMigrationWorkload, nil),
	} {
		if !SetupHasLiveMigration(append(nodeOff, carried)) {
			t.Fatalf("a setup with %s/%s carries live migration", carried.GetKind(), carried.GetName())
		}
	}
}

func TestRemoveLiveMigrationCALeavesTheChartsAndOthers(t *testing.T) {
	ctx := context.Background()
	secret := func(labels map[string]string, managers ...metav1.ManagedFieldsEntry) []runtime.Object {
		return []runtime.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: LiveMigrationCASecret,
			Namespace: AgentNamespace, Labels: labels, ManagedFields: managers}}}
	}
	for name, test := range map[string]struct {
		secrets []runtime.Object
		chart   bool
		removed bool
	}{
		"connect's":                       {secret(zoorikLabels, byZoorikctl...), false, true},
		"connect's, on the chart's agent": {secret(zoorikLabels, byZoorikctl...), true, true},
		"the chart's":                     {secret(chartLabels), false, false},
		"someone else's":                  {secret(nil), false, false},
		"none":                            {nil, false, false},
	} {
		target := &Target{Clientset: fake.NewSimpleClientset(test.secrets...)}
		removed, err := RemoveLiveMigrationCA(ctx, target, test.chart)
		if err != nil || removed != test.removed {
			t.Errorf("%s: RemoveLiveMigrationCA = %v, %v; want %v", name, removed, err, test.removed)
		}
		_, err = target.Clientset.CoreV1().Secrets(AgentNamespace).Get(ctx, LiveMigrationCASecret, metav1.GetOptions{})
		if left := !apierrors.IsNotFound(err); left != (len(test.secrets) > 0 && !test.removed) {
			t.Errorf("%s: the secret is left = %v, %v", name, left, err)
		}
	}
}
