package kube

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/setup"
)

var recordTime = time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)

func readRecord(t *testing.T, target *Target) *corev1.ConfigMap {
	t.Helper()
	record, err := target.Clientset.CoreV1().ConfigMaps(AgentNamespace).Get(context.Background(), ConnectRecordName,
		metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the record: %v", err)
	}
	return record
}

func TestConnectRecordFirstYesWritesPoolsAndPending(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	err := WriteConnectRecord(context.Background(), target, ConnectRecord{Answer: AnswerYes, Key: "aks.json",
		Pools: `{"pools":[]}`}, recordTime)
	if err != nil {
		t.Fatal(err)
	}
	record := readRecord(t, target)
	want := map[string]string{"answer": "yes", "blocker": "", "provisioner": "pending",
		"recordedAt": "2026-11-29T10:00:00Z", "aks.json": `{"pools":[]}`}
	if !reflect.DeepEqual(record.Data, want) {
		t.Fatalf("data = %v, want %v", record.Data, want)
	}
	if record.Labels[ManagedByLabelKey] != "zoorikctl" {
		t.Fatalf("labels = %v", record.Labels)
	}
}

func TestConnectRecordKeepsPoolsOnceAYesWroteThem(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerYes, Key: "eks.json", Pools: "first"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	if err := MarkProvisionerReady(ctx, target); err != nil {
		t.Fatal(err)
	}
	later := recordTime.Add(time.Hour)
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerNo, Blocker: "kubenet", Key: "eks.json",
		Pools: "emptied"}, later); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"answer": "no", "blocker": "kubenet", "provisioner": "ready",
		"recordedAt": "2026-11-29T11:00:00Z", "eks.json": "first"}
	if got := readRecord(t, target).Data; !reflect.DeepEqual(got, want) {
		t.Fatalf("data = %v, want %v", got, want)
	}
}

func TestConnectRecordKeepsPoolsThroughANodeOffConnect(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerYes, Key: "aks.json", Pools: "first"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	if err := MarkProvisionerReady(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerNo}, recordTime); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t, target).Data; got["aks.json"] != "first" || got["answer"] != "no" {
		t.Fatalf("after a Node-off connect: %v", got)
	}
}

func TestConnectRecordAddsThePoolsALaterYesFinds(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	write := func(answer, pools string) {
		t.Helper()
		if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: answer, Key: "eks.json", Pools: pools},
			recordTime); err != nil {
			t.Fatal(err)
		}
	}
	first := `{"autoscalingGroups":[],"nodeGroups":[{"desiredSize":3,"minSize":2,"name":"workers"}]}`
	write(AnswerYes, first)
	later := `{"nodeGroups":[{"name":"workers","minSize":0,"desiredSize":0},{"name":"batch","minSize":1,` +
		`"desiredSize":4}],"autoscalingGroups":[{"name":"self-managed","minSize":1}]}`
	write(AnswerNo, later)
	if got := readRecord(t, target).Data["eks.json"]; got != first {
		t.Fatalf("after a No: %s", got)
	}
	write(AnswerYes, later)
	want := `{"autoscalingGroups":[{"minSize":1,"name":"self-managed"}],"nodeGroups":[{"desiredSize":3,"minSize":2,` +
		`"name":"workers"},{"desiredSize":4,"minSize":1,"name":"batch"}]}`
	if got := readRecord(t, target).Data["eks.json"]; got != want {
		t.Fatalf("after a later Yes: %s, want %s", got, want)
	}
}

func TestSwitchOffWaitsForThePoolsAndTheGate(t *testing.T) {
	pools := schema.GroupVersionResource{Group: KarpenterGroup, Version: "v1", Resource: "nodepools"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{pools.GroupVersion()})
	mapper.Add(pools.GroupVersion().WithKind(KindNodePool), meta.RESTScopeRoot)
	for _, test := range []struct {
		name  string
		ready string
		gate  map[string]string
		want  bool
	}{
		{"ready, held, marked", "True", map[string]string{"hold": "true", "marked": "true"}, true},
		{"ready, held, not marked yet", "True", map[string]string{"hold": "true"}, false},
		{"ready, marked, not held", "True", map[string]string{"marked": "true"}, false},
		{"ready, not held yet", "True", nil, false},
		{"not ready, held, marked", "False", map[string]string{"hold": "true", "marked": "true"}, false},
	} {
		pool := &unstructured.Unstructured{Object: map[string]any{"apiVersion": KarpenterGroup + "/v1",
			"kind": KindNodePool, "metadata": map[string]any{"name": CoralNodePool}, "status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": test.ready}}}}}
		target := &Target{Mapper: mapper, Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: EvictionGate, Namespace: AgentNamespace}, Data: test.gate}),
			Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pool)}
		got, err := switchOffReady(context.Background(), target, []string{CoralNodePool})
		if err != nil || got != test.want {
			t.Errorf("%s: %v, %v, want %v", test.name, got, err, test.want)
		}
	}
}

