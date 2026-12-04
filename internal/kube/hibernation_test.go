package kube

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

var wakeTime = time.Date(2026, time.December, 4, 21, 30, 0, 0, time.UTC)

func hibernationRecord(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: HibernationConfigMap, Namespace: AgentNamespace},
		Data: data}
}

func podWithGates(namespace, name string, gates ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app"}}}}
	for _, gate := range gates {
		pod.Spec.SchedulingGates = append(pod.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: gate})
	}
	return pod
}

func plannedWake(t *testing.T, target *Target) *ReleasePlan {
	t.Helper()
	plan := &ReleasePlan{}
	if err := plan.readHibernation(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	plan.Wake = plan.wakeItems()
	return plan
}

func gatesOf(t *testing.T, target *Target, namespace, name string) []string {
	t.Helper()
	pod, err := target.Clientset.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, gate := range pod.Spec.SchedulingGates {
		names = append(names, gate.Name)
	}
	return names
}

func TestWakeClusterTakesTheMarkAndEveryHoldOff(t *testing.T) {
	ctx := context.Background()
	target := &Target{Clientset: fake.NewSimpleClientset(
		hibernationRecord(map[string]string{hibernationAsleep: "2026-12-04T20:00:07Z", "times": "{}"}),
		podWithGates("shop", "web-1", HibernationHold),
		podWithGates("shop", "web-2", "example.com/own", HibernationHold),
		podWithGates("shop", "api-1"),
	)}
	plan := plannedWake(t, target)
	if len(plan.Wake) != 2 || !strings.Contains(plan.Wake[0].Describe(), "the night's mark taken off") ||
		plan.Wake[1].Describe() != "2 pods held for the night: the hold taken off, so they start" {
		t.Fatalf("plan = %#v", plan.Wake)
	}
	var reported []string
	if err := plan.WakeCluster(ctx, target, wakeTime, func(item ReleaseItem) {
		reported = append(reported, item.Describe())
	}); err != nil {
		t.Fatal(err)
	}
	record, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, HibernationConfigMap,
		metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{hibernationLeaving: "2026-12-04T21:30:00Z", "times": "{}"}; !reflect.DeepEqual(
		record.Data, want) {
		t.Fatalf("record = %v, want %v", record.Data, want)
	}
	if gates := gatesOf(t, target, "shop", "web-1"); len(gates) != 0 {
		t.Fatalf("web-1 gates = %v", gates)
	}
	if gates := gatesOf(t, target, "shop", "web-2"); !reflect.DeepEqual(gates, []string{"example.com/own"}) {
		t.Fatalf("web-2 gates = %v", gates)
	}
	if len(reported) != 2 || reported[1] != "2 pods held for the night: the hold taken off, so they start" {
		t.Fatalf("reported = %v", reported)
	}
}

func TestWakeClusterNamesWhatKubernetesRefused(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(
		hibernationRecord(map[string]string{hibernationAsleep: "2026-12-04T20:00:07Z"}),
		podWithGates("shop", "web-1", HibernationHold),
		podWithGates("bank", "ledger-1", HibernationHold),
	)
	client.PrependReactor("patch", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "bank" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "ledger-1",
				errors.New("a policy keeps this pod's spec"))
		}
		return false, nil, nil
	})
	target := &Target{Clientset: client}
	plan := plannedWake(t, target)
	var left []ReleaseItem
	woken := ""
	if err := plan.WakeCluster(ctx, target, wakeTime, func(item ReleaseItem) {
		if item.Left {
			left = append(left, item)
		} else if item.Kind == "" {
			woken = item.Describe()
		}
	}); err != nil {
		t.Fatal(err)
	}
	if woken != "1 pod held for the night: the hold taken off, so they start" {
		t.Fatalf("woken = %q", woken)
	}
	if len(left) != 1 || left[0].Kind != kindPod || left[0].Namespace != "bank" || left[0].Name != "ledger-1" ||
		!strings.Contains(left[0].Detail, "a policy keeps this pod's spec") {
		t.Fatalf("left = %#v", left)
	}
	if gates := gatesOf(t, target, "bank", "ledger-1"); !reflect.DeepEqual(gates, []string{HibernationHold}) {
		t.Fatalf("ledger-1 gates = %v", gates)
	}
}

func TestWakeClusterMarksAnAwakeClusterLeavingWithoutAWord(t *testing.T) {
	ctx := context.Background()
	target := &Target{Clientset: fake.NewSimpleClientset(hibernationRecord(nil), podWithGates("shop", "web-1"))}
	plan := plannedWake(t, target)
	if len(plan.Wake) != 0 {
		t.Fatalf("plan = %#v", plan.Wake)
	}
	var reported []ReleaseItem
	if err := plan.WakeCluster(ctx, target, wakeTime, func(item ReleaseItem) {
		reported = append(reported, item)
	}); err != nil {
		t.Fatal(err)
	}
	if len(reported) != 0 {
		t.Fatalf("reported = %#v", reported)
	}
	record, _ := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, HibernationConfigMap,
		metav1.GetOptions{})
	if record.Data[hibernationLeaving] != "2026-12-04T21:30:00Z" {
		t.Fatalf("record = %v", record.Data)
	}
}

func TestHeldPodsWakeWhileTheMarkIsOff(t *testing.T) {
	ctx := context.Background()
	target := &Target{Clientset: fake.NewSimpleClientset(hibernationRecord(nil),
		podWithGates("shop", "web-1", HibernationHold))}
	plan := plannedWake(t, target)
	if len(plan.Wake) != 1 || plan.Wake[0].Describe() != "1 pod held for the night: the hold taken off, so they start" {
		t.Fatalf("plan = %#v", plan.Wake)
	}
	if err := plan.WakeCluster(ctx, target, wakeTime, func(ReleaseItem) {}); err != nil {
		t.Fatal(err)
	}
	if gates := gatesOf(t, target, "shop", "web-1"); len(gates) != 0 {
		t.Fatalf("web-1 gates = %v", gates)
	}
}

func TestNothingToWakeWithoutTheRecordOrAHold(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset(podWithGates("shop", "web-1"))}
	if plan := plannedWake(t, target); len(plan.Wake) != 0 {
		t.Fatalf("plan = %#v", plan.Wake)
	}
}

func TestClearLeaving(t *testing.T) {
	ctx := context.Background()
	target := &Target{Clientset: fake.NewSimpleClientset(hibernationRecord(map[string]string{
		hibernationLeaving: "2026-12-04T21:30:00Z", "times": "{}"}))}
	if cleared, err := ClearLeaving(ctx, target); err != nil || !cleared {
		t.Fatalf("cleared = %v, %v", cleared, err)
	}
	record, _ := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(ctx, HibernationConfigMap,
		metav1.GetOptions{})
	if !reflect.DeepEqual(record.Data, map[string]string{"times": "{}"}) {
		t.Fatalf("record = %v", record.Data)
	}
	if cleared, err := ClearLeaving(ctx, target); err != nil || cleared {
		t.Fatalf("second clear = %v, %v", cleared, err)
	}
	absent := &Target{Clientset: fake.NewSimpleClientset()}
	if cleared, err := ClearLeaving(ctx, absent); err != nil || cleared {
		t.Fatalf("no record = %v, %v", cleared, err)
	}
}
