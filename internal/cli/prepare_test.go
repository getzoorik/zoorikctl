package cli

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

func TestStoppedRunListsWhatEachStepDid(t *testing.T) {
	notYet := func(context.Context) (bool, error) { return false, nil }
	nothing := func(context.Context, func(string)) error { return nil }
	applied := false
	plan := cloud.Plan{Provisioner: "Zoorik", Steps: []cloud.Step{
		{Title: "Create the role", Done: true},
		{Title: "Remove the old assignment", Check: notYet, Apply: nothing,
			Kept: func() string { return "left in place: resource group rg has a delete lock" }},
		{Title: "Assign the role", Check: func(context.Context) (bool, error) { return applied, nil },
			Apply: func(context.Context, func(string)) error { applied = true; return nil }},
		{Title: "Register the provider", Check: func(context.Context) (bool, error) { return true, nil }},
		{Title: "Grant the registry", Check: notYet,
			Apply: func(context.Context, func(string)) error { return errors.New("registry unreachable") }},
	}}

	err := applySteps(context.Background(), ui.New(&bytes.Buffer{}), plan, plan.Pending())

	var stopped *refusal.Refusal
	if !errors.As(err, &stopped) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if stopped.What != `Setting up Zoorik stopped at "Grant the registry".` {
		t.Fatalf("what = %q", stopped.What)
	}
	want := []string{
		"Already set up before this run: Create the role",
		"Not done in this run: Remove the old assignment: left in place: resource group rg has a delete lock",
		"Done in this run: Assign the role",
		"Already set up: Register the provider",
	}
	if !reflect.DeepEqual(stopped.Detail, want) {
		t.Fatalf("detail =\n%q\nwant\n%q", stopped.Detail, want)
	}
}
