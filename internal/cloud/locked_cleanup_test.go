package cloud

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeAz(t *testing.T, stderr string, code int) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"" + stderr + "\" >&2\nexit " + string(rune('0'+code)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, azureCLI), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestLockedCleanupLeavesTheAccessAndCarriesOn(t *testing.T) {
	fakeAz(t, "ERROR: (ScopeLocked) The scope '/x' cannot perform delete operation because following scope(s) "+
		"are locked: '/subscriptions/sub-1/resourcegroups/team-rg'. Please remove the lock and try again.", 1)
	cleanup := &lockedCleanup{what: "The old role assignment"}
	command := unassignCommand("sub-1", []string{"/assignment/1"})
	if err := cleanup.run(context.Background(), &Runner{}, command); err != nil {
		t.Fatalf("a locked delete stopped the connect: %v", err)
	}
	left := cleanup.leftover()
	if left == nil || left.Lock != "resource group team-rg" || left.Command != command.String() ||
		left.What != "The old role assignment" {
		t.Fatalf("leftover = %+v", left)
	}
	if kept := cleanup.kept(); !strings.Contains(kept, "resource group team-rg has a delete lock") {
		t.Fatalf("kept = %q", kept)
	}
}

func TestLockedCleanupStillStopsOnOtherErrors(t *testing.T) {
	fakeAz(t, "ERROR: (AuthorizationFailed) no access", 1)
	cleanup := &lockedCleanup{what: "x"}
	if err := cleanup.run(context.Background(), &Runner{}, unassignCommand("sub-1", []string{"/a"})); err == nil {
		t.Fatal("an authorization failure was taken for a lock")
	}
	if cleanup.leftover() != nil || cleanup.kept() != "" {
		t.Fatal("a failure that is not a lock left a leftover")
	}
}

func TestLockedScopeNamesTheSubscription(t *testing.T) {
	err := &CommandError{Stderr: "following scope(s) are locked: '/subscriptions/sub-9'. Please remove the lock"}
	if got := lockedScope(err); got != "subscription sub-9" {
		t.Fatalf("lockedScope = %q", got)
	}
}

func TestPlanLeftoversListsOnlyLockedSteps(t *testing.T) {
	left := &Leftover{What: "a", Lock: "b", Command: "c"}
	plan := Plan{Steps: []Step{{}, {Leftover: func() *Leftover { return nil }}, {Leftover: func() *Leftover { return left }}}}
	if got := plan.Leftovers(); len(got) != 1 || got[0] != *left {
		t.Fatalf("Leftovers = %+v", got)
	}
}
