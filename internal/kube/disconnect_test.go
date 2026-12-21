package kube

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

var (
	nodePoolResource  = schema.GroupVersionResource{Group: KarpenterGroup, Version: "v1", Resource: "nodepools"}
	nodeClaimResource = schema.GroupVersionResource{Group: KarpenterGroup, Version: "v1", Resource: "nodeclaims"}
)

func disconnectTarget(core []runtime.Object, dynamic ...runtime.Object) *Target {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{{Group: KarpenterGroup, Version: "v1"}})
	for _, kind := range []string{KindNodePool, KindNodeClaim} {
		mapper.Add(schema.GroupVersionKind{Group: KarpenterGroup, Version: "v1", Kind: kind}, meta.RESTScopeRoot)
	}
	lists := map[schema.GroupVersionResource]string{
		nodePoolResource:                             "NodePoolList",
		nodeClaimResource:                            "NodeClaimList",
		scaledObjectResource:                         "ScaledObjectList",
		vpaResource:                                  "VerticalPodAutoscalerList",
		workloadResources[kindDeployment]:            "DeploymentList",
		workloadResources[kindStatefulSet]:           "StatefulSetList",
		policyResources[validatingPolicyKind]:        "ValidatingAdmissionPolicyList",
		policyResources[validatingPolicyBindingKind]: "ValidatingAdmissionPolicyBindingList",
	}
	return &Target{Clientset: fake.NewSimpleClientset(core...), Mapper: mapper,
		Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, dynamic...)}
}

func coralObject(kind, name string, labels map[string]string) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(KarpenterGroup + "/v1")
	object.SetKind(kind)
	object.SetName(name)
	object.SetLabels(labels)
	return object
}

func TestRecordedPools(t *testing.T) {
	ctx := context.Background()
	target := &Target{Clientset: fake.NewSimpleClientset()}
	if data, found, err := RecordedPools(ctx, target); err != nil || found || data != nil {
		t.Fatalf("no record: %v %v %v", data, found, err)
	}
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerNo, Key: "aks.json", Pools: "{}"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	if data, found, err := RecordedPools(ctx, target); err != nil || !found || data != nil {
		t.Fatalf("a No connect's record: %v %v %v", data, found, err)
	}
	if err := WriteConnectRecord(ctx, target, ConnectRecord{Answer: AnswerYes, Key: "aks.json", Pools: "{}"},
		recordTime); err != nil {
		t.Fatal(err)
	}
	if data, found, err := RecordedPools(ctx, target); err != nil || !found || data["aks.json"] != "{}" {
		t.Fatalf("a Yes connect's record: %v %v %v", data, found, err)
	}
}

func node(name, providerID string, ready bool, labels map[string]string) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:   corev1.NodeSpec{ProviderID: providerID},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}}}
}

func TestReadyNodesAndInstances(t *testing.T) {
	pool := map[string]string{AKSPoolLabel: "nodepool1"}
	target := &Target{Clientset: fake.NewSimpleClientset(
		node("a", "aws:///eu-west-1a/i-0a", true, pool),
		node("b", "aws:///eu-west-1a/i-0b", false, pool),
		node("c", "aws:///eu-west-1b/i-0c", true, nil),
	)}
	ctx := context.Background()
	if ready, err := ReadyNodes(ctx, target, AKSPoolLabel+"=nodepool1"); err != nil || ready != 1 {
		t.Fatalf("ready in nodepool1 = %d, %v", ready, err)
	}
	if ready, err := ReadyInstances(ctx, target, []string{"i-0a", "i-0b", "i-0c"}); err != nil || ready != 2 {
		t.Fatalf("ready instances = %d, %v", ready, err)
	}
}

func TestProgressStallsOnlyWithoutProgress(t *testing.T) {
	progress := &Progress{}
	if progress.Stalled(3) {
		t.Fatal("stalled at the first look")
	}
	progress.since = time.Now().Add(-ProgressStall)
	if !progress.Stalled(3) {
		t.Fatal("not stalled after the stall time with nothing moved")
	}
	if progress.Stalled(2) {
		t.Fatal("stalled although one more thing moved")
	}
}

func nodeManagerGrant() *unstructured.Unstructured {
	policy := &unstructured.Unstructured{}
	policy.SetAPIVersion(admissionRegistrationGroup + "/v1")
	policy.SetKind(validatingPolicyKind)
	policy.SetName("zoorik-agent-node-manager")
	policy.SetLabels(map[string]string{"app.kubernetes.io/part-of": AgentWorkload})
	return policy
}

