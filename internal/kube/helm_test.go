package kube

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/setup"
)

var (
	chartLabels = map[string]string{PartOfLabelKey: PartOfLabelValue, ManagedByLabelKey: helmManager}

	chartAnnotations = map[string]string{HelmReleaseNameAnnotation: "coral", HelmReleaseNamespaceAnnotation: "coral"}

	zoorikLabels = map[string]string{PartOfLabelKey: PartOfLabelValue}
)

func helmTarget(core []runtime.Object, dynamic ...runtime.Object) *Target {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: kindConfigMap}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: rbacGroup, Version: "v1", Kind: kindClusterRole}, meta.RESTScopeRoot)
	mapper.Add(schema.GroupVersionKind{Group: admissionRegistrationGroup, Version: "v1", Kind: validatingPolicyKind},
		meta.RESTScopeRoot)
	lists := map[schema.GroupVersionResource]string{
		policyResources[validatingPolicyKind]:        "ValidatingAdmissionPolicyList",
		policyResources[validatingPolicyBindingKind]: "ValidatingAdmissionPolicyBindingList",
		crdResource: "CustomResourceDefinitionList",
	}
	for _, prunable := range prunableObjects {
		if _, listed := lists[prunable.resource]; !listed {
			lists[prunable.resource] = prunable.kind.Kind + "List"
		}
	}
	return &Target{Clientset: fake.NewSimpleClientset(core...), Mapper: mapper,
		Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists, dynamic...)}
}

func object(apiVersion, kind, namespace, name string, labels,
	annotations map[string]string) *unstructured.Unstructured {
	item := &unstructured.Unstructured{}
	item.SetAPIVersion(apiVersion)
	item.SetKind(kind)
	item.SetNamespace(namespace)
	item.SetName(name)
	item.SetLabels(labels)
	item.SetAnnotations(annotations)
	return item
}

func namesOf(docs []setup.Document) []string {
	names := make([]string, 0, len(docs))
	for _, doc := range docs {
		names = append(names, doc.GetName())
	}
	return names
}

func TestHelmOwnedReadsHelmsLabelOrAnnotation(t *testing.T) {
	for name, test := range map[string]struct {
		labels, annotations map[string]string
		want                bool
	}{
		"labelled by Helm":      {chartLabels, nil, true},
		"annotated by Helm":     {zoorikLabels, chartAnnotations, true},
		"applied by connect":    {zoorikLabels, nil, false},
		"labelled by zoorikctl": {map[string]string{ManagedByLabelKey: FieldManager}, nil, false},
	} {
		if got := HelmOwned(object("v1", kindConfigMap, AgentNamespace, "x", test.labels, test.annotations)); got !=
			test.want {
			t.Errorf("%s: HelmOwned = %v, want %v", name, got, test.want)
		}
	}
}

func TestWithoutHelmOwnedLeavesTheChartsObjectsToHelm(t *testing.T) {
	rbac, admission := rbacGroup+"/v1", admissionRegistrationGroup+"/v1"
	target := helmTarget(nil,
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, chartAnnotations),
		object(rbac, kindClusterRole, "", "zoorik-agent-node-manager", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, chartLabels, nil))
	docs := []setup.Document{
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil),
		object(rbac, kindClusterRole, "", "zoorik-agent-node-manager", zoorikLabels, nil),
		object(rbac, kindClusterRole, "", "zoorik-agent-new", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, zoorikLabels, nil),
		object("example.com/v1", "Widget", "", "widget", nil, nil),
	}
	kept, err := WithoutHelmOwned(context.Background(), target, docs)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"zoorik-agent-node-manager", "zoorik-agent-new", "widget"}; !reflect.DeepEqual(namesOf(kept),
		want) {
		t.Fatalf("kept %v, want %v", namesOf(kept), want)
	}
}

func TestHelmGuardIsTheChartsGuardPodsPolicy(t *testing.T) {
	admission := admissionRegistrationGroup + "/v1"
	for name, test := range map[string]struct {
		objects []runtime.Object
		want    bool
	}{
		"the chart installed Guard": {[]runtime.Object{object(admission, validatingPolicyKind, "", GuardPodsPolicy,
			chartLabels, nil)}, true},
		"connect installed Guard": {[]runtime.Object{object(admission, validatingPolicyKind, "", GuardPodsPolicy,
			zoorikLabels, nil)}, false},
		"no Guard": {nil, false},
	} {
		got, err := HelmGuard(context.Background(), helmTarget(nil, test.objects...))
		if err != nil || got != test.want {
			t.Errorf("%s: HelmGuard = %v, %v; want %v", name, got, err, test.want)
		}
	}
}

