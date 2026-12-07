package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/ui"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestConnectOpensTheSystemPoolsAnEarlierRunLeftClosed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	nodePools := schema.GroupVersionResource{Group: kube.KarpenterGroup, Version: "v1", Resource: "nodepools"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{nodePools.GroupVersion()})
	mapper.Add(nodePools.GroupVersion().WithKind(kube.KindNodePool), meta.RESTScopeRoot)
	for _, test := range []struct {
		name            string
		dryRun, refused bool
		limit, line     string
	}{
		{"connect", false, false, "8", "NodePool system-surge is open to new machines again, after a connect that " +
			"stopped part-way"},
		{"refused", false, true, "0", "NodePool system-surge stays closed to new machines (refused). The next zoorikctl " +
			"cluster connect opens it."},
		{"dry run", true, false, "0", ""},
	} {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{nodePools: "NodePoolList"},
			&unstructured.Unstructured{Object: map[string]any{"apiVersion": "karpenter.sh/v1", "kind": kube.KindNodePool,
				"metadata": map[string]any{"name": "system-surge", "annotations": map[string]any{
					"coral.zoorik.com/cpu-limit-before": "8"}},
				"spec": map[string]any{"limits": map[string]any{"cpu": "0"}}}})
		if test.refused {
			client.PrependReactor("patch", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("refused")
			})
		}
		target := &kube.Target{Mapper: mapper, Dynamic: client, Clientset: fake.NewSimpleClientset()}
		var printed bytes.Buffer
		options := &connectOptions{}
		options.DryRun = test.dryRun
		if _, err := askNodeManager(context.Background(), &session{out: ui.New(&printed)}, target,
			kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{}, options, true); err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		pool, err := client.Resource(nodePools).Get(context.Background(), "system-surge", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if limit, _, _ := unstructured.NestedString(pool.Object, "spec", "limits", "cpu"); limit != test.limit {
			t.Errorf("%s: the CPU limit is %s, want %s", test.name, limit, test.limit)
		}
		lines := strings.Join(strings.Fields(printed.String()), " ")
		if !strings.Contains(lines, test.line) || (test.dryRun && strings.Contains(lines, "new machines")) {
			t.Errorf("%s: %q is not in %s", test.name, test.line, lines)
		}
	}
}
