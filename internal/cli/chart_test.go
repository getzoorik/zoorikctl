package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
	k8stesting "k8s.io/client-go/testing"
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

// applied applies docs to a fake cluster and returns each object the apply sent, by name.
func applied(t *testing.T, docs []setup.Document) map[string]map[string]any {
	t.Helper()
	target := chartTarget()
	target.Mapper.(*meta.DefaultRESTMapper).Add(schema.GroupVersionKind{Version: "v1", Kind: "Namespace"},
		meta.RESTScopeRoot)
	sent := map[string]map[string]any{}
	target.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("patch", "*",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			patch := action.(k8stesting.PatchActionImpl)
			object := map[string]any{}
			if err := json.Unmarshal(patch.Patch, &object); err != nil {
				return true, nil, err
			}
			if len(patch.PatchOptions.DryRun) == 0 {
				sent[patch.Name] = object
			}
			return true, &unstructured.Unstructured{Object: object}, nil
		})
	if _, err := kube.Apply(context.Background(), target, docs, nil); err != nil {
		t.Fatal(err)
	}
	return sent
}

func TestConnectAppliesGuardAsThePilotRendersIt(t *testing.T) {
	rendered := guardSetup()
	docs := make([]setup.Document, 0, len(rendered))
	for _, doc := range rendered {
		docs = append(docs, doc.DeepCopy())
	}
	var printed bytes.Buffer
	kept, guardOn, err := chartSetup(context.Background(), ui.New(&printed), &kube.Target{},
		kube.Occupant{Present: true}, docs, true)
	if err != nil || !guardOn || printed.Len() != 0 {
		t.Fatalf("Guard %v, %v, printed %q", guardOn, err, printed.String())
	}
	sent := applied(t, kept)
	if len(sent) != len(rendered) {
		t.Fatalf("applied %d object(s), want the %d the pilot rendered", len(sent), len(rendered))
	}
	for _, doc := range rendered {
		if !reflect.DeepEqual(sent[doc.GetName()], doc.Object) {
			t.Fatalf("%s/%s was applied as\n%v\nnot as rendered\n%v", doc.GetKind(), doc.GetName(),
				sent[doc.GetName()], doc.Object)
		}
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
	config := "Left to the chart: ConfigMap/zoorik-agent-config in zoorik-agent"
	policy := "Left to the chart: ValidatingAdmissionPolicy/" + guardPodsPolicy
	for name, test := range map[string]struct {
		route        string
		live         []runtime.Object
		token, chart bool
		left, absent []string
	}{
		"Helm, with Guard on and the token's off": {"helm", []runtime.Object{helmConfig, helmPolicy}, false, true,
			[]string{config, policy}, nil},
		"Helm, with Guard off and the token's on": {"helm", []runtime.Object{helmConfig}, true, false,
			[]string{config}, []string{policy}},
		"the EKS add-on, with no Helm metadata": {"eks-addon", []runtime.Object{addonConfig, addonPolicy}, false,
			true, []string{config, policy}, nil},
		"the EKS add-on, with Guard off": {"eks-addon", []runtime.Object{addonConfig}, true, false,
			[]string{config}, []string{policy}},
	} {
		docs := append(guardSetup(), setupDoc("rbac.authorization.k8s.io/v1", "ClusterRole", "",
			"zoorik-agent-new", "", nil))
		var printed bytes.Buffer
		kept, guardOn, err := chartSetup(context.Background(), ui.New(&printed), chartTarget(test.live...),
			kube.Occupant{Present: true, Route: test.route}, docs, test.token)
		if err != nil || guardOn != test.chart {
			t.Fatalf("%s: Guard %v, %v; want %v", name, guardOn, err, test.chart)
		}
		if want := []string{"zoorik-agent-node-manager"}; !reflect.DeepEqual(docNames(kept), want) {
			t.Fatalf("%s: applies %v, want %v", name, docNames(kept), want)
		}
		got := strings.Join(strings.Fields(printed.String()), " ")
		lines := append([]string{"The agent was installed from its chart (" + test.route + "), so connect applies " +
			"only the node-manager grant, which the chart does not ship, and Guard and Threats are as the chart " +
			"installs them"},
			test.left...)
		for _, line := range lines {
			if !strings.Contains(got, line) {
				t.Errorf("%s: %q is not in\n%s", name, line, printed.String())
			}
		}
		for _, line := range append(test.absent, "zoorik-agent-new", "Namespace/zoorik-guard") {
			if strings.Contains(got, line) {
				t.Errorf("%s: %q is in\n%s", name, line, printed.String())
			}
		}
	}
}

func TestConnectNamesTheIdentityTheWayTheRouteTakesIt(t *testing.T) {
	const role, old = "arn:aws:iam::111122223333:role/zoorik-agent-shop", "arn:aws:iam::111122223333:role/old"
	azure := cloud.Binding{Identity: "new-client", Via: cloud.ViaAzureWorkloadIdentity, Annotate: true}
	pods := cloud.Binding{Identity: role, Via: cloud.ViaPodIdentity}
	irsa := cloud.Binding{Identity: role, Via: cloud.ViaIRSA, Annotate: true}
	for name, test := range map[string]struct {
		route, named string
		binding      cloud.Binding
		want         string
	}{
		"Helm, another identity": {"helm", "old-client", azure,
			"Set the chart value serviceAccount.azureClientId=new-client"},
		"Helm, no identity":       {"helm", "", azure, "Set the chart value serviceAccount.azureClientId=new-client"},
		"Helm, the same identity": {"helm", "New-Client", azure, ""},
		"Terraform": {"terraform", "", azure,
			"Set the Terraform module's chart value serviceAccount.azureClientId=new-client"},
		"the AKS app": {"aks-app", "old-client", azure,
			"Pick the managed identity with client id new-client in the AKS app's form"},
		"Helm, EKS Pod Identity beside an IRSA role": {"helm", old, pods,
			"Take eks.amazonaws.com/role-arn out of the chart value serviceAccount.annotations"},
		"the EKS add-on, EKS Pod Identity beside its role": {"eks-addon", old, pods,
			"Clear the add-on's service account role"},
		"the EKS add-on, another IRSA role": {"eks-addon", old, irsa,
			"Set the add-on's service account role to " + role},
		"EKS Pod Identity alone": {"eks-addon", "", pods, ""},
	} {
		var printed bytes.Buffer
		named := chartIdentity(ui.New(&printed), kube.Occupant{Present: true, Route: test.route,
			CloudIdentityClientID: test.named}, test.binding)
		got := strings.Join(strings.Fields(printed.String()), " ")
		if named != (test.want != "") || !strings.Contains(got, test.want) {
			t.Errorf("%s: named %v, printed %q; want %q", name, named, got, test.want)
		}
		if test.want == "" && printed.Len() != 0 {
			t.Errorf("%s: printed %q", name, printed.String())
		}
	}
}

func TestConnectNamesTheChartsOwnFlagsAndClusterResource(t *testing.T) {
	const pin = "/subscriptions/s/resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop"
	occupant := kube.Occupant{Present: true, Route: "helm", CloudIdentityClientID: "client",
		ClusterResourceID: strings.TrimSuffix(pin, "shop") + "old"}
	options := &connectOptions{ClusterResourceID: pin, ClusterResourceGiven: true, WebhookHostNetwork: true,
		CloudIdentity: "11111111-1111-1111-1111-111111111111"}
	var printed bytes.Buffer
	if !chartValues(ui.New(&printed), occupant, options, nil) {
		t.Fatalf("no value to set:\n%s", printed.String())
	}
	got := strings.Join(strings.Fields(printed.String()), " ")
	for _, line := range []string{
		"--cloud-identity-client-id is the chart's identity, which connect leaves to the chart",
		"--webhook-host-network is the chart's value webhook.hostNetwork, which connect leaves to the chart",
		"--cluster-resource-id is the chart's value clusterResourceId, which connect leaves to the chart",
		"Set the chart value serviceAccount.azureClientId=11111111-1111-1111-1111-111111111111",
		"Set the chart value clusterResourceId=" + pin,
	} {
		if !strings.Contains(got, line) {
			t.Errorf("%q is not in\n%s", line, printed.String())
		}
	}
	printed.Reset()
	same := &connectOptions{ClusterResourceID: occupant.ClusterResourceID}
	if chartValues(ui.New(&printed), occupant, same, &cloud.Binding{Identity: "client",
		Via: cloud.ViaAzureWorkloadIdentity}) || printed.Len() != 0 {
		t.Fatalf("named a value the chart already holds:\n%s", printed.String())
	}
}

func TestGrantNodeManagerNamesTheChartsValuesAndPatchesNothing(t *testing.T) {
	occupant := kube.Occupant{Present: true, Route: "aks-app", CloudIdentityClientID: "old-client"}
	var printed bytes.Buffer
	if !chartBinding(ui.New(&printed), occupant, cloud.Binding{Identity: "new-client",
		Via: cloud.ViaAzureWorkloadIdentity, Annotate: true}, "/subscriptions/s/resourceGroups/rg/providers/"+
		"Microsoft.ContainerService/managedClusters/shop") {
		t.Fatalf("no value to set:\n%s", printed.String())
	}
	got := strings.Join(strings.Fields(printed.String()), " ")
	for _, line := range []string{"Pick the managed identity with client id new-client in the AKS app's form",
		"Set the AKS app's setting clusterResourceId=/subscriptions/s/resourceGroups/rg/providers/" +
			"Microsoft.ContainerService/managedClusters/shop"} {
		if !strings.Contains(got, line) {
			t.Errorf("%q is not in\n%s", line, printed.String())
		}
	}
}

// terraformAzure fakes az for an AKS cluster whose agent identity zoorik-agent-shop the Terraform module made, with no
// right in place, and returns the file it writes each command to.
func terraformAzure(t *testing.T) string {
	t.Helper()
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
	return ran
}

// noCloudChange fails the test when a command written to ran created, updated or deleted something.
func noCloudChange(t *testing.T, ran string) {
	t.Helper()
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

func TestGuardNamesTheRegistriesATerraformIdentityLacks(t *testing.T) {
	ran := terraformAzure(t)
	options := guardOptions()
	options.Guard, options.GuardRegistry = true, "patched.azurecr.io"
	var printed bytes.Buffer
	g, err := askGuard(context.Background(), &session{out: ui.New(&printed)}, guardTarget(),
		kube.Identity{Cloud: kube.CloudAzure}, kube.Occupant{Present: true, CloudIdentityClientID: "client"}, options,
		&nodeManager{}, true, false)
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
	noCloudChange(t, ran)
}

func TestConnectHandsNoMachinesOverWhenATerraformIdentityLacksARight(t *testing.T) {
	ran := terraformAzure(t)
	ctx, target := context.Background(), guardTarget()
	var printed bytes.Buffer
	out := ui.New(&printed)
	manager := &nodeManager{grant: planNodeDeletion(ctx, out, target, kube.Identity{Cloud: kube.CloudAzure},
		clusterResourceOf(guardOptions().ClusterResourceID), nil, "client")}
	if err := manager.unread(ctx, out, target, manager.checkGrant(ctx, out)); err != nil {
		t.Fatal(err)
	}
	if manager.answer != "" || manager.grantKept || !manager.unfinished || manager.binding != nil {
		t.Fatalf("manager = %+v\n%s", manager, printed.String())
	}
	got := strings.Join(strings.Fields(printed.String()), " ")
	for _, line := range []string{
		"zoorik-agent-shop was made by Terraform, so zoorikctl changes none of its rights, and it lacks these:",
		`node removal: "Zoorik Node Manager v1" on shop: apply the Terraform module again`,
		"Zoorik does not run the machines yet: the Terraform module's identity zoorik-agent-shop lacks the rights " +
			"listed above",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("%q is not in\n%s", line, printed.String())
		}
	}
	noCloudChange(t, ran)
}

func TestPruneKeepsWhatTheChartOwnsInTheCluster(t *testing.T) {
	ctx := context.Background()
	guardNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: kube.GuardNamespace,
		Labels: map[string]string{kube.PartOfLabelKey: kube.PartOfLabelValue}, Annotations: chartOwned}}
	target := &kube.Target{Clientset: fake.NewSimpleClientset(guardNamespace)}
	var printed bytes.Buffer
	removeLeftBehind(ctx, ui.New(&printed), target, false, "Guard", kube.GuardNamespace, "")
	if _, err := target.Clientset.CoreV1().Namespaces().Get(ctx, kube.GuardNamespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("the chart's %s is gone: %v\n%s", kube.GuardNamespace, err, printed.String())
	}
	if printed.Len() != 0 {
		t.Fatalf("printed %q", printed.String())
	}
}
