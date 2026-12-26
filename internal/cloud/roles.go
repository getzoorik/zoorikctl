package cloud

import (
	"errors"
	"regexp"
	"slices"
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

	// acrPulling are the built-in roles that pull from a container registry.
	acrPulling = []builtInRole{acrPull, acrPush,
		{Name: "Reader", ID: "acdd72a7-3385-48ef-bd42-f606fba81ae7"},
		{Name: "Contributor", ID: "b24988ac-6180-42a0-ab88-20f7382dd24c"},
		{Name: "Owner", ID: "8e3af657-a8ff-443c-a75c-2fe8c4bcb635"},
		{Name: "Container Registry Repository Reader", ID: "b93aa761-3e63-49ed-ac28-beffa264f7ac"},
		{Name: "Container Registry Repository Writer", ID: "2a1e307c-b015-4ebd-883e-5b7698a07328"},
		{Name: "Container Registry Repository Contributor", ID: "2efddaa5-3f1f-4df3-97df-af3f13818f4c"},
		{Name: "Container Registry Data Importer and Data Reader", ID: "577a9874-89fd-4f24-9dbd-b5034d0ad23a"}}
)

// pullingRole says whether the role ID is a built-in role that pulls from a container registry.
func pullingRole(id string) bool {
	return slices.ContainsFunc(acrPulling, func(role builtInRole) bool { return role.ID == id })
}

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
