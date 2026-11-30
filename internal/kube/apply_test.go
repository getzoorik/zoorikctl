package kube

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func object(apiVersion, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   map[string]any{"name": name},
	}}
	if namespace != "" {
		o.SetNamespace(namespace)
	}
	if spec != nil {
		o.Object["spec"] = spec
	}
	return o
}

func names(objects []*unstructured.Unstructured) []string {
	out := make([]string, 0, len(objects))
	for _, o := range objects {
		out = append(out, o.GetKind()+"/"+o.GetName())
	}
	return out
}

func TestInDependencyOrder(t *testing.T) {
	const admission = "admissionregistration.k8s.io/v1"
	namespace := object("v1", kindNamespace, "", "zoorik-agent", nil)
	policy := object(admission, kindValidatingAdmissionPolicy, "", "release", map[string]any{
		"paramKind": map[string]any{"apiVersion": "v1", "kind": "ConfigMap"},
	})
	binding := func(paramNamespace string) *unstructured.Unstructured {
		return object(admission, kindValidatingAdmissionPolicyBinding, "", "release-binding", map[string]any{
			"policyName": "release",
			"paramRef":   map[string]any{"name": "params", "namespace": paramNamespace},
		})
	}
	param := func(ns string) *unstructured.Unstructured { return object("v1", "ConfigMap", ns, "params", nil) }
	other := object("v1", "ServiceAccount", "zoorik-agent", "agent", nil)

	tests := []struct {
		name string
		in   []*unstructured.Unstructured
		want []string
	}{
		{
			name: "param moves in front of its binding once its namespace is placed",
			in:   []*unstructured.Unstructured{namespace, policy, binding("zoorik-agent"), other, param("zoorik-agent")},
			want: []string{"Namespace/zoorik-agent", "ValidatingAdmissionPolicy/release", "ConfigMap/params",
				"ValidatingAdmissionPolicyBinding/release-binding", "ServiceAccount/agent"},
		},
		{
			name: "param stays put while its namespace from the install is not placed yet",
			in:   []*unstructured.Unstructured{policy, binding("zoorik-agent"), namespace, param("zoorik-agent")},
			want: []string{"ValidatingAdmissionPolicy/release", "ValidatingAdmissionPolicyBinding/release-binding",
				"Namespace/zoorik-agent", "ConfigMap/params"},
		},
		{
			name: "param in a namespace outside the install moves",
			in:   []*unstructured.Unstructured{policy, binding("elsewhere"), param("elsewhere")},
			want: []string{"ValidatingAdmissionPolicy/release", "ConfigMap/params",
				"ValidatingAdmissionPolicyBinding/release-binding"},
		},
		{
			name: "no binding keeps the order",
			in:   []*unstructured.Unstructured{other, namespace, param("zoorik-agent")},
			want: []string{"ServiceAccount/agent", "Namespace/zoorik-agent", "ConfigMap/params"},
		},
		{
			name: "binding whose param is not in the install keeps the order",
			in:   []*unstructured.Unstructured{policy, binding("zoorik-agent"), other},
			want: []string{"ValidatingAdmissionPolicy/release", "ValidatingAdmissionPolicyBinding/release-binding",
				"ServiceAccount/agent"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := names(inDependencyOrder(tt.in))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("order = %v\nwant    %v", got, tt.want)
			}
			if len(got) != len(tt.in) {
				t.Errorf("got %d objects, want every one of the %d given exactly once", len(got), len(tt.in))
			}
		})
	}
}
