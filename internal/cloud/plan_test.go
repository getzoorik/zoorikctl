package cloud

import (
	"strings"
	"testing"
)

func TestBoundedName(t *testing.T) {
	t.Run("short name is kept", func(t *testing.T) {
		if got := boundedName("zoorik-agent-", "prod", 64); got != "zoorik-agent-prod" {
			t.Errorf("boundedName() = %q, want zoorik-agent-prod", got)
		}
	})
	t.Run("long name is cut to the limit with a stable hash", func(t *testing.T) {
		long := strings.Repeat("c", 100)
		got := boundedName("KarpenterNodeRole-", long, 64)
		if len(got) != 64 {
			t.Fatalf("len(boundedName()) = %d, want 64: %q", len(got), got)
		}
		if !strings.HasPrefix(got, "KarpenterNodeRole-ccc") {
			t.Errorf("boundedName() = %q, want the prefix and the start of the cluster name", got)
		}
		if again := boundedName("KarpenterNodeRole-", long, 64); again != got {
			t.Errorf("boundedName() is not stable: %q then %q", got, again)
		}
	})
	t.Run("two long names sharing a start differ", func(t *testing.T) {
		start := strings.Repeat("x", 80)
		a := boundedName("p-", start+"-a", 40)
		b := boundedName("p-", start+"-b", 40)
		if a == b {
			t.Errorf("boundedName() gave %q for two different clusters", a)
		}
	})
	t.Run("a prefix longer than the limit still keeps one character", func(t *testing.T) {
		got := boundedName(strings.Repeat("p", 20), "cluster", 10)
		if !strings.HasPrefix(got, strings.Repeat("p", 20)+"c-") {
			t.Errorf("boundedName() = %q", got)
		}
	})
}

func TestClusterTagValueAndTaggedFor(t *testing.T) {
	short := "/subscriptions/s/resourcegroups/rg/providers/microsoft.containerservice/managedclusters/c"
	if got := clusterTagValue(short); got != short {
		t.Errorf("clusterTagValue(short) = %q, want it unchanged", got)
	}
	long := strings.Repeat("a", tagValueLimit+1)
	hashed := clusterTagValue(long)
	if !strings.HasPrefix(hashed, hashedTagPrefix) || len(hashed) > tagValueLimit {
		t.Errorf("clusterTagValue(long) = %q, want a %s hash within %d characters", hashed, hashedTagPrefix,
			tagValueLimit)
	}
	if clusterTagValue(strings.ToUpper(long)) != hashed {
		t.Error("clusterTagValue(long) depends on case; tags must match the id case-insensitively")
	}

	tests := []struct {
		name, tag, id string
		want          bool
	}{
		{"same id", short, short, true},
		{"case differs", strings.ToUpper(short), short, true},
		{"hashed long id", hashed, long, true},
		{"other cluster", short + "2", short, false},
		{"untagged", "", short, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := taggedFor(tt.tag, tt.id); got != tt.want {
				t.Errorf("taggedFor() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlanStepBookkeeping(t *testing.T) {
	plan := Plan{Steps: []Step{
		{Title: "done", Done: true},
		{Title: "restore", RestoresMinimum: true},
		{Title: "pending"},
	}}
	if got := titles(plan.Pending()); got != "restore,pending" {
		t.Errorf("Pending() = %s", got)
	}
	if got := titles(plan.Settled()); got != "done" {
		t.Errorf("Settled() = %s", got)
	}
	if !plan.RestoresMinimums() {
		t.Error("RestoresMinimums() = false with a pending restore step")
	}
	plan.Steps[1].Done = true
	if plan.RestoresMinimums() {
		t.Error("RestoresMinimums() = true once the restore step is done")
	}
}

func TestToolingBlocked(t *testing.T) {
	var plan Plan
	if plan.ToolingBlocked() {
		t.Error("ToolingBlocked() = true with no blocker")
	}
	plan.blockTooling("az is not installed", "install it")
	if !plan.ToolingBlocked() {
		t.Error("ToolingBlocked() = false with only a tooling blocker")
	}
	plan.block("the role allows more", "remove it")
	if plan.ToolingBlocked() {
		t.Error("ToolingBlocked() = true with an account blocker as well")
	}
}

func TestKeepsEarlier(t *testing.T) {
	upgrade := Step{Title: "move to v2", Upgrade: true}
	other := Step{Title: "create identity"}
	tests := []struct {
		name    string
		earlier string
		steps   []Step
		want    bool
	}{
		{"no earlier grant", "", []Step{upgrade}, false},
		{"only upgrades pending", "Zoorik Node Removal v1", []Step{upgrade}, true},
		{"a non-upgrade step pending", "Zoorik Node Removal v1", []Step{upgrade, other}, false},
		{"nothing pending", "Zoorik Node Removal v1", []Step{{Done: true, Upgrade: true}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deletion := NodeDeletion{Plan: Plan{Steps: tt.steps}, Earlier: tt.earlier}
			if got := deletion.KeepsEarlier(); got != tt.want {
				t.Errorf("KeepsEarlier() = %v, want %v", got, tt.want)
			}
		})
	}
}

func titles(steps []Step) string {
	out := make([]string, 0, len(steps))
	for _, step := range steps {
		out = append(out, step.Title)
	}
	return strings.Join(out, ",")
}
