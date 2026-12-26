package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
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

func TestALockKeepingGuardsAuditReadOrSnapshotAccessIsLeftForTheAdmin(t *testing.T) {
	const locked = `"role assignment delete"*) echo "ERROR: (ScopeLocked) The scope cannot perform delete operation ` +
		`because following scope(s) are locked: '/subscriptions/` + shopSubscription + `/resourceGroups/logs'" >&2
exit 1 ;;
"role definition list"*"--name Zoorik Guard snapshot writer "*) echo '[{"id":"/subscriptions/` +
		shopSubscription + `/providers/Microsoft.Authorization/roleDefinitions/snapshot-writer"}]' ;;
"role assignment list"*"--role "*) echo '[{"id":"held","scope":"/w","description":"` + shopGuard + `"}]' ;;
`
	s := &session{out: ui.New(io.Discard)}
	identity := kube.Identity{Cloud: kube.CloudAzure}
	for name, left := range map[string]func() []cloud.Leftover{
		"Threats off": func() []cloud.Leftover {
			a, _ := askAudit(context.Background(), s, guardTarget(), identity, kube.Occupant{Present: true},
				guardOptions(), &nodeManager{}, &guardGrant{}, false)
			return a.leftovers()
		},
		"Containment off": func() []cloud.Leftover {
			c, _ := askContainment(context.Background(), s, guardTarget(), identity,
				kube.Occupant{Present: true, SnapshotStorage: "zoorikguardshop"}, guardOptions(), &nodeManager{},
				&guardGrant{}, false)
			return c.leftovers()
		},
	} {
		fakeAzure(t, "shop.example", locked)
		if got := left(); len(got) != 1 || got[0].Lock != "resource group logs" ||
			!strings.HasSuffix(got[0].Command, "--ids held -o none") {
			t.Errorf("%s: leftovers %+v", name, got)
		}
	}
}
