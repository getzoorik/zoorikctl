package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/ui"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

const guardPodsPolicy = "zoorik-agent-guard-pods"

var (
	chartOwned = map[string]string{kube.HelmReleaseNameAnnotation: "coral"}

	policyResource = schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1",
		Resource: "validatingadmissionpolicies"}
)

func setupDoc(apiVersion, kind, namespace, name, grant string, annotations map[string]string) setup.Document {
	doc := &unstructured.Unstructured{}
	doc.SetAPIVersion(apiVersion)
	doc.SetKind(kind)
	doc.SetNamespace(namespace)
	doc.SetName(name)
	labels := map[string]string{kube.PartOfLabelKey: kube.PartOfLabelValue}
	if grant != "" {
		labels[kube.GrantLabel] = grant
	}
	doc.SetLabels(labels)
	doc.SetAnnotations(annotations)
	return doc
}

// guardSetup is a setup the pilot renders for a token with Guard on: zoorik-guard at the privileged level, Patch's
// parts and the scan lock, beside the agent's ConfigMap and the machines' grant.
func guardSetup() []setup.Document {
	namespace := setupDoc("v1", "Namespace", "", kube.GuardNamespace, kube.GuardScanningGrant, nil)
	namespace.SetLabels(map[string]string{kube.GrantLabel: kube.GuardScanningGrant,
		kube.PodSecurityEnforceLabel: kube.PodSecurityPrivileged})
	config := setupDoc("v1", "ConfigMap", kube.AgentNamespace, kube.AgentConfigMap, "", nil)
	config.Object["data"] = map[string]any{kube.AgentClusterNameKey: "shop"}
	return []setup.Document{
		namespace,
		setupDoc("admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", "", guardPodsPolicy,
			kube.GuardScanningGrant, nil),
		setupDoc("rbac.authorization.k8s.io/v1", "ClusterRole", "", "zoorik-agent-guard", kube.GuardGrant, nil),
		config,
		setupDoc("rbac.authorization.k8s.io/v1", "ClusterRole", "", "zoorik-agent-node-manager",
			kube.NodeManagerGrant, nil),
	}
}

func chartTarget(live ...runtime.Object) *kube.Target {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"},
		meta.RESTScopeRoot)
	mapper.Add(schema.GroupVersionKind{Group: policyResource.Group, Version: "v1", Kind: "ValidatingAdmissionPolicy"},
		meta.RESTScopeRoot)
	return &kube.Target{Clientset: fake.NewSimpleClientset(), Mapper: mapper,
		Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{policyResource: "ValidatingAdmissionPolicyList"}, live...)}
}

func docNames(docs []setup.Document) []string {
	names := make([]string, 0, len(docs))
	for _, doc := range docs {
		names = append(names, doc.GetName())
	}
	return names
}

func TestConnectAppliesGuardAsThePilotRendersIt(t *testing.T) {
	rendered := guardSetup()
	docs := make([]setup.Document, 0, len(rendered))
	for _, doc := range rendered {
		docs = append(docs, doc.DeepCopy())
	}
	var printed bytes.Buffer
	for _, guard := range []bool{true, false} {
		kept, guardOn, err := chartSetup(context.Background(), ui.New(&printed), &kube.Target{},
			kube.Occupant{Present: true}, docs, guard)
		if err != nil || guardOn != guard {
			t.Fatalf("token Guard %v: Guard %v, %v", guard, guardOn, err)
		}
		if !reflect.DeepEqual(kept, rendered) {
			t.Fatalf("token Guard %v: the setup changed:\n%v\nwant\n%v", guard, kept, rendered)
		}
	}
	if printed.Len() != 0 {
		t.Fatalf("printed %q", printed.String())
	}
}

func TestConnectLeavesTheChartsObjectsAndGuardToTheChart(t *testing.T) {
	helmConfig := setupDoc("v1", "ConfigMap", kube.AgentNamespace, kube.AgentConfigMap, "", chartOwned)
	helmPolicy := setupDoc(policyResource.Group+"/v1", "ValidatingAdmissionPolicy", "", guardPodsPolicy,
		kube.GuardScanningGrant, chartOwned)
	byEKS := []metav1.ManagedFieldsEntry{{Manager: "eks", Operation: metav1.ManagedFieldsOperationApply}}
	addonConfig := setupDoc("v1", "ConfigMap", kube.AgentNamespace, kube.AgentConfigMap, "", nil)
	addonConfig.SetManagedFields(byEKS)
	addonPolicy := setupDoc(policyResource.Group+"/v1", "ValidatingAdmissionPolicy", "", guardPodsPolicy,
		kube.GuardScanningGrant, nil)
	addonPolicy.SetManagedFields(byEKS)
	for name, test := range map[string]struct {
		route        string
		live         []runtime.Object
		token, chart bool
	}{
		"Helm, with Guard on and the token's off": {"helm", []runtime.Object{helmConfig, helmPolicy}, false, true},
		"Helm, with Guard off and the token's on": {"helm", []runtime.Object{helmConfig}, true, false},
		"the EKS add-on, with no Helm metadata": {"eks-addon", []runtime.Object{addonConfig, addonPolicy}, false,
			true},
		"the EKS add-on, with Guard off": {"eks-addon", []runtime.Object{addonConfig}, true, false},
	} {
		var printed bytes.Buffer
		kept, guardOn, err := chartSetup(context.Background(), ui.New(&printed), chartTarget(test.live...),
			kube.Occupant{Present: true, Route: test.route}, guardSetup(), test.token)
		if err != nil || guardOn != test.chart {
			t.Fatalf("%s: Guard %v, %v; want %v", name, guardOn, err, test.chart)
		}
		if want := []string{"zoorik-agent-node-manager"}; !reflect.DeepEqual(docNames(kept), want) {
			t.Fatalf("%s: applies %v, want %v", name, docNames(kept), want)
		}
		line := "The agent was installed from its chart (" + test.route + "), so connect applies none of the " +
			"objects the chart owns, and Guard is as the chart installs it"
		if !strings.Contains(strings.Join(strings.Fields(printed.String()), " "), line) {
			t.Fatalf("%s: %q is not in\n%s", name, line, printed.String())
		}
	}
}

