package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/kube"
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
