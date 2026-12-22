package cli

import (
	"bytes"
	"context"
	"io"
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
