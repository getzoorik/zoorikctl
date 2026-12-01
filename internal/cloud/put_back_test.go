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

	"github.com/getzoorik/zoorikctl/internal/kube"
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

func TestSizesBackAKS(t *testing.T) {
	const old, set = "Standard_D2s_v5", "Standard_D2as_v5"
	record := aksConnectRecord{NAPAtConnect: "off", DefaultNodePools: "Auto", Pools: []aksRecordPool{
		{Name: "nodepool1", Mode: "System", VMSize: old, Count: intPointer(3)}}}
	left := map[string]string{"aks.size.nodepool1": set}
	asked := map[string]string{"aks.size.nodepool1": old, "aks.sizeTo.nodepool1": set}
	goingBack := map[string]string{"aks.size.nodepool1": set, "aks.sizeTo.nodepool1": old}
	shown := func(size, state string) aksCluster {
		return aksCluster{AgentPoolProfiles: []aksPoolProfile{{Name: "nodepool1", Mode: "System", VMSize: size,
			ProvisioningState: state, Count: intPointer(1)}}}
	}
	put := func(shown aksCluster, recorded map[string]string) Disconnect {
		var d Disconnect
		d.sizesBackAKS(context.Background(), &Runner{}, nil, testAKS, shown, Cmd(azureCLI, "aks", "show"), record,
			recorded)
		return d
	}
	const title = "Put node pool nodepool1 back to machine size Standard_D2s_v5"
	fakeCLI(t, azureCLI, `echo '{"azure-cli":"2.93.0"}'`)
	for _, test := range []struct {
		what     string
		size     string
		state    string
		recorded map[string]string
		want     []string
		note     string
		back     string
	}{
		{"as zoorikctl left it", "standard_d2as_v5", "Succeeded", left, []string{title}, "", "standard_d2as_v5"},
		{"asked, and Azure made it", set, "Succeeded", asked, []string{title}, "", set},
		{"asked, and Azure still makes it", set, "Upgrading", asked, []string{title}, "", set},
		{"asked, and Azure did not take it", old, "Succeeded", asked, []string{}, "", ""},
		{"stopped part-way", set, "Failed", asked, []string{title}, "", set},
		{"a put-back stopped part-way", old, "Failed", goingBack, []string{title}, "", set},
		{"a put-back still running", old, "Upgrading", goingBack, []string{title}, "", set},
		{"back already", old, "Succeeded", goingBack, []string{}, "", ""},
		{"put back by someone else, and failed", old, "Failed", left, []string{}, "", ""},
		{"zoorikctl asked for none", set, "Succeeded", nil, []string{}, "", ""},
		{"changed since", "Standard_D8s_v5", "Succeeded", left, []string{}, "Node pool nodepool1 has machine size " +
			"Standard_D8s_v5 now, not the Standard_D2as_v5 zoorikctl left on it, so its size is left as it is.", ""},
	} {
		d := put(shown(test.size, test.state), test.recorded)
		if got := titlesOf(d.PutBack.Steps); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: steps = %v, want %v", test.what, got, test.want)
		}
		if got := strings.Join(d.PutBack.Notes, "\n"); got != test.note {
			t.Errorf("%s: notes = %q, want %q", test.what, got, test.note)
		}
		if len(d.PutBack.Steps) == 1 && !strings.HasSuffix(d.PutBack.Steps[0].Why, "zoorikctl puts "+test.back+
			" back and goes on.") {
			t.Errorf("%s: %q, want %s back", test.what, d.PutBack.Steps[0].Why, test.back)
		}
	}
	if d := put(aksCluster{}, left); len(d.PutBack.Steps)+len(d.PutBack.Notes) != 0 {
		t.Errorf("a pool that is gone: %+v", d.PutBack)
	}
	record.Pools[0].VMSize = ""
	if d := put(shown(set, "Succeeded"), left); len(d.PutBack.Steps)+len(d.PutBack.Notes) != 0 {
		t.Errorf("a record without the size: %+v", d.PutBack)
	}
	record.Pools[0].VMSize = old
	if got := put(shown(set, "Succeeded"), left).PutBack.Steps[0].Commands; !reflect.DeepEqual(got,
		[]string{resizeBack}) {
		t.Errorf("commands = %q, want %q", got, resizeBack)
	}

	onSystem(t, "linux")
	fakeCLI(t, azureCLI, `echo '{"azure-cli":"2.90.0"}'`)
	d := put(shown(set, "Succeeded"), left)
	want := "Node pool nodepool1 is not put back to machine size Standard_D2s_v5: this Azure CLI is 2.90.0, and " +
		"changing a pool's machine size needs 2.93.0 or later. Run `az upgrade`, then `" + resizeBack + "`."
	if len(d.PutBack.Steps) != 0 || !reflect.DeepEqual(d.PutBack.Notes, []string{want}) {
		t.Errorf("az too old: steps %v, notes %q, want %q", titlesOf(d.PutBack.Steps), d.PutBack.Notes, want)
	}
	onSystem(t, "darwin")
	want = strings.Replace(want, "Run `az upgrade`", "Run `az upgrade` (with Homebrew: `brew uninstall azure-cli`, then "+
		"`brew install --cask azure-cli`)", 1)
	if d := put(shown(set, "Succeeded"), left); !reflect.DeepEqual(d.PutBack.Notes, []string{want}) {
		t.Errorf("az too old on macOS: notes %q, want %q", d.PutBack.Notes, want)
	}
}

