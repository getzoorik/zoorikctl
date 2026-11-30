package kube

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func nodePool(name string, limit any) *unstructured.Unstructured {
	pool := coralObject(KindNodePool, name, nil)
	if limit != nil {
		_ = unstructured.SetNestedField(pool.Object, limit, "spec", "limits", "cpu")
	}
	return pool
}

// systemPoolTarget returns the customer's and the agent's client too.
func systemPoolTarget(pools ...runtime.Object) (target *Target, admin, agent *dynamicfake.FakeDynamicClient) {
	target = disconnectTarget(nil, pools...)
	admin = target.Dynamic.(*dynamicfake.FakeDynamicClient)
	agent = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	agent.PrependReactor("*", "*", clienttesting.ObjectReaction(admin.Tracker()))
	target.Agent = agent
	return target, admin, agent
}

func patchedBy(client *dynamicfake.FakeDynamicClient) []string {
	var names []string
	for _, action := range client.Actions() {
		if patch, ok := action.(clienttesting.PatchAction); ok {
			names = append(names, patch.GetName())
		}
	}
	client.ClearActions()
	return names
}

func limitsOf(t *testing.T, target *Target) map[string]string {
	t.Helper()
	limits := map[string]string{}
	list, err := target.Dynamic.Resource(nodePoolResource).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, pool := range list.Items {
		limit := "none"
		if cpu, limited, _ := unstructured.NestedFieldNoCopy(pool.Object, "spec", "limits", "cpu"); limited {
			limit = fmt.Sprint(cpu)
		}
		if before, closed := pool.GetAnnotations()["coral.zoorik.com/cpu-limit-before"]; closed {
			limit += fmt.Sprintf(", before %q", before)
		}
		limits[pool.GetName()] = limit
	}
	return limits
}

func namesOf(pools []SystemPool) []string {
	var names []string
	for _, pool := range pools {
		names = append(names, pool.Name)
	}
	return names
}

func TestSystemPoolsCloseAndOpen(t *testing.T) {
	ctx := context.Background()
	both := []string{"system-surge", "zoorik-system"}
	open := map[string]string{"default": "100", "system-surge": "8", "zoorik": "none", "zoorik-system": "none"}
	closed := map[string]string{"default": "100", "system-surge": `0, before "8"`, "zoorik": "none",
		"zoorik-system": `0, before ""`}
	target, admin, agent := systemPoolTarget(nodePool("default", "100"), nodePool("system-surge", int64(8)),
		nodePool("zoorik", nil), nodePool("zoorik-system", nil))
	for range 2 {
		pools, err := CloseSystemPools(ctx, target)
		if err != nil || !reflect.DeepEqual(namesOf(pools), both) {
			t.Fatalf("closed %v, %v", namesOf(pools), err)
		}
		if got := limitsOf(t, target); !reflect.DeepEqual(got, closed) {
			t.Fatalf("limits = %v, want %v", got, closed)
		}
	}
	if byAdmin, byAgent := patchedBy(admin), patchedBy(agent); !reflect.DeepEqual(byAdmin, []string{"system-surge"}) ||
		!reflect.DeepEqual(byAgent, []string{"zoorik-system"}) {
		t.Fatalf("closed by the customer %v, by the agent %v", byAdmin, byAgent)
	}
	pools, err := ClosedSystemPools(ctx, target)
	if err != nil || !reflect.DeepEqual(namesOf(pools), both) {
		t.Fatalf("closed at the next connect: %v, %v", namesOf(pools), err)
	}
	if err := OpenSystemPools(ctx, target, pools); err != nil {
		t.Fatal(err)
	}
	if got := limitsOf(t, target); !reflect.DeepEqual(got, open) {
		t.Fatalf("opened: limits = %v, want %v", got, open)
	}
	if byAdmin, byAgent := patchedBy(admin), patchedBy(agent); !reflect.DeepEqual(byAdmin, []string{"system-surge"}) ||
		!reflect.DeepEqual(byAgent, []string{"zoorik-system"}) {
		t.Fatalf("opened by the customer %v, by the agent %v", byAdmin, byAgent)
	}
	if pools, err := ClosedSystemPools(ctx, target); err != nil || len(pools) != 0 {
		t.Fatalf("nothing is closed: %v, %v", namesOf(pools), err)
	}

	only, _, _ := systemPoolTarget(nodePool("default", nil), nodePool("zoorik-system", "4"))
	if pools, err := CloseSystemPools(ctx, only); err != nil || !reflect.DeepEqual(namesOf(pools), both[1:]) {
		t.Fatalf("without system-surge: %v, %v", namesOf(pools), err)
	}
	unserved := &Target{Mapper: meta.NewDefaultRESTMapper(nil)}
	if pools, err := CloseSystemPools(ctx, unserved); err != nil || len(pools) != 0 {
		t.Fatalf("without NodePools: %v, %v", namesOf(pools), err)
	}
}