func TestPoolsStayWhereTheAgentCannotDeleteThem(t *testing.T) {
	key := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: AgentCredentialSecret, Namespace: AgentNamespace},
		Data: map[string][]byte{agentCredentialKey: []byte("key")}}
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace},
		Data: map[string]string{AgentControlPlaneURLKey: "https://zoorik.test"}}
	agent := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: AgentWorkload, Namespace: AgentNamespace}}
	pool := coralObject(KindNodePool, CoralNodePool, nil)
	for _, test := range []struct {
		name   string
		target *Target
		want   string
	}{
		{"no key", disconnectTarget([]runtime.Object{config, agent}, pool, nodeManagerGrant()),
			"the agent's key is not on this cluster"},
		{"no agent", disconnectTarget([]runtime.Object{key, config}, pool, nodeManagerGrant()),
			"the agent is not on this cluster"},
		{"a later connect answered no", disconnectTarget([]runtime.Object{key, config, agent}, pool),
			"the agent no longer has the right to"},
		{"as connected", disconnectTarget([]runtime.Object{key, config, agent}, pool, nodeManagerGrant()), ""},
	} {
		plan, err := PlanRelease(context.Background(), test.target)
		if err != nil {
			t.Fatal(err)
		}
		if got := plan.Undeletable(); got != test.want {
			t.Errorf("%s: %q, want %q", test.name, got, test.want)
		}
	}
}

const (
	gateCopy = `{"namespace":"shop","name":"web-1","uid":"1","copy":{"namespace":"shop","name":"web-1","uid":"1",` +
		`"workloadKind":"Deployment","workloadName":"web","state":"SCALED_UP","replicasBefore":2,"surgeBase":2,` +
		`"scaleTarget":"DEPLOYMENT_SCALE"}}`
	gateWaiting = `{"namespace":"shop","name":"db-0"}`
)

func gateObjects() []runtime.Object {
	pod := func(name string, annotations map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", Annotations: annotations}}
	}
	return []runtime.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: EvictionGate, Namespace: AgentNamespace},
			Data: map[string]string{gateHoldKey: "true", "shop.web-1": gateCopy, "shop.db-0": gateWaiting}},
		pod("ours", map[string]string{AnnotationDoNotDisrupt: "true", AnnotationDoNotDisruptBy: "only-ready-copy"}),
		pod("theirs", map[string]string{AnnotationDoNotDisrupt: "true"}),
	}
}

func surgedDeployment() *unstructured.Unstructured {
	deployment := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": int64(3)}}}
	deployment.SetAPIVersion("apps/v1")
	deployment.SetKind(kindDeployment)
	deployment.SetNamespace("shop")
	deployment.SetName("web")
	return deployment
}