func TestConnectNamesTheChartValueForTheAgentsIdentity(t *testing.T) {
	for name, test := range map[string]struct {
		named   string
		binding cloud.Binding
		want    string
	}{
		"AKS, another identity": {"old-client", cloud.Binding{Identity: "new-client",
			Via: cloud.ViaAzureWorkloadIdentity, Annotate: true}, "serviceAccount.azureClientId=new-client"},
		"AKS, no identity": {"", cloud.Binding{Identity: "new-client", Via: cloud.ViaAzureWorkloadIdentity,
			Annotate: true}, "serviceAccount.azureClientId=new-client"},
		"AKS, the same identity": {"New-Client", cloud.Binding{Identity: "new-client",
			Via: cloud.ViaAzureWorkloadIdentity, Annotate: true}, ""},
		"EKS Pod Identity beside an IRSA role": {"arn:aws:iam::111122223333:role/old", cloud.Binding{
			Identity: "arn:aws:iam::111122223333:role/zoorik-agent-shop", Via: cloud.ViaPodIdentity},
			kube.EKSRoleARNAnnotation},
		"EKS Pod Identity alone": {"", cloud.Binding{Identity: "arn:aws:iam::111122223333:role/zoorik-agent-shop",
			Via: cloud.ViaPodIdentity}, ""},
	} {
		var printed bytes.Buffer
		named := chartIdentity(ui.New(&printed), kube.Occupant{Present: true, Route: "helm",
			CloudIdentityClientID: test.named}, test.binding)
		if named != (test.want != "") || !strings.Contains(printed.String(), test.want) {
			t.Errorf("%s: named %v, printed %q; want %q", name, named, printed.String(), test.want)
		}
		if test.want == "" && printed.Len() != 0 {
			t.Errorf("%s: printed %q", name, printed.String())
		}
	}
}

func TestGuardNamesTheRegistriesATerraformIdentityLacks(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	cluster := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/" +
		"Microsoft.ContainerService/managedClusters/shop"
	registry := "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/rg/providers/" +
		"Microsoft.ContainerRegistry/registries/"
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(`#!/bin/sh
echo "$*" >> `+ran+`
case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity list"*) echo '[{"id":"x/zoorik-agent-shop","name":"zoorik-agent-shop","resourceGroup":"rg",
"clientId":"client","principalId":"agent","tags":{"zoorik-cluster":"`+cluster+`","zoorik-created-by":"terraform"}}]' ;;
"identity federated-credential list"*) echo '[{"name":"zoorik-agent","issuer":"https://issuer/",
"subject":"system:serviceaccount:zoorik-agent:zoorik-agent"}]' ;;
"identity show"*) echo '{"principalId":"agent","clientId":"client"}' ;;
"acr list"*) echo '[{"id":"`+registry+`apps","loginServer":"apps.azurecr.io"},
{"id":"`+registry+`patched","loginServer":"patched.azurecr.io"}]' ;;
*) echo '[]' ;;
esac`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	options := guardOptions()
	options.Guard, options.GuardRegistry = true, "patched.azurecr.io"
	var printed bytes.Buffer
	g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{Present: true, CloudIdentityClientID: "client"}, options,
		&nodeManager{}, true)
	if err != nil || !g.unfinished || g.binding == nil || g.binding.Identity != "client" {
		t.Fatalf("unfinished %v, binding %+v, %v\n%s", g.unfinished, g.binding, err, printed.String())
	}
	got := strings.Join(strings.Fields(printed.String()), " ")
	for _, line := range []string{
		"zoorik-agent-shop was made by Terraform, so zoorikctl changes none of its rights, and it lacks these:",
		`cluster read: "Zoorik Cluster Reader v1" on shop: apply the Terraform module again`,
		"read on apps.azurecr.io: add the registry to the Terraform module's app_registries",
		"push to patched.azurecr.io: set the Terraform module's guard_registry to the registry",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("%q is not in\n%s", line, printed.String())
		}
	}
	commands, err := os.ReadFile(ran)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{" create ", " update ", " delete "} {
		if strings.Contains(string(commands), change) {
			t.Fatalf("connect changed the module's identity:\n%s", commands)
		}
	}
}

func TestPruneKeepsWhatTheChartOwnsInTheCluster(t *testing.T) {
	ctx := context.Background()
	guardNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: kube.GuardNamespace,
		Labels: map[string]string{kube.PartOfLabelKey: kube.PartOfLabelValue}, Annotations: chartOwned}}
	target := &kube.Target{Clientset: fake.NewSimpleClientset(guardNamespace)}
	var printed bytes.Buffer
	removeStaleGuard(ctx, ui.New(&printed), target, false)
	if _, err := target.Clientset.CoreV1().Namespaces().Get(ctx, kube.GuardNamespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("the chart's %s is gone: %v\n%s", kube.GuardNamespace, err, printed.String())
	}
	if printed.Len() != 0 {
		t.Fatalf("printed %q", printed.String())
	}
}
