package kube

import (
	"context"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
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

	byZoorikctl = []metav1.ManagedFieldsEntry{{Manager: FieldManager, Operation: metav1.ManagedFieldsOperationApply}}

	byEKS = []metav1.ManagedFieldsEntry{{Manager: "eks", Operation: metav1.ManagedFieldsOperationApply}}
)

func chartTarget(core []runtime.Object, dynamic ...runtime.Object) *Target {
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

func object(apiVersion, kind, namespace, name string, labels, annotations map[string]string,
	managers ...metav1.ManagedFieldsEntry) *unstructured.Unstructured {
	item := &unstructured.Unstructured{}
	item.SetAPIVersion(apiVersion)
	item.SetKind(kind)
	item.SetNamespace(namespace)
	item.SetName(name)
	item.SetLabels(labels)
	item.SetAnnotations(annotations)
	item.SetManagedFields(managers)
	return item
}

func namesOf(docs []setup.Document) []string {
	names := make([]string, 0, len(docs))
	for _, doc := range docs {
		names = append(names, doc.GetName())
	}
	return names
}

func TestChartOwnsWhatCarriesHelmsMetadataOrWhatZoorikctlNeverApplied(t *testing.T) {
	for name, test := range map[string]struct {
		labels, annotations  map[string]string
		managers             []metav1.ManagedFieldsEntry
		onZoorikctl, onChart bool
	}{
		"labelled by Helm":             {chartLabels, nil, byZoorikctl, true, true},
		"annotated by Helm":            {zoorikLabels, chartAnnotations, nil, true, true},
		"applied by EKS for an add-on": {zoorikLabels, nil, byEKS, false, true},
		"applied by zoorikctl":         {zoorikLabels, nil, byZoorikctl, false, false},
		"labelled managed-by zoorikctl": {map[string]string{ManagedByLabelKey: FieldManager}, nil, byZoorikctl,
			false, false},
	} {
		item := object("v1", kindConfigMap, AgentNamespace, "x", test.labels, test.annotations, test.managers...)
		if got := ChartOwns(item, false); got != test.onZoorikctl {
			t.Errorf("%s, on zoorikctl's install: ChartOwns = %v, want %v", name, got, test.onZoorikctl)
		}
		if got := ChartOwns(item, true); got != test.onChart {
			t.Errorf("%s, on the chart's install: ChartOwns = %v, want %v", name, got, test.onChart)
		}
	}
}

func TestWithoutChartOwnedLeavesTheChartsObjectsToIt(t *testing.T) {
	rbac, admission := rbacGroup+"/v1", admissionRegistrationGroup+"/v1"
	target := chartTarget(nil,
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, chartAnnotations, byZoorikctl...),
		object("v1", kindConfigMap, AgentNamespace, "zoorik-agent-env", zoorikLabels, nil, byEKS...),
		object(rbac, kindClusterRole, "", "zoorik-agent-node-manager", zoorikLabels, nil, byZoorikctl...),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, chartLabels, nil))
	docs := []setup.Document{
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil),
		object("v1", kindConfigMap, AgentNamespace, "zoorik-agent-env", zoorikLabels, nil),
		object(rbac, kindClusterRole, "", "zoorik-agent-node-manager", zoorikLabels, nil),
		object(rbac, kindClusterRole, "", "zoorik-agent-new", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, zoorikLabels, nil),
		object("example.com/v1", "Widget", "", "widget", nil, nil),
	}
	kept, err := WithoutChartOwned(context.Background(), target, docs)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"zoorik-agent-node-manager", "zoorik-agent-new", "widget"}; !reflect.DeepEqual(namesOf(kept),
		want) {
		t.Fatalf("kept %v, want %v", namesOf(kept), want)
	}
}

func TestChartGuardIsTheChartsGuardPodsPolicy(t *testing.T) {
	admission := admissionRegistrationGroup + "/v1"
	policy := func(labels map[string]string, managers ...metav1.ManagedFieldsEntry) []runtime.Object {
		return []runtime.Object{object(admission, validatingPolicyKind, "", GuardPodsPolicy, labels, nil, managers...)}
	}
	for name, test := range map[string]struct {
		objects []runtime.Object
		want    bool
	}{
		"Helm installed Guard":           {policy(chartLabels), true},
		"the EKS add-on installed Guard": {policy(zoorikLabels, byEKS...), true},
		"zoorikctl installed Guard":      {policy(zoorikLabels, byZoorikctl...), false},
		"no Guard":                       {nil, false},
	} {
		got, err := ChartGuard(context.Background(), chartTarget(nil, test.objects...))
		if err != nil || got != test.want {
			t.Errorf("%s: ChartGuard = %v, %v; want %v", name, got, err, test.want)
		}
	}
}

