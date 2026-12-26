package cloud

import (
	"context"
	"strings"
	"testing"
)

func TestRunnerRefusesARoleAssignmentCommandThatNamesItsRole(t *testing.T) {
	fakeCLI(t, azureCLI, "exit 0")
	ran := 0
	runner := &Runner{OnRun: func(Command) { ran++ }}
	// Azure CLI takes these as names too: only a GUID or a subscription's role definition ID is an ID to it.
	for _, role := range []string{acrPull.Name, acrPush.Name, logAnalyticsDataReader.Name, nodeManagerRole, "Reader",
		shownRoleID(nodeManagerRole), "/roleDefinitions/" + acrPull.ID,
		"/providers/Microsoft.Authorization/roleDefinitions/" + acrPull.ID,
		"/providers/Microsoft.Management/managementGroups/mg/providers/Microsoft.Authorization/roleDefinitions/" +
			acrPull.ID} {
		for _, command := range []Command{
			Cmd(azureCLI, "role", "assignment", "list", "--subscription", "sub", "--role", role, "--all"),
			Cmd(azureCLI, "role", "assignment", "list", "--subscription", "sub", "--role="+role, "--all"),
			Cmd(azureCLI, "--subscription", "sub", "role", "assignment", "list", "--role", role, "--all"),
			Cmd(azureCLI, "role", "assignment", "create", "--assignee-object-id", "p", "--role", role, "--scope", "s"),
		} {
			err := runner.Run(context.Background(), command)
			if err == nil || !strings.Contains(err.Error(), "passes Azure roles by ID") {
				t.Fatalf("%s: err = %v", command, err)
			}
		}
	}
	if ran != 0 {
		t.Fatalf("a refused command ran %d times", ran)
	}
}

func TestRunnerLetsARoleAssignmentCommandPassItsRoleByID(t *testing.T) {
	fakeCLI(t, azureCLI, `echo '[]'`)
	for _, role := range []string{acrPull.ID, acrPush.ID, logAnalyticsDataReader.ID, strings.ToUpper(acrPull.ID),
		"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0",
		"/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Authorization/roleDefinitions/" + acrPush.ID} {
		var listed []roleAssignment
		if err := (&Runner{}).JSON(context.Background(), Cmd(azureCLI, "role", "assignment", "list",
			"--subscription", "sub", "--role", role, "--all"), &listed); err != nil {
			t.Fatalf("%s: %v", role, err)
		}
	}
	// A role definition is found by its name, which is how zoorikctl learns a custom role's ID.
	if err := (&Runner{}).Run(context.Background(), Cmd(azureCLI, "role", "definition", "list", "--name",
		nodeManagerRole)); err != nil {
		t.Fatal(err)
	}
}
