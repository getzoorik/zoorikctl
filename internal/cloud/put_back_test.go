package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fakeCLI(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func titlesOf(steps []Step) []string {
	titles := make([]string, 0, len(steps))
	for _, step := range steps {
		titles = append(titles, step.Title)
	}
	return titles
}

func TestPutBackAKS(t *testing.T) {
	record := aksConnectRecord{NAPAtConnect: "off", DefaultNodePools: "Auto", Pools: []aksRecordPool{
		{Name: "nodepool1", Mode: "System", Count: intPointer(3), Autoscaler: true, MinCount: intPointer(1),
			MaxCount: intPointer(5)},
		{Name: "userpool", Mode: "User", Count: intPointer(2)},
		{Name: "emptypool", Mode: "User", Count: intPointer(0)},
		{Name: "gone", Mode: "User", Count: intPointer(1)},
		{Name: "autoscaled", Mode: "User", Count: intPointer(2)},
	}}
	var shown aksCluster
	if err := json.Unmarshal([]byte(`{"nodeProvisioningProfile":{"mode":"Auto","defaultNodePools":"None"},`+
		`"agentPoolProfiles":[{"name":"nodepool1","mode":"System","count":1},{"name":"userpool","count":0},`+
		`{"name":"emptypool","count":0},{"name":"autoscaled","enableAutoScaling":true,"count":4}]}`),
		&shown); err != nil {
		t.Fatal(err)
	}
	var d Disconnect
	d.putBackAKS(&Runner{}, nil, testAKS, shown, Cmd(azureCLI, "aks", "show"), record)
	want := []string{"Put node pool nodepool1 back to 3 machine(s)", "Put node pool userpool back to 2 machine(s)",
		"Switch node auto provisioning's built-in pools default and system-surge back on"}
	if got := titlesOf(d.PutBack.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if len(d.PutBack.Notes) != 2 || !strings.Contains(d.PutBack.Notes[0], "gone") ||
		!strings.Contains(d.PutBack.Notes[1], "autoscaler on, so") {
		t.Fatalf("notes = %v", d.PutBack.Notes)
	}
	if len(d.ready) != 4 {
		t.Fatalf("%d readiness probes, want 2 pools and 2 built-in NodePools", len(d.ready))
	}
	scale := d.PutBack.Steps[0].Commands[0]
	if !strings.Contains(scale, "nodepool scale") || !strings.Contains(scale, "--node-count 3") ||
		strings.Contains(scale, "autoscaler") {
		t.Fatalf("put-back command %s", scale)
	}
	if !strings.Contains(d.PutBack.Steps[2].Commands[0], "--node-provisioning-default-pools Auto") {
		t.Fatalf("built-in pools command %s", d.PutBack.Steps[2].Commands[0])
	}

	fakeCLI(t, azureCLI, `echo '{"nodeProvisioningProfile":{"mode":"Auto","defaultNodePools":"Auto"},`+
		`"agentPoolProfiles":[{"name":"nodepool1","count":3},{"name":"userpool","count":1}]}'`)
	for i, want := range []bool{true, false, true} {
		if done, err := d.PutBack.Steps[i].Check(context.Background()); err != nil || done != want {
			t.Fatalf("%q in place = %v (%v), want %v", d.PutBack.Steps[i].Title, done, err, want)
		}
	}

	var kept Disconnect
	record.NAPAtConnect, record.DefaultNodePools = "on", "None"
	kept.putBackAKS(&Runner{}, nil, testAKS, shown, Cmd(azureCLI, "aks", "show"), record)
	if got := titlesOf(kept.PutBack.Steps); len(got) != 2 {
		t.Fatalf("built-in pools off at connect: steps = %v", got)
	}

	var manual aksCluster
	if err := json.Unmarshal([]byte(`{"agentPoolProfiles":[{"name":"nodepool1","mode":"System","count":3}]}`),
		&manual); err != nil {
		t.Fatal(err)
	}
	var off Disconnect
	off.putBackAKS(&Runner{}, nil, testAKS, manual, Cmd(azureCLI, "aks", "show"), record)
	want = []string{"Turn the cluster autoscaler back on for node pool nodepool1, 1 to 5 machine(s)"}
	if got := titlesOf(off.PutBack.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("node auto provisioning off: steps = %v, want %v", got, want)
	}
	if got := off.PutBack.Steps[0].Commands[0]; !strings.Contains(got,
		"--enable-cluster-autoscaler --min-count 1 --max-count 5") {
		t.Fatalf("autoscaler command %s", got)
	}
}

func TestPutBackEKS(t *testing.T) {
	fakeCLI(t, awsCLI, `case "$*" in
*old*) echo "An error occurred (ResourceNotFoundException)" >&2; exit 254 ;;
*describe-nodegroup*) echo '{"nodegroup":{"nodegroupName":"workers","scalingConfig":{"minSize":0,"maxSize":6,"desiredSize":1}}}' ;;
*describe-auto-scaling-groups*) echo '{"AutoScalingGroups":[{"AutoScalingGroupName":"self-managed","MinSize":0,"MaxSize":4,"DesiredCapacity":5}]}' ;;
*) echo '{}' ;;
esac
`)
	role := "arn:aws:iam::111122223333:role/auto-node"
	record := eksConnectRecord{
		AutoMode: &eksRecordAutoMode{NodePools: []string{"general-purpose", "system"}, NodeRoleArn: role},
		NodeGroups: []eksRecordGroup{{Name: "workers", MinSize: intPointer(2), MaxSize: intPointer(6),
			DesiredSize: intPointer(3)}, {Name: "old", MinSize: intPointer(1), MaxSize: intPointer(1),
			DesiredSize: intPointer(1)}},
		AutoscalingGroups: []eksRecordAutoScalingGroup{{Name: "self-managed", MinSize: 1, MaxSize: 4,
			DesiredCapacity: 2}},
	}
	var d Disconnect
	d.putBackEKS(context.Background(), &Runner{}, nil, testEKS, record)
	if len(d.PutBack.Blockers) > 0 {
		t.Fatalf("blocked: %v", d.PutBack.Blockers)
	}
	want := []string{"Put node group workers back to minimum 2, maximum 6 and 3 machine(s)",
		"Put Auto Scaling group self-managed back to minimum 1, maximum 4 and 2 machine(s)",
		"Switch EKS Auto Mode's built-in pools general-purpose and system back on"}
	if got := titlesOf(d.PutBack.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if len(d.PutBack.Notes) != 1 || !strings.Contains(d.PutBack.Notes[0], "old is gone") {
		t.Fatalf("notes = %v", d.PutBack.Notes)
	}
	if len(d.ready) != 4 {
		t.Fatalf("%d readiness probes, want a node group, an Auto Scaling group and 2 NodePools", len(d.ready))
	}
	if got := d.PutBack.Steps[0].Commands[0]; !strings.Contains(got, "minSize=2,maxSize=6,desiredSize=3") {
		t.Fatalf("node group command %s", got)
	}
	sizes := "--min-size 1 --max-size 4 --desired-capacity 4"
	if got := d.PutBack.Steps[1].Commands[0]; !strings.Contains(got, sizes) {
		t.Fatalf("Auto Scaling group command keeps the machines added since, up to the maximum: %s", got)
	}
	compute := `{"enabled":true,"nodePools":["general-purpose","system"],"nodeRoleArn":"` + role + `"}`
	if got := d.PutBack.Steps[2].Commands[0]; !strings.Contains(got, compute) {
		t.Fatalf("Auto Mode command %s", got)
	}
}

func TestAwaitReady(t *testing.T) {
	ready := Disconnect{ready: []readiness{func(context.Context) (int, string, error) { return 0, "", nil }}}
	waiting, err := ready.AwaitReady(context.Background(), func(string) { t.Fatal("waited with nothing left") })
	if err != nil || waiting != nil {
		t.Fatalf("waiting %v, %v", waiting, err)
	}
	failed := errors.New("nodes unreadable")
	broken := Disconnect{ready: []readiness{func(context.Context) (int, string, error) { return 0, "", failed }}}
	if _, err := broken.AwaitReady(context.Background(), func(string) {}); !errors.Is(err, failed) {
		t.Fatalf("error %v", err)
	}
}
