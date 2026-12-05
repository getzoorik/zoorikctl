package cli

import (
	"io"
	"reflect"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
)

func TestConnectGuardTurnsOnScanningAndNeedsARegistry(t *testing.T) {
	options, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--guard",
		"--guard-registry= Apps.AzureCR.io/Team/ "}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !options.GuardScanning || options.GuardRegistry != "apps.azurecr.io/team" {
		t.Fatalf("options = %+v", options)
	}
	for _, registry := range []string{"", "ghcr.io/getzoorik"} {
		if _, err := parseConnect([]string{"--connect-token=zoorik_v1_x", "--guard", "--guard-registry=" + registry},
			io.Discard, io.Discard); err == nil {
			t.Fatalf("--guard with --guard-registry=%q was accepted", registry)
		}
	}
	options, err = parseConnect([]string{"--connect-token=zoorik_v1_x", "--guard-scanning"}, io.Discard, io.Discard)
	if err != nil || !options.GuardScanning || options.Guard {
		t.Fatalf("options = %+v, err = %v", options, err)
	}
}

func TestWithoutStepsDropsWhatTheMachinesGrantAlreadyHolds(t *testing.T) {
	steps := []cloud.Step{{Title: "Create the role zoorik-agent-shop"}, {Title: "Allow Guard"},
		{Title: "Give zoorik-agent/zoorik-agent the role zoorik-agent-shop"}}
	done := []cloud.Step{{Title: "Create the role zoorik-agent-shop"}, {Title: "Allow node removal"},
		{Title: "Give zoorik-agent/zoorik-agent the role zoorik-agent-shop"}}
	var titles []string
	for _, step := range withoutSteps(steps, done) {
		titles = append(titles, step.Title)
	}
	if want := []string{"Allow Guard"}; !reflect.DeepEqual(titles, want) {
		t.Fatalf("steps = %v, want %v", titles, want)
	}
}
