package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

func TestConnectSnapshotStorageIsAStorageAccountOrBucketName(t *testing.T) {
	options, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--snapshot-storage= acme-guard-snapshots "},
		io.Discard, io.Discard)
	if err != nil || options.SnapshotStorage != "acme-guard-snapshots" {
		t.Fatalf("options = %+v, %v", options, err)
	}
	for _, name := range []string{"Acme", "ab", "-acme", "acme_guard", "acme.guard"} {
		if _, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--snapshot-storage=" + name},
			io.Discard, io.Discard); err == nil {
			t.Fatalf("--snapshot-storage=%q was accepted", name)
		}
	}
}

func TestConnectHelpSaysTheBucketAbortsAnUnfinishedUploadAfterOneDay(t *testing.T) {
	var help bytes.Buffer
	printUsage(&help)
	words := strings.Join(strings.Fields(help.String()), " ")
	if !strings.Contains(words, "its lifecycle rule zoorik-snapshots (expire after 30 days, and abort an unfinished "+
		"upload after 1 day)") {
		t.Fatalf("the connect help does not name the bucket's 1-day abort of an unfinished upload: %s", words)
	}
}

func TestConnectHelpSaysTheStorageRefusesToReplaceASnapshotAndTheAgentReadsAPodsLogs(t *testing.T) {
	var help bytes.Buffer
	printUsage(&help)
	words := strings.Join(strings.Fields(help.String()), " ")
	for _, said := range []string{"read a pod's logs for its snapshot",
		"an unlocked 30-day retention policy that refuses to replace or delete a snapshot but lets its append " +
			"blobs grow, each kept 30 days after its last append (a policy already there keeps its period)",
		"the bucket policy statement ZoorikSnapshotsCreateOnly that refuses anyone a write under snapshots/ " +
			"without If-None-Match"} {
		if !strings.Contains(words, said) {
			t.Fatalf("the connect help does not say %q: %s", said, words)
		}
	}
}

func TestContainmentOnAClusterOfNoCloudSetsNoStorage(t *testing.T) {
	var printed bytes.Buffer
	s := &session{out: ui.New(&printed)}
	c, err := askContainment(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudLocal},
		kube.Occupant{}, &connectOptions{}, &nodeManager{}, &guardGrant{}, true)
	if err != nil || c.storage != "" || c.off || c.unfinished {
		t.Fatalf("containment = %+v, %v", c, err)
	}
	if !strings.Contains(printed.String(), "Containment needs an AKS or EKS cluster") {
		t.Fatalf("printed %q", printed.String())
	}
}

func TestContainmentWithYourOwnIdentityIsLeftOut(t *testing.T) {
	var printed bytes.Buffer
	s := &session{out: ui.New(&printed)}
	c, err := askContainment(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudAzure},
		kube.Occupant{}, &connectOptions{CloudIdentity: "00000000-0000-0000-0000-000000000000"}, &nodeManager{},
		&guardGrant{}, true)
	if err != nil || c.storage != "" || !c.unfinished {
		t.Fatalf("containment = %+v, %v", c, err)
	}
}

func TestContainmentTurnedOffDropsTheStorageOfTheEarlierConnect(t *testing.T) {
	var printed bytes.Buffer
	s := &session{out: ui.New(&printed)}
	c, err := askContainment(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudLocal},
		kube.Occupant{Present: true, SnapshotStorage: "http://minio.minio.svc:9000/zoorik-snapshots"},
		&connectOptions{}, &nodeManager{}, &guardGrant{}, false)
	if err != nil || !c.off || c.storage != "" {
		t.Fatalf("containment = %+v, %v", c, err)
	}
	if !strings.Contains(printed.String(), "Containment is off, so Guard no longer adds snapshots to "+
		"http://minio.minio.svc:9000/zoorik-snapshots") {
		t.Fatalf("printed %q", printed.String())
	}
	none, err := askContainment(context.Background(), s, &kube.Target{}, kube.Identity{Cloud: kube.CloudLocal},
		kube.Occupant{Present: true}, &connectOptions{}, &nodeManager{}, &guardGrant{}, false)
	if err != nil || none.off {
		t.Fatalf("containment without an earlier storage = %+v, %v", none, err)
	}
}

func containmentDocs() []setup.Document {
	config := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": kube.AgentConfigMap, "namespace": kube.AgentNamespace}}}
	grant := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "rbac.authorization.k8s.io/v1",
		"kind": "ClusterRole", "metadata": map[string]any{"name": "zoorik-agent-guard-containment",
			"labels": map[string]any{kube.GrantLabel: kube.ContainmentGrant}}}}
	return []setup.Document{config, grant}
}

func TestTheContainmentGrantArrivesOnlyWithAStorage(t *testing.T) {
	stored := (&containmentGrant{storage: "https://acme.blob.core.windows.net/snapshots"}).
		setup(containmentDocs(), kube.Occupant{})
	if !kube.SetupHasContainment(stored) {
		t.Fatal("a containment with a storage lost its grant")
	}
	if value, _, _ := unstructured.NestedString(stored[0].Object, "data", kube.AgentSnapshotStorageKey); value !=
		"https://acme.blob.core.windows.net/snapshots" {
		t.Fatalf("guardSnapshotStorage = %q", value)
	}
	if kube.SetupHasContainment((&containmentGrant{unfinished: true}).setup(containmentDocs(), kube.Occupant{})) {
		t.Fatal("a containment without a storage kept its grant")
	}
	if !kube.SetupHasContainment((&containmentGrant{unfinished: true}).setup(containmentDocs(),
		kube.Occupant{SnapshotStorage: "https://acme.blob.core.windows.net/snapshots"})) {
		t.Fatal("a re-connect that could not read the storage dropped the grant of the storage already set")
	}
}

func TestContainmentStaysOnWhileGuardIsContainingAPod(t *testing.T) {
	held := &kube.Target{Clientset: fake.NewSimpleClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: kube.ContainmentsConfigMap, Namespace: kube.AgentNamespace},
		Data:       map[string]string{"0b8c2a3e-6d0f-4c1a-8a52-9b1d3c5e7f01": "{}"}})}
	err := containmentStays(context.Background(), held, false)
	var refused *refusal.Refusal
	if !errors.As(err, &refused) || !strings.Contains(refused.What, "Guard is containing 1 pod(s)") {
		t.Fatalf("err = %v", err)
	}
	if err := containmentStays(context.Background(), held, true); err != nil {
		t.Fatalf("a connect with Containment on was refused: %v", err)
	}
	if err := containmentStays(context.Background(), &kube.Target{Clientset: fake.NewSimpleClientset()},
		false); err != nil {
		t.Fatalf("a cluster with no containment was refused: %v", err)
	}
}