func TestForgetMarked(t *testing.T) {
	const entry = `{"pod":"only-1"}`
	for _, before := range []map[string]string{{"hold": "true", "marked": "true", "apps.only-1": entry},
		{"hold": "true", "apps.only-1": entry}} {
		target := &Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: EvictionGate, Namespace: AgentNamespace}, Data: before})}
		if err := forgetMarked(context.Background(), target); err != nil {
			t.Fatal(err)
		}
		after, err := gateRecord(context.Background(), target)
		if want := map[string]string{"hold": "true", "apps.only-1": entry}; err != nil || !reflect.DeepEqual(after, want) {
			t.Errorf("%v became %v, %v", before, after, err)
		}
	}
	if err := forgetMarked(context.Background(), &Target{Clientset: fake.NewSimpleClientset()}); err != nil {
		t.Errorf("without a record: %v", err)
	}
}

func TestConnectRecordNoIsReplacedByTheNextConnect(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerNo, Key: "aks.json", Pools: "before"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t, target).Data; got["provisioner"] != "" || got["aks.json"] != "before" {
		t.Fatalf("after a No: %v", got)
	}
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerYes, Key: "aks.json", Pools: "now"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	got := readRecord(t, target).Data
	if got["aks.json"] != "now" || got["provisioner"] != "pending" || got["answer"] != "yes" {
		t.Fatalf("after a Yes: %v", got)
	}
	answer, err := ConnectRecordAnswer(ctx, target)
	if err != nil || answer != AnswerYes {
		t.Fatalf("answer = %q, %v", answer, err)
	}
}

func TestConnectRecordKeepsTheSizesZoorikctlLeft(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	write := func(answer string) {
		t.Helper()
		if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: answer, Key: "aks.json",
			Pools: `{"pools":[]}`}, recordTime); err != nil {
			t.Fatal(err)
		}
	}
	write(AnswerYes)
	if err := NotePoolSize(ctx, target, "nodepool1", "Standard_D2s_v5", "Standard_D2as_v5"); err != nil {
		t.Fatal(err)
	}
	for _, answer := range []string{AnswerYes, AnswerNo} {
		write(answer)
		left, asked := PoolSize(readRecord(t, target).Data, "nodepool1")
		if left != "Standard_D2s_v5" || asked != "Standard_D2as_v5" {
			t.Fatalf("after a later %s: left %q, asked %q", answer, left, asked)
		}
	}
}

func TestNotePoolSize(t *testing.T) {
	target := &Target{Clientset: fake.NewSimpleClientset()}
	ctx := context.Background()
	if err := NotePoolSize(ctx, target, "nodepool1", "Standard_D2s_v5", ""); err == nil {
		t.Fatal("a size was noted without a connect record")
	}
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerYes, Key: "aks.json",
		Pools: `{"pools":[]}`}, recordTime); err != nil {
		t.Fatal(err)
	}
	before := readRecord(t, target).Data
	for _, pool := range []string{"nodepool1", "nodepool2"} {
		if err := NotePoolSize(ctx, target, pool, "Standard_D2s_v5", "Standard_D2as_v5"); err != nil {
			t.Fatal(err)
		}
	}
	if err := NotePoolSize(ctx, target, "nodepool2", "Standard_D2as_v5", ""); err != nil {
		t.Fatal(err)
	}
	after := readRecord(t, target).Data
	for pool, want := range map[string]string{"nodepool1": "Standard_D2s_v5 Standard_D2as_v5",
		"nodepool2": "Standard_D2as_v5 "} {
		if left, asked := PoolSize(after, pool); left+" "+asked != want {
			t.Errorf("%s: left %q, asked %q, want %q", pool, left, asked, want)
		}
	}
	if len(after) != len(before)+3 || after["aks.json"] != before["aks.json"] {
		t.Fatalf("data = %v, was %v", after, before)
	}
}

