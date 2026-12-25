package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

func TestConnectAuditWorkspaceIsAWorkspaceResourceID(t *testing.T) {
	id := "/subscriptions/s/resourceGroups/logs/providers/Microsoft.OperationalInsights/workspaces/team-logs"
	options, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--audit-workspace= " + id + " "},
		io.Discard, io.Discard)
	if err != nil || options.AuditWorkspace != id {
		t.Fatalf("options = %+v, %v", options, err)
	}
	for _, bad := range []string{"team-logs", "/subscriptions/s/resourceGroups/logs/providers/Microsoft.Storage/" +
		"storageAccounts/team"} {
		if _, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--audit-workspace=" + bad},
			io.Discard, io.Discard); err == nil {
			t.Fatalf("--audit-workspace=%q was accepted", bad)
		}
	}
}

func TestAuditOnAClusterOfNoCloudReadsOff(t *testing.T) {
	var printed bytes.Buffer
	s := &session{out: ui.New(&printed)}
	a, err := askAudit(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudLocal},
		kube.Occupant{}, &connectOptions{}, &nodeManager{}, &guardGrant{}, true)
	if err != nil || a.line != kube.AuditLogsOff || a.unfinished {
		t.Fatalf("audit = %+v, %v", a, err)
	}
	if !strings.Contains(printed.String(), "Audit logs are off, so Guard sees only the changes it can watch") {
		t.Fatalf("printed %q", printed.String())
	}
}

func TestAuditWithYourOwnIdentityIsLeftOut(t *testing.T) {
	s := &session{out: ui.New(io.Discard)}
	a, err := askAudit(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudAWS},
		kube.Occupant{}, &connectOptions{CloudIdentity: "arn:aws:iam::111122223333:role/mine"}, &nodeManager{},
		&guardGrant{}, true)
	if err != nil || a.line != "" || !a.unfinished {
		t.Fatalf("audit = %+v, %v", a, err)
	}
}

func TestTheAuditLineGoesInTheAgentConfigAndLeavesWithThreats(t *testing.T) {
	docs := (&auditGrant{line: "cloudwatch:/aws/eks/shop/cluster"}).setup(containmentDocs())
	if value, _, _ := unstructured.NestedString(docs[0].Object, "data", kube.AgentAuditLogsKey); value !=
		"cloudwatch:/aws/eks/shop/cluster" {
		t.Fatalf("guardAuditLogs = %q", value)
	}
	occupant := kube.Occupant{Present: true, AuditLogs: "cloudwatch:/aws/eks/shop/cluster"}
	s := &session{out: ui.New(io.Discard)}
	off, err := askAudit(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudLocal},
		occupant, &connectOptions{}, &nodeManager{}, &guardGrant{}, false)
	if err != nil || off.line != "" {
		t.Fatalf("audit with Threats off = %+v, %v", off, err)
	}
	target := &kube.Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: kube.AgentConfigMap, Namespace: kube.AgentNamespace},
		Data:       map[string]string{kube.AgentAuditLogsKey: occupant.AuditLogs, "clusterName": "shop"}})}
	if err := off.remove(context.Background(), target, occupant); err != nil {
		t.Fatal(err)
	}
	config, err := target.Clientset.CoreV1().ConfigMaps(kube.AgentNamespace).Get(context.Background(),
		kube.AgentConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := config.Data[kube.AgentAuditLogsKey]; kept || config.Data["clusterName"] != "shop" {
		t.Fatalf("data = %v", config.Data)
	}
}

func fakeAuditAz(t *testing.T, settings string) string {
	t.Helper()
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "az"), []byte(`#!/bin/sh
echo "$*" >> `+ran+`
case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,"issuerUrl":"https://issuer/"},
"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity list"*) echo '[{"id":"x/zoorik-agent-shop","name":"zoorik-agent-shop","resourceGroup":"rg",
"clientId":"client","principalId":"agent","tags":{"zoorik-cluster":"`+guardOptions().ClusterResourceID+`"}}]' ;;
"identity federated-credential list"*) echo '[{"name":"zoorik-agent","issuer":"https://issuer/",
"subject":"system:serviceaccount:zoorik-agent:zoorik-agent"}]' ;;
"identity show"*) echo '{"principalId":"agent","clientId":"client"}' ;;
"monitor diagnostic-settings list"*) echo '`+settings+`' ;;
"monitor log-analytics workspace show"*) echo '{"name":"team-logs","customerId":"team-logs-id"}' ;;
"role assignment create"*) echo "ERROR: (AuthorizationFailed) The client may not perform roleAssignments/write" >&2
exit 1 ;;
*"role assignment list"*"--role 3b03c2da-16b3-4a49-8834-0f8130efdd3b --all"*) [ -f `+ran+`.gone ] && echo '[]' ||
echo '[{"id":"as-logs","scope":"/w","description":"Zoorik Guard for `+guardOptions().ClusterResourceID+`"}]' ;;
"role assignment delete"*) touch `+ran+`.gone ;;
*) echo '[]' ;;
esac`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return ran
}

func ranRemoval(t *testing.T, ran string) bool {
	t.Helper()
	commands, err := os.ReadFile(ran)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(commands), "role assignment delete --subscription "+
		"00000000-0000-0000-0000-000000000000 --ids as-logs")
}

func TestAuditOffRemovesTheReadOfAnInstallWithoutTheLine(t *testing.T) {
	ran := fakeAuditAz(t, "[]")
	s := &session{out: ui.New(io.Discard)}
	a, err := askAudit(context.Background(), s, guardTarget(), kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{Present: true}, guardOptions(), &nodeManager{}, &guardGrant{}, false)
	if err != nil || a.line != "" || !ranRemoval(t, ran) {
		t.Fatalf("audit = %+v, %v, removed %v", a, err, ranRemoval(t, ran))
	}
}

func TestAuditOnWithoutAuditLogsRemovesTheEarlierRead(t *testing.T) {
	ran := fakeAuditAz(t, "[]")
	s := &session{out: ui.New(io.Discard)}
	a, err := askAudit(context.Background(), s, guardTarget(), kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{Present: true, AuditLogs: "loganalytics:w:AKSAudit:all"}, guardOptions(), &nodeManager{},
		&guardGrant{}, true)
	if err != nil || a.line != kube.AuditLogsOff || !ranRemoval(t, ran) {
		t.Fatalf("audit = %+v, %v, removed %v", a, err, ranRemoval(t, ran))
	}
}

func TestARefusedAuditReadLeavesTheLineOutAndTheConnectGoesOn(t *testing.T) {
	ran := fakeAuditAz(t, `[{"workspaceId":"/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/`+
		`logs/providers/Microsoft.OperationalInsights/workspaces/team-logs","logs":[{"category":"kube-audit",`+
		`"enabled":true}]}]`)
	var printed bytes.Buffer
	s := &session{out: ui.New(&printed)}
	a, err := askAudit(context.Background(), s, guardTarget(), kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{Present: true, CloudIdentityClientID: "client"}, guardOptions(), &nodeManager{},
		&guardGrant{}, true)
	commands, _ := os.ReadFile(ran)
	if err != nil || a.line != "" || !a.unfinished || !strings.Contains(string(commands), "role assignment create") {
		t.Fatalf("audit = %+v, %v\n%s\n%s", a, err, printed.String(), commands)
	}
	got := strings.Join(strings.Fields(printed.String()), " ")
	if !strings.Contains(got, "Guard can't read the audit logs yet") ||
		!strings.Contains(got, "The install goes ahead, and Guard sees only the changes it can watch") {
		t.Fatalf("printed %q", printed.String())
	}
}