// onSystem has the texts be those zoorikctl prints on this operating system.
func onSystem(t *testing.T, name string) {
	t.Helper()
	before := operatingSystem
	operatingSystem = name
	t.Cleanup(func() { operatingSystem = before })
}

func TestDisconnectPutsTheSizeBackBeforeTheCount(t *testing.T) {
	resource, parsed := kube.ParseClusterResource("/subscriptions/00000000-0000-0000-0000-000000000000/" +
		"resourceGroups/rg/providers/Microsoft.ContainerService/managedClusters/shop")
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
version*) echo '{"azure-cli":"2.93.0"}' ;;
"aks show"*) echo '{"fqdn":"shop.example","agentPoolProfiles":[{"name":"nodepool1","mode":"System","count":1,`+
		`"vmSize":"Standard_D2as_v5","provisioningState":"Succeeded"}]}' ;;
"identity show"*) echo '{}' ;;
*list*) echo '[]' ;;
*) echo '{}' ;;
esac`)
	recorded := map[string]string{"aks.size.nodepool1": "Standard_D2as_v5",
		"aks.json": `{"pools":[{"name":"nodepool1","mode":"System","vmSize":"Standard_D2s_v5","count":3}]}`}
	target, limits, _ := heldTarget(t)
	target.ServerURL, target.ContextName = "https://shop.example:443", "shop"
	plan := func() Disconnect {
		return PlanDisconnectAKS(context.Background(), &Runner{}, Input{Resource: &resource, Target: target}, recorded,
			false)
	}
	want := []string{"Put node pool nodepool1 back to machine size Standard_D2s_v5",
		"Put node pool nodepool1 back to 3 machine(s)"}
	if got := titlesOf(plan().PutBack.Steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}

	ctx := context.Background()
	if _, err := kube.CloseSystemPools(ctx, target); err != nil {
		t.Fatal(err)
	}
	steps := plan().PutBack.Steps
	want = append(want, "Open NodePool system-surge to new machines")
	if got := titlesOf(steps); !reflect.DeepEqual(got, want) {
		t.Fatalf("a connect that died: steps = %v, want %v", got, want)
	}
	open := steps[2]
	if command := `kubectl --context=shop patch nodepool system-surge --type=merge -p '{"metadata":{"annotations":` +
		`{"coral.zoorik.com/cpu-limit-before":null}},"spec":{"limits":{"cpu":"8"}}}'`; open.Commands[0] != command {
		t.Errorf("command %s, want %s", open.Commands[0], command)
	}
	for _, done := range []bool{false, true} {
		if got, err := open.Check(ctx); err != nil || got != done {
			t.Errorf("open: %v, %v, want %v", got, err, done)
		}
		if err := open.Apply(ctx, func(string) {}); err != nil {
			t.Fatal(err)
		}
	}
	if got := limits(); got != "8 and 0" {
		t.Errorf("limits %s, want system-surge's back", got)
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