func TestConnectRecordAnswerWithoutRecord(t *testing.T) {
	answer, err := ConnectRecordAnswer(context.Background(), &Target{Clientset: fake.NewSimpleClientset()})
	if err != nil || answer != "" {
		t.Fatalf("answer = %q, %v", answer, err)
	}
}

func TestWithoutGrant(t *testing.T) {
	doc := func(name, grant string) setup.Document {
		item := &unstructured.Unstructured{}
		item.SetName(name)
		if grant != "" {
			item.SetLabels(map[string]string{GrantLabel: grant})
		}
		return item
	}
	docs := []setup.Document{doc("agent", ""), doc("manager", NodeManagerGrant), doc("daemon", LiveMigrationGrant),
		doc("patch", GuardGrant)}
	for grant, want := range map[string][]string{NodeManagerGrant: {"agent", "daemon", "patch"},
		GuardGrant: {"agent", "manager", "daemon"}} {
		var names []string
		for _, item := range WithoutGrant(docs, grant) {
			names = append(names, item.GetName())
		}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("without %s kept %v", grant, names)
		}
	}
}

func pod(name string, phase corev1.PodPhase, selector map[string]string, terms ...corev1.NodeSelectorTerm) *corev1.Pod {
	item := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "apps"},
		Spec:   corev1.PodSpec{NodeSelector: selector},
		Status: corev1.PodStatus{Phase: phase}}
	if len(terms) > 0 {
		item.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}
	}
	return item
}

func poolTerm(operator corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorTerm {
	return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
		{Key: karpenterNodePoolLabel, Operator: operator, Values: values}}}
}

func TestPinnedPods(t *testing.T) {
	by := func(holder, machine string, item *corev1.Pod) *corev1.Pod {
		item.Annotations, item.Spec.NodeName = map[string]string{AnnotationDoNotDisruptBy: holder}, machine
		return item
	}
	machine := func(name, pool string) *corev1.Node {
		return node(name, "azure:///"+name, true, map[string]string{karpenterNodePoolLabel: pool})
	}
	const only = "only-ready-copy"
	target := &Target{Clientset: fake.NewSimpleClientset(
		machine("default-1", "default"), machine("surge-1", "system-surge"), machine("zoorik-1", "zoorik"),
		node("nodepool1-1", "azure:///nodepool1-1", true, nil),
		by(only, "default-1", pod("marked", corev1.PodRunning, nil)),
		by(only, "surge-1", pod("marked-surge", corev1.PodRunning, nil)),
		by(only, "default-1", pod("marked-selector", corev1.PodRunning, map[string]string{karpenterNodePoolLabel: "default"})),
		by(only, "default-1", pod("marked-finished", corev1.PodSucceeded, nil)),
		by(only, "zoorik-1", pod("marked-zoorik", corev1.PodRunning, nil)),
		by(only, "nodepool1-1", pod("marked-elsewhere", corev1.PodRunning, nil)),
		by(only, "", pod("marked-waiting", corev1.PodPending, nil)),
		by("someone", "default-1", pod("other-mark", corev1.PodRunning, nil)),
		pod("free", corev1.PodRunning, nil),
		pod("system-label", corev1.PodRunning, map[string]string{"kubernetes.azure.com/mode": "system"}),
		pod("selector", corev1.PodRunning, map[string]string{karpenterNodePoolLabel: "default"}),
		pod("in-both", corev1.PodRunning, nil, poolTerm(corev1.NodeSelectorOpIn, "default", "system-surge")),
		pod("in-coral", corev1.PodRunning, nil, poolTerm(corev1.NodeSelectorOpIn, "default", "zoorik")),
		pod("not-coral", corev1.PodRunning, nil, poolTerm(corev1.NodeSelectorOpNotIn, "zoorik", "zoorik-system")),
		pod("finished", corev1.PodSucceeded, map[string]string{karpenterNodePoolLabel: "default"}),
	)}
	pinned, err := PinnedPods(context.Background(), target, []string{"default", "system-surge"},
		[]string{"zoorik", "zoorik-system"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"default":      {"apps/in-both", "apps/marked", "apps/marked-selector", "apps/not-coral", "apps/selector"},
		"system-surge": {"apps/in-both", "apps/marked-surge", "apps/not-coral"},
	}
	for pool := range pinned {
		slices.Sort(pinned[pool])
	}
	if !reflect.DeepEqual(pinned, want) {
		t.Fatalf("pinned = %v, want %v", pinned, want)
	}
}
