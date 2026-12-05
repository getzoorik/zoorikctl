package cli

import (
	"errors"
	"reflect"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestStepFailedListsAStepALockKeptAsNotDone(t *testing.T) {
	pending := []cloud.Step{
		{Title: "Remove the old assignment", Kept: func() string { return "left in place: rg has a delete lock" }},
		{Title: "Define the role", Kept: func() string { return "" }},
		{Title: "Assign the role"},
	}
	var stopped *refusal.Refusal
	if !errors.As(stepFailed(cloud.Plan{Provisioner: "Zoorik"}, pending, 2, errors.New("no")), &stopped) {
		t.Fatal("not a refusal")
	}
	want := []string{"Not done in this run: Remove the old assignment: left in place: rg has a delete lock",
		"Done in this run: Define the role"}
	if !reflect.DeepEqual(stopped.Detail, want) {
		t.Fatalf("detail = %q", stopped.Detail)
	}
}