func TestSystemPoolsRefused(t *testing.T) {
	ctx := context.Background()
	refuse := func(client *dynamicfake.FakeDynamicClient, verb string) {
		client.PrependReactor(verb, "*", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("refused")
		})
	}
	target, _, agent := systemPoolTarget(nodePool("system-surge", "8"), nodePool("zoorik-system", "8"))
	refuse(agent, "patch")
	pools, err := CloseSystemPools(ctx, target)
	if err == nil || err.Error() != "NodePool zoorik-system could not be held from adding a machine (refused)" ||
		!reflect.DeepEqual(namesOf(pools), []string{"system-surge"}) {
		t.Fatalf("closed %v, %v", namesOf(pools), err)
	}

	target, admin, agent := systemPoolTarget(nodePool("system-surge", "8"), nodePool("zoorik-system", "8"))
	pools, err = CloseSystemPools(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Tracker().Delete(nodePoolResource, "", "system-surge"); err != nil {
		t.Fatal(err)
	}
	refuse(agent, "patch")
	if err := OpenSystemPools(ctx, target, pools); err == nil || err.Error() != "NodePool zoorik-system stays closed to "+
		"new machines (refused). The next zoorikctl cluster connect opens it." {
		t.Fatalf("opened: %v", err)
	}

	refuse(admin, "get")
	if pools, err := CloseSystemPools(ctx, target); err == nil || len(pools) != 0 || err.Error() !=
		"node auto provisioning could not be held from adding a machine (refused)" {
		t.Fatalf("unread: closed %v, %v", namesOf(pools), err)
	}
	if _, err := ClosedSystemPools(ctx, target); err == nil {
		t.Fatal("unread: no error")
	}
}

func TestAwaitSystemPods(t *testing.T) {
	const limit = 200 * time.Millisecond
	in := func(namespace, machine string, phase corev1.PodPhase) *corev1.Pod {
		item := podOn(machine, "app", phase, "10m", "10Mi")
		item.Namespace = namespace
		return item
	}
	for what, test := range map[string]struct {
		pod   *corev1.Pod
		waits bool
	}{
		"waits for a machine":            {in("kube-system", "", corev1.PodPending), true},
		"starts on its machine":          {in("kube-system", "node1", corev1.PodPending), false},
		"runs":                           {in("kube-system", "node1", corev1.PodRunning), false},
		"waits outside kube-system":      {in("apps", "", corev1.PodPending), false},
		"failed before it had a machine": {in("kube-system", "", corev1.PodFailed), false},
	} {
		started := time.Now()
		AwaitSystemPods(context.Background(), &Target{Clientset: fake.NewSimpleClientset(test.pod)}, limit)
		if waited := time.Since(started) >= limit; waited != test.waits {
			t.Errorf("a pod that %s: waited %v, want %v", what, waited, test.waits)
		}
	}
}