func TestPruneLeavesTheChartsObjects(t *testing.T) {
	ctx := context.Background()
	role := func(name string, labels, annotations map[string]string,
		managers ...metav1.ManagedFieldsEntry) *rbacv1.ClusterRole {
		return &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels,
			Annotations: annotations, ManagedFields: managers}}
	}
	admission := admissionRegistrationGroup + "/v1"
	target := chartTarget([]runtime.Object{
		role("zoorik-agent", zoorikLabels, nil, byZoorikctl...),
		role("zoorik-agent-old", zoorikLabels, nil, byZoorikctl...),
		role("zoorik-agent-guard", zoorikLabels, chartAnnotations),
		role("zoorik-agent-guard-scanning", chartLabels, nil),
		role("zoorik-agent-addon", zoorikLabels, nil, byEKS...),
	},
		object(admission, validatingPolicyKind, "", "zoorik-agent-release", zoorikLabels, nil, byZoorikctl...),
		object(admission, validatingPolicyKind, "", "zoorik-agent-old", zoorikLabels, nil, byZoorikctl...),
		object(admission, validatingPolicyKind, "", GuardPodsPolicy, chartLabels, nil),
		object(admission, validatingPolicyKind, "", "zoorik-agent-addon", zoorikLabels, nil, byEKS...),
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil, byZoorikctl...),
		object("v1", kindConfigMap, AgentNamespace, "zoorik-agent-old", zoorikLabels, nil, byZoorikctl...),
		object("v1", kindConfigMap, GuardNamespace, "zoorik-guard-install", zoorikLabels, chartAnnotations),
		object("v1", kindConfigMap, AgentNamespace, "zoorik-agent-addon", zoorikLabels, nil, byEKS...))
	docs := []setup.Document{
		object(rbacGroup+"/v1", kindClusterRole, "", "zoorik-agent", zoorikLabels, nil),
		object(admission, validatingPolicyKind, "", "zoorik-agent-release", zoorikLabels, nil),
		object("v1", kindConfigMap, AgentNamespace, AgentConfigMap, zoorikLabels, nil),
	}
	for _, test := range []struct {
		install string
		chart   bool
		addon   []setup.Object
	}{
		{"zoorikctl's install", false, nil},
		{"the chart's install", true, nil},
	} {
		addon := func(kind, namespace string) []setup.Object {
			if test.chart {
				return nil
			}
			return []setup.Object{{Kind: kind, Name: "zoorik-agent-addon", Namespace: namespace}}
		}
		grants, err := StaleGrants(ctx, target, docs, test.chart)
		if want := append([]setup.Object{{Kind: kindClusterRole, Name: "zoorik-agent-old"}},
			addon(kindClusterRole, "")...); err != nil || !sameObjects(grants, want) {
			t.Errorf("%s: stale grants %v, %v; want %v", test.install, grants, err, want)
		}
		policies, err := StaleAdmissionPolicies(ctx, target, docs, test.chart)
		if want := append(addon(validatingPolicyKind, ""), setup.Object{Kind: validatingPolicyKind,
			Name: "zoorik-agent-old"}); err != nil || !sameObjects(policies, want) {
			t.Errorf("%s: stale policies %v, %v; want %v", test.install, policies, err, want)
		}
		objects, err := StaleObjects(ctx, target, docs, test.chart)
		want := append(addon(kindConfigMap, AgentNamespace), setup.Object{Kind: kindConfigMap,
			Name: "zoorik-agent-old", Namespace: AgentNamespace})
		if err != nil || !sameObjects(objects, want) {
			t.Errorf("%s: stale objects %v, %v; want %v", test.install, objects, err, want)
		}
	}
}