func TestHandBackEndsWhatTheGateHolds(t *testing.T) {
	target := disconnectTarget(gateObjects(), surgedDeployment())
	target.Mapper.(*meta.DefaultRESTMapper).Add(schema.GroupVersionKind{Group: "apps", Version: "v1",
		Kind: kindDeployment}, meta.RESTScopeNamespace)
	ctx := context.Background()
	plan, err := PlanRelease(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	var planned []string
	for _, item := range plan.Items {
		planned = append(planned, item.Step+" "+item.Name)
	}
	if want := []string{releaseStepZoorik + " Zoorik", releaseStepSurge + " web",
		releaseStepPod + " ours"}; !reflect.DeepEqual(planned, want) {
		t.Fatalf("planned %v, want %v", planned, want)
	}
	if err := plan.HandBack(ctx, target, func(ReleaseItem) {}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{gateHoldKey: "true", "shop.db-0": gateWaiting}
	if record, err := gateRecord(ctx, target); err != nil || !reflect.DeepEqual(record, want) {
		t.Errorf("gate record = %v (%v), want %v", record, err, want)
	}
	deployment, err := target.Dynamic.Resource(workloadResources[kindDeployment]).Namespace("shop").Get(ctx, "web",
		metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if replicas, _, _ := unstructured.NestedInt64(deployment.Object, "spec", "replicas"); replicas != 2 {
		t.Errorf("web runs %d replicas, want the 2 it had", replicas)
	}
	for name, want := range map[string]int{"ours": 0, "theirs": 1} {
		pod, err := target.Clientset.CoreV1().Pods("shop").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(pod.Annotations) != want {
			t.Errorf("pod %s keeps %v, want %d annotation(s)", name, pod.Annotations, want)
		}
	}
}

func TestHandBackRemovesTheSpotHandlersMarkOnlyWhereItIs(t *testing.T) {
	kept := map[string]string{"example.com/note": "kept"}
	marked := node("spot", "", true, nil)
	marked.Annotations = map[string]string{AnnotationSpotNotWatched: "2026-12-21T05:13:07Z", "example.com/note": "kept"}
	watched := node("watched", "", true, nil)
	watched.Annotations = map[string]string{"example.com/note": "kept"}
	target := disconnectTarget([]runtime.Object{marked, watched})
	ctx := context.Background()
	plan, err := PlanRelease(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	var handed []ReleaseItem
	if err := plan.HandBack(ctx, target, func(item ReleaseItem) { handed = append(handed, item) }); err != nil {
		t.Fatal(err)
	}
	want := []ReleaseItem{{Step: releaseStepNode, Kind: kindNode, Name: "spot", Detail: "Zoorik's notes removed"}}
	if !reflect.DeepEqual(handed, want) {
		t.Fatalf("handed back %v, want %v", handed, want)
	}
	for _, name := range []string{"spot", "watched"} {
		got, err := target.Clientset.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Annotations, kept) {
			t.Errorf("node %s keeps %v, want %v", name, got.Annotations, kept)
		}
	}
}

func TestPlanReleaseSplitsTheThreeSteps(t *testing.T) {
	stopped := int32(0)
	autoscaler := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "cluster-autoscaler",
		Namespace: "kube-system", Annotations: map[string]string{AnnotationReplicasBeforeKarpenter: "1"}},
		Spec: appsv1.DeploymentSpec{Replicas: &stopped}}
	target := disconnectTarget([]runtime.Object{
		autoscaler,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: AgentWorkload, Namespace: AgentNamespace}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: SpotHandlerWorkload, Namespace: AgentNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: AgentCredentialSecret, Namespace: AgentNamespace},
			Data: map[string][]byte{agentCredentialKey: []byte("key")}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace},
			Data: map[string]string{AgentControlPlaneURLKey: "https://zoorik.test"}},
		&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: EvictionGate}},
		&admissionv1.ValidatingWebhookConfiguration{ObjectMeta: metav1.ObjectMeta{Name: SpotHandlerEvictionCheck}},
	}, coralObject(KindNodePool, CoralNodePool, nil),
		coralObject(KindNodeClaim, "zoorik-abc", map[string]string{LabelNodePool: CoralNodePool}), nodeManagerGrant())
	ctx := context.Background()
	plan, err := PlanRelease(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if reason := plan.Undeletable(); reason != "" {
		t.Fatalf("the agent may delete the pools, but: %s", reason)
	}
	if len(plan.PutBack) != 1 || plan.PutBack[0].Name != "cluster-autoscaler" {
		t.Fatalf("step 1 = %v", plan.PutBack)
	}
	if !reflect.DeepEqual(plan.PoolNames(), []string{CoralNodePool}) || len(plan.Pools) != 1 {
		t.Fatalf("step 2 = %v", plan.Pools)
	}
	var steps []string
	for _, item := range plan.Items {
		steps = append(steps, item.Step)
	}
	if want := []string{releaseStepZoorik, releaseStepAgent, releaseStepSpotHandler, releaseStepSpotHandlerCheck,
		releaseStepGate, releaseStepAdmissionPolicy}; !reflect.DeepEqual(steps, want) {
		t.Fatalf("step 3 = %v, want %v", steps, want)
	}
	if err := plan.RemoveActors(ctx, target, func(ReleaseItem) {}); err != nil {
		t.Fatal(err)
	}
	_, err = target.Clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, EvictionGate,
		metav1.GetOptions{})
	if gone, _ := exists(err); gone {
		t.Fatal("the copy-first gate is still there")
	}
	_, err = target.Clientset.AppsV1().DaemonSets(AgentNamespace).Get(ctx, SpotHandlerWorkload, metav1.GetOptions{})
	if left, _ := exists(err); left {
		t.Fatal("the spot handler still runs")
	}
	_, err = target.Clientset.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx,
		SpotHandlerEvictionCheck, metav1.GetOptions{})
	if left, _ := exists(err); left {
		t.Fatal("the spot handler's eviction check is still there")
	}
}

func TestAwaitPoolsGoneReturnsOnceNothingIsLeft(t *testing.T) {
	target := disconnectTarget(nil)
	plan := &ReleasePlan{pools: []coralPool{{name: CoralNodePool}}}
	stuck, err := plan.AwaitPoolsGone(context.Background(), target, func(string) {
		t.Fatal("waited although the pools are gone")
	})
	if err != nil || stuck != nil {
		t.Fatalf("stuck %v, %v", stuck, err)
	}
}

func TestPoolStuckAlwaysNamesWhatHolds(t *testing.T) {
	target := disconnectTarget(nil)
	ctx := context.Background()
	waiting := poolStuck(ctx, target, []coralPool{{name: CoralNodePool, machines: 1}}, nil, nil, 1)
	if len(waiting) != 1 || !strings.HasPrefix(waiting[0], "Zoorik has not deleted NodePool zoorik yet") {
		t.Fatalf("not deleted: %v", waiting)
	}
	left := poolStuck(ctx, target, nil, nil, []string{CoralNodePool}, 2)
	want := []string{"2 machines of Zoorik's deleted node pools still run: they have not been removed yet"}
	if !reflect.DeepEqual(left, want) {
		t.Fatalf("machines left = %v, want %v", left, want)
	}
}
