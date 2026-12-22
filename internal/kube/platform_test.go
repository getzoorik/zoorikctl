package kube

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/getzoorik/zoorikctl/internal/setup"
)

const sizedSetup = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: zoorik-agent
  namespace: zoorik-system
spec:
  template:
    spec:
      containers:
      - name: agent
        resources:
          limits:
            memory: 512Mi
          requests:
            cpu: 100m
            memory: 256Mi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: zoorik-agent-webhook
  namespace: zoorik-system
spec:
  template:
    spec:
      containers:
      - name: webhook
        resources:
          limits:
            memory: 384Mi
          requests:
            cpu: 50m
            memory: 192Mi
`

func TestPlatformSizesTheAgentByPodsAndGuard(t *testing.T) {
	cases := []struct {
		name                                                   string
		pods                                                   int
		counted, guard                                         bool
		agentRequest, agentLimit, webhookRequest, webhookLimit string
	}{
		{"guard on, small cluster", 60, true, true, "256Mi", "1Gi", "192Mi", "384Mi"},
		{"guard on, pods not counted", 0, false, true, "256Mi", "1Gi", "192Mi", "384Mi"},
		{"guard off, small cluster", 60, true, false, "256Mi", "512Mi", "192Mi", "384Mi"},
		{"guard on, 20,000 pods", 20000, true, true, "512Mi", "1Gi", "256Mi", "512Mi"},
		{"guard on, 50,000 pods", 50000, true, true, "1Gi", "2Gi", "512Mi", "1Gi"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			docs, err := setup.Split(sizedSetup)
			if err != nil {
				t.Fatal(err)
			}
			platform := Platform{Pods: c.pods, PodsCounted: c.counted}
			platform.size(c.guard)
			if _, err := platform.Adapt(docs); err != nil {
				t.Fatal(err)
			}
			for index, want := range [][2]string{{c.agentRequest, c.agentLimit}, {c.webhookRequest, c.webhookLimit}} {
				request, limit := memoryOf(t, docs[index])
				if request != want[0] || limit != want[1] {
					t.Fatalf("%s memory = %s / %s, want %s / %s", docs[index].GetName(), request, limit, want[0],
						want[1])
				}
			}
		})
	}
}

func memoryOf(t *testing.T, object *unstructured.Unstructured) (string, string) {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(object.Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) != 1 {
		t.Fatalf("containers = %v, %v", containers, err)
	}
	container := containers[0].(map[string]any)
	request, _, _ := unstructured.NestedString(container, "resources", "requests", "memory")
	limit, _, _ := unstructured.NestedString(container, "resources", "limits", "memory")
	return request, limit
}
