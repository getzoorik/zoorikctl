package kube

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func node(name, providerID string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{ProviderID: providerID},
	}
}

func TestIdentify(t *testing.T) {
	region := map[string]string{RegionLabel: "eastus"}
	tests := []struct {
		name              string
		nodes             []runtime.Object
		wantCloud         string
		wantRegion        string
		wantNodes         int
		wantSubscriptions []string
	}{
		{
			name:      "no node yet is local",
			wantCloud: CloudLocal,
		},
		{
			name: "azure provider ids",
			nodes: []runtime.Object{
				node("a", "azure:///subscriptions/SUB-1/resourceGroups/mc/providers/x/virtualMachines/0", region),
				node("b", "azure:///subscriptions/sub-1/resourceGroups/mc/providers/x/virtualMachines/1", nil),
			},
			wantCloud: CloudAzure, wantRegion: "eastus", wantNodes: 2, wantSubscriptions: []string{"sub-1"},
		},
		{
			name:      "aws provider ids",
			nodes:     []runtime.Object{node("a", "aws:///us-east-1a/i-0abc", nil)},
			wantCloud: CloudAWS, wantNodes: 1,
		},
		{
			name:      "kind nodes are local",
			nodes:     []runtime.Object{node("kind-control-plane", "kind://docker/kind/kind-control-plane", nil)},
			wantCloud: CloudLocal, wantNodes: 1,
		},
		{
			// A virtual node (for example ACI) does not name the cloud, but still counts as a node.
			name: "virtual-kubelet nodes do not decide the cloud",
			nodes: []runtime.Object{
				node("virtual", "azure:///subscriptions/sub-1/x", map[string]string{NodeTypeLabel: VirtualKubeletNodeType}),
				node("real", "aws:///us-east-1a/i-0abc", nil),
			},
			wantCloud: CloudAWS, wantNodes: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := &Target{Clientset: fake.NewSimpleClientset(tt.nodes...)}
			got, err := Identify(context.Background(), target)
			if err != nil {
				t.Fatalf("Identify() error = %v", err)
			}
			if got.Cloud != tt.wantCloud || got.Region != tt.wantRegion || got.Nodes != tt.wantNodes {
				t.Errorf("Identify() = cloud %q region %q nodes %d; want %q %q %d", got.Cloud, got.Region, got.Nodes,
					tt.wantCloud, tt.wantRegion, tt.wantNodes)
			}
			if len(got.Subscriptions) != 0 || len(tt.wantSubscriptions) != 0 {
				if !reflect.DeepEqual(got.Subscriptions, tt.wantSubscriptions) {
					t.Errorf("Subscriptions = %v, want %v", got.Subscriptions, tt.wantSubscriptions)
				}
			}
			if got.Evidence == "" {
				t.Error("Evidence is empty; it is printed to say why the cloud was chosen")
			}
		})
	}
}
