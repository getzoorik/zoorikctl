package cloud

import (
	"errors"
	"regexp"
	"strings"
)

// builtInRole is an Azure built-in role. Its ID is the same in every tenant, so zoorikctl passes the ID and never
// the name: Azure CLI cannot list a role's assignments across a subscription by name (Azure/azure-cli#29407).
type builtInRole struct {
	Name string
	ID   string
}

var (
	acrPull                = builtInRole{Name: "AcrPull", ID: "7f951dda-4ed3-4680-a7ca-43fe172d538d"}
	acrPush                = builtInRole{Name: "AcrPush", ID: "8311e382-0749-4cb8-b61a-304f252e45ec"}
	logAnalyticsDataReader = builtInRole{Name: "Log Analytics Data Reader", ID: "3b03c2da-16b3-4a49-8834-0f8130efdd3b"}
)

// roleID is Azure CLI's own test for a role ID (_resolve_role_id): a GUID, or a role definition's resource ID in a
// subscription. Azure CLI looks every other value up as a role name.
var roleID = regexp.MustCompile(`(?i)^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|` +
	`/subscriptions/.+/providers/Microsoft\.Authorization/roleDefinitions/[^/\s]+)$`)

// shownRoleID stands for a custom role's ID in a command the plan prints: Azure gives the ID only once the role exists.
func shownRoleID(name string) string {
	return "<id of " + name + ">"
}

// roleByName refuses an az role assignment command whose --role is not a role ID, so the runner never sends Azure a
// role name.
func roleByName(command Command) error {
	if command.Name != azureCLI || !assignmentCommand(command.Args) {
		return nil
	}
	for index, arg := range command.Args {
		value, given := strings.CutPrefix(arg, "--role=")
		if arg == "--role" && index+1 < len(command.Args) {
			value, given = command.Args[index+1], true
		}
		if given && !roleID.MatchString(value) {
			return errors.New("zoorikctl passes Azure roles by ID, and this command names the role \"" + value + "\"")
		}
	}
	return nil
}

func assignmentCommand(args []string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == "role" && args[index+1] == "assignment" {
			return true
		}
	}
	return false
}