func TestPruneLeavesTheChartsObjects(t *testing.T) {
	ctx := context.Background()
	role := func(name string, labels, annotations map[string]string) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels,
			Annotations: annotations}}
	}
	admission := admissionRegistrationGroup + "/v1"
	target := helmTarget([]runtime.Object{
		role("zoorik-agent", zoorikLabels, nil),
		role("zoorik-agent-old", zoorikLabels, nil),
		role("zoorik-agent-guard", zoorikLabels, chartAnnotations),
		role("zoorik-agent-guard-scanning", chartLabels, nil),
	},
		object(admission, validatingPolicyKind, "", "zoorik-agent-release", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", "zoorik-agent-old", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, chartLabels, nil),
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil),
		object("v1", kindConfigMap, AgentNamespace, "zoorik-agent-old", zoorikLabels, nil),
		object("v1", kindConfigMap, GuardNamespace, "zoorik-guard-install", zoorikLabels, chartAnnotations))
	docs := []setup.Document{
		object(rbacGroup+"/v1", kindClusterRole, "", "zoorik-agent", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", "zoorik-agent-release", zoorikLabels, nil),
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil),
	}
	grants, err := StaleGrants(ctx, target, docs)
	if want := []setup.Object{{Kind: kindClusterRole, Name: "zoorik-agent-old"}}; err != nil ||
		!reflect.DeepEqual(grants, want) {
		t.Fatalf("stale grants %v, %v; want %v", grants, err, want)
	}
	policies, err := StaleAdmissionPolicies(ctx, target, docs)
	if want := []setup.Object{{Kind: validatingPolicyKind, Name: "zoorik-agent-old"}}; err != nil ||
		!reflect.DeepEqual(policies, want) {
		t.Fatalf("stale policies %v, %v; want %v", policies, err, want)
	}
	objects, err := StaleObjects(ctx, target, docs)
	want := []setup.Object{{Kind: kindConfigMap, Name: "zoorik-agent-old", Namespace: AgentNamespace}}
	if err != nil || !reflect.DeepEqual(objects, want) {
		t.Fatalf("stale objects %v, %v; want %v", objects, err, want)
	}
}

func TestConnectRemovesNoNamespaceTheChartOwns(t *testing.T) {
	ctx := context.Background()
	namespaces := func(labels, annotations map[string]string) []runtime.Object {
		var both []runtime.Object
		for _, name := range []string{GuardNamespace, LiveMigrationNamespace} {
			both = append(both, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels,
				Annotations: annotations}})
		}
		return both
	}
	for name, test := range map[string]struct {
		namespaces          []runtime.Object
		installed, leftover bool
	}{
		"connect's":              {namespaces(zoorikLabels, nil), true, true},
		"the chart's, labelled":  {namespaces(chartLabels, nil), true, false},
		"the chart's, annotated": {namespaces(zoorikLabels, chartAnnotations), true, false},
		"someone else's":         {namespaces(nil, nil), false, false},
		"none":                   {nil, false, false},
	} {
		target := &Target{Clientset: fake.NewSimpleClientset(test.namespaces...)}
		guard, err := GuardLeftBehind(ctx, target)
		if err != nil || guard != test.leftover {
			t.Errorf("%s: GuardLeftBehind = %v, %v; want %v", name, guard, err, test.leftover)
		}
		daemon, err := LiveMigrationLeftBehind(ctx, target)
		if err != nil || daemon != test.leftover {
			t.Errorf("%s: LiveMigrationLeftBehind = %v, %v; want %v", name, daemon, err, test.leftover)
		}
		if installed, err := GuardInstalled(ctx, target); err != nil || installed != test.installed {
			t.Errorf("%s: GuardInstalled = %v, %v; want %v", name, installed, err, test.installed)
		}
	}
}

func TestInspectOccupantSeesAHelmInstall(t *testing.T) {
	config := func(annotations map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace,
			Annotations: annotations}}
	}
	account := func(labels map[string]string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: AgentServiceAccount,
			Namespace: AgentNamespace, Labels: labels,
			Annotations: map[string]string{AzureWorkloadIdentityClientIDAnnotation: "client"}}}
	}
	for name, test := range map[string]struct {
		objects []runtime.Object
		want    bool
	}{
		"the chart's ConfigMap":       {[]runtime.Object{config(chartAnnotations), account(nil)}, true},
		"the chart's service account": {[]runtime.Object{config(nil), account(chartLabels)}, true},
		"connect's install":           {[]runtime.Object{config(nil), account(zoorikLabels)}, false},
	} {
		occupant, err := InspectOccupant(context.Background(), &Target{Clientset: fake.NewSimpleClientset(
			test.objects...)})
		if err != nil || !occupant.Present || occupant.Helm != test.want || occupant.CloudIdentityClientID != "client" {
			t.Errorf("%s: occupant = %+v, %v; want Helm %v", name, occupant, err, test.want)
		}
	}
}
