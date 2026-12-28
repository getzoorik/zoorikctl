package kube

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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