func sameObjects(got, want []setup.Object) bool {
	seen := map[setup.Object]int{}
	for _, object := range got {
		seen[object]++
	}
	for _, object := range want {
		seen[object]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}

func TestConnectRemovesNoNamespaceTheChartOwns(t *testing.T) {
	ctx := context.Background()
	namespaces := func(labels, annotations map[string]string, managers ...metav1.ManagedFieldsEntry) []runtime.Object {
		var both []runtime.Object
		for _, name := range []string{GuardNamespace, LiveMigrationNamespace} {
			both = append(both, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels,
				Annotations: annotations, ManagedFields: managers}})
		}
		return both
	}
	for name, test := range map[string]struct {
		namespaces          []runtime.Object
		chart               bool
		installed, leftover bool
	}{
		"connect's":                       {namespaces(zoorikLabels, nil, byZoorikctl...), false, true, true},
		"connect's, on the chart's agent": {namespaces(zoorikLabels, nil, byZoorikctl...), true, true, true},
		"the chart's, labelled":           {namespaces(chartLabels, nil), false, true, false},
		"the chart's, annotated":          {namespaces(zoorikLabels, chartAnnotations), false, true, false},
		"the EKS add-on's":                {namespaces(zoorikLabels, nil, byEKS...), true, true, false},
		"someone else's":                  {namespaces(nil, nil), false, false, false},
		"none":                            {nil, false, false, false},
	} {
		target := &Target{Clientset: fake.NewSimpleClientset(test.namespaces...)}
		guard, err := GuardLeftBehind(ctx, target, test.chart)
		if err != nil || guard != test.leftover {
			t.Errorf("%s: GuardLeftBehind = %v, %v; want %v", name, guard, err, test.leftover)
		}
		daemon, err := LiveMigrationLeftBehind(ctx, target, test.chart)
		if err != nil || daemon != test.leftover {
			t.Errorf("%s: LiveMigrationLeftBehind = %v, %v; want %v", name, daemon, err, test.leftover)
		}
		if installed, err := GuardInstalled(ctx, target); err != nil || installed != test.installed {
			t.Errorf("%s: GuardInstalled = %v, %v; want %v", name, installed, err, test.installed)
		}
	}
}

func TestInspectOccupantNamesTheChartRoute(t *testing.T) {
	config := func(annotations map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: AgentConfigMap, Namespace: AgentNamespace,
			Annotations: annotations}}
	}
	account := func(labels map[string]string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: AgentServiceAccount,
			Namespace: AgentNamespace, Labels: labels,
			Annotations: map[string]string{AzureWorkloadIdentityClientIDAnnotation: "client"}}}
	}
	agent := func(container string, env ...corev1.EnvVar) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: AgentWorkload, Namespace: AgentNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: container, Env: env}}}}}}
	}
	installedBy := func(route string) corev1.EnvVar { return corev1.EnvVar{Name: installedByEnv, Value: route} }
	plain := func(objects ...runtime.Object) []runtime.Object {
		return append([]runtime.Object{config(nil), account(nil)}, objects...)
	}
	for name, test := range map[string]struct {
		objects []runtime.Object
		route   string
	}{
		"the chart's ConfigMap": {[]runtime.Object{config(chartAnnotations), account(nil), agent("agent")},
			"helm"},
		"the chart's service account": {[]runtime.Object{config(nil), account(chartLabels)}, "helm"},
		"the EKS add-on, no Helm metadata": {plain(agent("agent", corev1.EnvVar{Name: "CORAL_POD_NAME"},
			installedBy("eks-addon"))), "eks-addon"},
		"the AKS app": {plain(agent("agent", installedBy("aks-app"))), "aks-app"},
		"Terraform with Helm": {[]runtime.Object{config(chartAnnotations), account(nil),
			agent("agent", installedBy("terraform"))}, "terraform"},
		"a route on another container": {plain(agent("webhook", installedBy("helm"))), ""},
		"zoorikctl's route":            {plain(agent("agent", installedBy("zoorikctl"))), ""},
		"connect's install":            {[]runtime.Object{config(nil), account(zoorikLabels), agent("agent")}, ""},
	} {
		occupant, err := InspectOccupant(context.Background(), &Target{Clientset: fake.NewSimpleClientset(
			test.objects...)})
		if err != nil || !occupant.Present || occupant.Route != test.route || occupant.Chart() != (test.route != "") ||
			occupant.CloudIdentityClientID != "client" {
			t.Errorf("%s: occupant = %+v, %v; want route %q", name, occupant, err, test.route)
		}
	}
}
