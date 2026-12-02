package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

func TestPrintLeftoversGivesTheAdminTheCommand(t *testing.T) {
	var screen bytes.Buffer
	printLeftovers(ui.New(&screen), []cloud.Leftover{{
		What:    `The "Old Role" role assignment of agent-id on my-aks`,
		Lock:    "resource group team-rg",
		Command: "az role assignment delete --ids /assignment/1",
	}})
	got := strings.Join(strings.Fields(screen.String()), " ")
	for _, want := range []string{"For your cloud admin", "resource group team-rg", "Zoorik works as it is",
		"az role assignment delete --ids /assignment/1", "put it back after"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	screen.Reset()
	printLeftovers(ui.New(&screen), nil)
	if screen.Len() != 0 {
		t.Fatalf("printed with nothing left: %q", screen.String())
	}
}
