package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

const agentSetup = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: zoorik-agent
  namespace: zoorik-system
spec:
  template:
    spec:
      containers:
      - name: agent
        resources:
          limits:
            memory: 512Mi
          requests:
            memory: 256Mi
`

func guardPlatform() kube.Platform {
	return kube.Platform{Pods: 60, PodsCounted: true, AgentLimit: "1Gi",
		Tier: kube.SizeTier{MaxPods: 5000, AgentMemory: "512Mi", WebhookMemory: "384Mi"}}
}

func TestConnectNamesTheGuardMemoryLimitItSets(t *testing.T) {
	docs, err := setup.Split(agentSetup)
	if err != nil {
		t.Fatal(err)
	}
	var printed bytes.Buffer
	if err := adaptSetup(ui.New(&printed), guardPlatform(), docs, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(printed.String(), "Guard is on, so the agent's memory limit is 1Gi") {
		t.Fatalf("printed = %q, want the Guard memory limit", printed.String())
	}
}

func TestConnectLeavesAChartAgentUnsizedAndSaysNothingOfItsMemory(t *testing.T) {
	docs, err := setup.Split(agentSetup)
	if err != nil {
		t.Fatal(err)
	}
	var printed bytes.Buffer
	if err := adaptSetup(ui.New(&printed), guardPlatform(), docs, true); err != nil {
		t.Fatal(err)
	}
	if printed.Len() != 0 {
		t.Fatalf("printed = %q, want nothing on a chart install", printed.String())
	}
	joined, err := setup.Join(docs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(joined, "memory: 512Mi") {
		t.Fatalf("setup = %s, want the agent limit untouched", joined)
	}
}
