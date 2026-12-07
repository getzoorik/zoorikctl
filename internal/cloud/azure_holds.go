package cloud

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	machineHolderRoleDescription = "Lets the zoorik-agent of AKS clusters read the capacity reservation groups of a " +
		"cluster's hold resource group and create, change and delete their members."

	holdsLeft = "the rest is set up without it, and Coral holds no capacity for this cluster's new machines"

	userAssignedIdentity = "UserAssigned"
)

var machineHolderActions = []string{
	"Microsoft.Compute/capacityReservationGroups/read",
	"Microsoft.Compute/capacityReservationGroups/capacityReservations/read",
	"Microsoft.Compute/capacityReservationGroups/capacityReservations/write",
	"Microsoft.Compute/capacityReservationGroups/capacityReservations/delete",
}

var machineHolder = customRole{name: machineHolderRole, description: machineHolderRoleDescription,
	actions: machineHolderActions}

type resourceGroup struct {
	Tags map[string]string `json:"tags"`
}

type linkedMachine struct {
	ID string `json:"id"`
}

type reservationGroup struct {
	VirtualMachinesAssociated []linkedMachine `json:"virtualMachinesAssociated"`
}

type reservationMember struct {
	Name string `json:"name"`
	Sku  struct {
		Capacity int `json:"capacity"`
	} `json:"sku"`
}

type aksControlPlane struct {
	Identity *struct {
		Type                   string `json:"type"`
		UserAssignedIdentities map[string]struct {
			PrincipalID string `json:"principalId"`
		} `json:"userAssignedIdentities"`
	} `json:"identity"`
}

type controlPlaneIdentity struct {
	name      string
	principal string
}

func (c aksControlPlane) userAssigned() []controlPlaneIdentity {
	if c.Identity == nil || !strings.EqualFold(c.Identity.Type, userAssignedIdentity) {
		return nil
	}
	identities := make([]controlPlaneIdentity, 0, len(c.Identity.UserAssignedIdentities))
	for id, identity := range c.Identity.UserAssignedIdentities {
		identities = append(identities, controlPlaneIdentity{name: path.Base(id), principal: identity.PrincipalID})
	}
	sort.Slice(identities, func(i, j int) bool { return identities[i].name < identities[j].name })
	return identities
}

func (c aksControlPlane) kind() string {
	if c.Identity == nil || c.Identity.Type == "" {
		return "a service principal"
	}
	return "a " + strings.ToLower(strings.TrimSuffix(c.Identity.Type, "Assigned")) + "-assigned identity"
}

type grantGap struct {
	missing string
	left    string
}

func (g *grantGap) refuse(why string) string {
	g.missing = why
	return "not granted, as " + why + "; " + g.left
}

func (g *grantGap) skipped() string {
	if g.missing == "" {
		return ""
	}
	return "not granted, as " + g.missing
}

type roleGrant struct {
	role      customRole
	extended  *roleDefinition
	scope     string
	where     string
	defineWhy string
	assignWhy string
}

func roleGrantSteps(runner *Runner, subscription string, chosen azureIdentity, identityShow Command, grant roleGrant,
	gap *grantGap) []Step {
	name := grant.role.name
	ready := func(ctx context.Context) (bool, error) {
		return customRoleReady(ctx, runner, subscription, name, grant.role.actions)
	}
	title := "Define the role \"" + name + "\" in subscription " + subscription
	define := Cmd(azureCLI, "role", "definition", "create", "--subscription", subscription, "--role-definition",
		grant.role.definition(subscription), "-o", "none")
	if grant.extended != nil {
		title = "Make the role \"" + name + "\" assignable in subscription " + subscription
		define = Cmd(azureCLI, "role", "definition", "update", "--role-definition",
			grant.role.extension(*grant.extended, subscription), "-o", "none")
	}
	assign := func(principal, role string) Command {
		return Cmd(azureCLI, "role", "assignment", "create", "--subscription", subscription,
			"--assignee-object-id", principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
			role, "--scope", grant.scope, "-o", "none")
	}
	principal := principalOf(runner, identityShow)
	lookupRole := rememberRole(func(ctx context.Context) (string, error) {
		return grant.role.id(ctx, runner, subscription)
	})
	defineKept, assignKept := "", ""
	return []Step{
		{
			Title:    title,
			Why:      grant.defineWhy,
			Commands: []string{define.String()},
			Check:    ready,
			Apply: func(ctx context.Context, note func(string)) error {
				if defineKept = gap.skipped(); defineKept != "" {
					return nil
				}
				present, err := ready(ctx)
				if err != nil || present {
					return err
				}
				err = runner.Run(ctx, define)
				exists := stderrHas(err, "RoleDefinitionWithSameNameExists")
				switch {
				case stderrHas(err, "AuthorizationFailed"):
					defineKept = gap.refuse("your sign-in may not define the role \"" + name + "\" on the subscription")
					return nil
				case err != nil && !exists:
					return err
				}
				listed, err := roleListed(ctx, note, subscription, ready)
				switch {
				case err != nil:
					return err
				case listed:
					return nil
				case exists:
					defineKept = gap.refuse("a role named \"" + name + "\" is defined in a subscription your sign-in " +
						"cannot list")
					return nil
				}
				return fmt.Errorf("Azure did not list the role %q in subscription %s within %s; run this again",
					name, subscription, crdWait)
			},
			Kept: func() string { return defineKept },
		},
		{
			Title: "Assign \"" + name + "\" to " + chosen.Name + " on " + grant.where,
			Why:   grant.assignWhy,
			Commands: []string{assign(text.OrText(chosen.PrincipalID, "<principal id of "+chosen.Name+">"),
				name).String()},
			Check: func(ctx context.Context) (bool, error) {
				role, err := lookupRole(ctx)
				if err != nil || role == "" {
					return false, err
				}
				id, err := principal(ctx)
				if err != nil || id == "" {
					return false, err
				}
				held, err := holdsRole(ctx, runner, subscription, grant.scope, role, id)
				if NotFound(err) || stderrHas(err, "AuthorizationFailed") {
					return false, nil
				}
				return held, err
			},
			Apply: func(ctx context.Context, note func(string)) error {
				if assignKept = gap.skipped(); assignKept != "" {
					return nil
				}
				id, err := principal(ctx)
				if err != nil {
					return err
				}
				if id == "" {
					return fmt.Errorf("the managed identity %s was not found in %s", chosen.Name, chosen.ResourceGroup)
				}
				note("assigning; Azure can take a few minutes to see a new identity or role")
				done, err := assignWhenListed(ctx, runner, lookupRole, func(role string) Command { return assign(id, role) })
				if stderrHas(err, "AuthorizationFailed") {
					assignKept = gap.refuse("your sign-in may not assign \"" + name + "\" on " + grant.where)
					return nil
				}
				if err != nil {
					return err
				}
				if !done {
					return fmt.Errorf("Azure did not see the identity or the role within %s; run this again", crdWait)
				}
				return nil
			},
			Kept: func() string { return assignKept },
		},
	}
}

func holdGroupName(cluster AzureCluster) string {
	return holdGroupPrefix + cluster.Name
}

func holdScope(cluster AzureCluster) string {
	return "/subscriptions/" + cluster.Subscription + "/resourceGroups/" + holdGroupName(cluster)
}

func holdGroupShow(cluster AzureCluster) Command {
	return Cmd(azureCLI, "group", "show", "--subscription", cluster.Subscription, "--name", holdGroupName(cluster),
		"-o", "json")
}

func reservationGroupShow(cluster AzureCluster, name string) Command {
	return Cmd(azureCLI, "capacity", "reservation", "group", "show", "--subscription", cluster.Subscription,
		"--resource-group", holdGroupName(cluster), "--capacity-reservation-group", name, "-o", "json")
}

func reservationMembers(ctx context.Context, runner *Runner, cluster AzureCluster, name string) (
	[]reservationMember, error) {
	var members []reservationMember
	err := runner.JSON(ctx, Cmd(azureCLI, "capacity", "reservation", "list", "--subscription", cluster.Subscription,
		"--resource-group", holdGroupName(cluster), "--capacity-reservation-group", name, "-o", "json"), &members)
	return members, err
}

func regionZones(ctx context.Context, runner *Runner, location string) ([]string, error) {
	var locations []struct {
		Name                     string `json:"name"`
		AvailabilityZoneMappings []struct {
			LogicalZone string `json:"logicalZone"`
		} `json:"availabilityZoneMappings"`
	}
	if err := runner.JSON(ctx, Cmd(azureCLI, "account", "list-locations", "-o", "json"), &locations); err != nil {
		return nil, err
	}
	var zones []string
	for _, region := range locations {
		if !strings.EqualFold(region.Name, location) {
			continue
		}
		for _, mapping := range region.AvailabilityZoneMappings {
			if mapping.LogicalZone != "" {
				zones = append(zones, mapping.LogicalZone)
			}
		}
	}
	sort.Strings(zones)
	return zones, nil
}

func planHoldsAKS(ctx context.Context, runner *Runner, plan *Plan, agent agentIdentity,
	extended *roleDefinition) (func() bool, bool) {
	cluster := agent.cluster
	subscription, group, location := cluster.Subscription, holdGroupName(cluster), agent.shown.Location
	refused := func() bool { return false }
	var found resourceGroup
	err := runner.JSON(ctx, holdGroupShow(cluster), &found)
	switch {
	case NotFound(err):
	case err != nil:
		plan.block("Azure would not read the resource group "+group+": "+err.Error(),
			"Check that your sign-in may read resource groups in subscription "+subscription+", and run this "+
				"again. Nothing has been changed.")
		return refused, false
	case !taggedFor(tagValue(found.Tags, clusterTag), cluster.ID()):
		plan.note("The resource group " + group + " is not tagged " + clusterTag + "=" + clusterTagValue(cluster.ID()) +
			", so zoorikctl did not create it for this cluster and leaves it alone. Coral holds no capacity for this " +
			"cluster's new machines until it is renamed or deleted and this runs again.")
		return refused, true
	default:
		plan.Found = append(plan.Found, "Resource group "+group+", tagged "+clusterTag+"="+clusterTagValue(cluster.ID()))
	}
	zones, err := regionZones(ctx, runner, location)
	if err != nil {
		plan.block("Azure would not list the zones of region "+location+": "+err.Error(),
			"Check that your `az login` is current, and run this again. Nothing has been changed.")
		return refused, false
	}
	var controlPlane aksControlPlane
	if err := runner.JSON(ctx, agent.showCommand, &controlPlane); err != nil {
		plan.block("Azure would not describe the cluster: "+err.Error(),
			"Check that your `az login` is current and may read "+cluster.ID()+", and run this again. Nothing has "+
				"been changed.")
		return refused, false
	}

	gap := &grantGap{left: holdsLeft}
	plan.Steps = append(plan.Steps, holdResourceGroupStep(runner, cluster, location, gap))
	if len(zones) > 0 {
		plan.Steps = append(plan.Steps, reservationGroupStep(runner, cluster, kube.HoldZonal, location, zones, gap))
	} else {
		plan.Found = append(plan.Found, "Region "+location+" has no zones, so only "+kube.HoldRegional+" is made")
	}
	plan.Steps = append(plan.Steps, reservationGroupStep(runner, cluster, kube.HoldRegional, location, nil, gap))
	plan.Steps = append(plan.Steps, roleGrantSteps(runner, subscription, agent.chosen, agent.show, roleGrant{
		role:     machineHolder,
		extended: extended,
		scope:    holdScope(cluster),
		where:    "resource group " + group,
		defineWhy: "It reads the capacity reservation groups of a cluster's hold resource group and creates, " +
			"changes and deletes their members. It is defined once per subscription and assigned only on the hold " +
			"resource groups of the clusters that use it.",
		assignWhy: "The assignment's scope is the resource group " + group + ", so the identity holds capacity " +
			"only in this cluster's capacity reservation groups.",
	}, gap)...)
	identities := controlPlane.userAssigned()
	for _, identity := range identities {
		plan.Steps = append(plan.Steps, controlPlaneContributorStep(runner, cluster, identity, gap))
	}
	if len(identities) == 0 {
		plan.note("The cluster's control plane signs in with " + controlPlane.kind() + ", so it gets no role on " +
			group + ". AKS links a machine to a capacity reservation group only through a user-assigned control-plane " +
			"identity, so Coral holds no capacity for this cluster's new machines while it has none. zoorikctl " +
			"does not change the cluster's identity.")
	}
	return func() bool { return gap.missing == "" }, true
}

func holdResourceGroupStep(runner *Runner, cluster AzureCluster, location string, gap *grantGap) Step {
	group := holdGroupName(cluster)
	tag := clusterTagValue(cluster.ID())
	create := Cmd(azureCLI, "group", "create", "--subscription", cluster.Subscription, "--name", group, "--location",
		location, "--tags", clusterTag+"="+tag, createdByTag+"="+createdByZoorikctl, "-o", "none")
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, holdGroupShow(cluster))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	kept := ""
	return Step{
		Title: "Create the resource group " + group + " in " + location,
		Why: "Zoorik holds capacity for this cluster's new machines in it before it moves any app. The tag " +
			clusterTag + "=" + tag + " lets disconnect find it.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			if kept = gap.skipped(); kept != "" {
				return nil
			}
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			err = runner.Run(ctx, create)
			if stderrHas(err, "AuthorizationFailed") {
				kept = gap.refuse("your sign-in may not create the resource group " + group)
				return nil
			}
			return err
		},
		Kept: func() string { return kept },
	}
}

func reservationGroupStep(runner *Runner, cluster AzureCluster, name, location string, zones []string,
	gap *grantGap) Step {
	group := holdGroupName(cluster)
	args := []string{"capacity", "reservation", "group", "create", "--subscription", cluster.Subscription,
		"--resource-group", group, "--capacity-reservation-group", name, "--location", location}
	why := "Targeted, so only a machine that names the group uses its capacity. Zoorik holds here the capacity of " +
		"a new machine "
	if len(zones) > 0 {
		args = append(append(args, "--zones"), zones...)
		where := "zone "
		if len(zones) > 1 {
			where = "zones "
		}
		why += "in " + where + strings.Join(zones, ", ") + "."
	} else {
		why += "with no zone."
	}
	create := Cmd(azureCLI, append(args, "--tags", clusterTag+"="+clusterTagValue(cluster.ID()),
		createdByTag+"="+createdByZoorikctl, "-o", "none")...)
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, reservationGroupShow(cluster, name))
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	kept := ""
	return Step{
		Title:    "Create the capacity reservation group " + name + " in " + group,
		Why:      why + " It holds nothing until a run asks.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			if kept = gap.skipped(); kept != "" {
				return nil
			}
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			err = runner.Run(ctx, create)
			if stderrHas(err, "AuthorizationFailed") {
				kept = gap.refuse("your sign-in may not create capacity reservation groups in " + group)
				return nil
			}
			return err
		},
		Kept: func() string { return kept },
	}
}

func controlPlaneContributorStep(runner *Runner, cluster AzureCluster, identity controlPlaneIdentity,
	gap *grantGap) Step {
	group, scope := holdGroupName(cluster), holdScope(cluster)
	assign := Cmd(azureCLI, "role", "assignment", "create", "--subscription", cluster.Subscription,
		"--assignee-object-id", identity.principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
		contributorRoleID, "--scope", scope, "-o", "none")
	held := func(ctx context.Context) (bool, error) {
		held, err := holdsRole(ctx, runner, cluster.Subscription, scope, contributorRoleID, identity.principal)
		if NotFound(err) || stderrHas(err, "AuthorizationFailed") {
			return false, nil
		}
		return held, err
	}
	kept := ""
	return Step{
		Title: "Assign \"Contributor\" to " + identity.name + " on resource group " + group + " only",
		Why: identity.name + " is the cluster's control-plane identity. AKS links a new machine to its capacity " +
			"reservation group with it, and Azure asks it for the right to use the group. The assignment's scope is " +
			"this resource group only.",
		Commands: []string{assign.String()},
		Check:    held,
		Apply: func(ctx context.Context, note func(string)) error {
			if kept = gap.skipped(); kept != "" {
				return nil
			}
			note("assigning; Azure can take a few minutes to see a new resource group")
			done, err := assignWhenListed(ctx, runner, func(context.Context) (string, error) {
				return contributorRoleID, nil
			}, func(string) Command { return assign })
			if stderrHas(err, "AuthorizationFailed") {
				kept = gap.refuse("your sign-in may not assign \"Contributor\" on resource group " + group)
				return nil
			}
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("Azure did not see the resource group %s within %s; run this again", group, crdWait)
			}
			return nil
		},
		Kept: func() string { return kept },
	}
}

func planHoldCleanupAKS(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster) bool {
	subscription, group, scope := cluster.Subscription, holdGroupName(cluster), holdScope(cluster)
	unread := func(what string, err error) bool {
		plan.block("Azure would not read "+what+": "+err.Error(),
			"Check that your sign-in may read "+group+" in subscription "+subscription+", and run this disconnect "+
				"again. Nothing has been changed.")
		return false
	}
	var found resourceGroup
	err := runner.JSON(ctx, holdGroupShow(cluster), &found)
	switch {
	case NotFound(err):
		plan.Found = append(plan.Found, "No resource group "+group)
		return true
	case err != nil:
		return unread("the resource group "+group, err)
	case !taggedFor(tagValue(found.Tags, clusterTag), cluster.ID()):
		plan.note("The resource group " + group + " is not tagged " + clusterTag + "=" + clusterTagValue(cluster.ID()) +
			", so zoorikctl did not create it for this cluster; it is left alone.")
		return true
	}
	plan.Found = append(plan.Found, "Resource group "+group+", tagged "+clusterTag+"="+clusterTagValue(cluster.ID()))

	stays := 0
	for _, name := range kube.HoldNames {
		var shown reservationGroup
		err := runner.JSON(ctx, reservationGroupShow(cluster, name), &shown)
		if NotFound(err) {
			continue
		}
		if err != nil {
			return unread("the capacity reservation group "+name, err)
		}
		members, err := reservationMembers(ctx, runner, cluster, name)
		if err != nil {
			return unread("the members of "+name, err)
		}
		plan.Found = append(plan.Found, fmt.Sprintf("Capacity reservation group %s, with %d member(s) and %d linked "+
			"machine(s)", name, len(members), len(shown.VirtualMachinesAssociated)))
		if slices.ContainsFunc(members, func(member reservationMember) bool { return member.Sku.Capacity > 0 }) {
			plan.EndHolds = append(plan.EndHolds, endHoldsStep(runner, cluster, name, members))
		}
		if linked := len(shown.VirtualMachinesAssociated); linked > 0 {
			stays++
			plan.note(fmt.Sprintf("The capacity reservation group %s stays, with its node class and node pool: %d "+
				"machine(s) are linked to it. Its members are set to 0, so it holds nothing.", name, linked))
			continue
		}
		plan.Steps = append(plan.Steps, reservationGroupRemovalStep(runner, cluster, name, members))
	}

	holders, err := roleAssignmentsAt(ctx, runner, subscription, scope, machineHolderRole, "")
	if err != nil {
		return unread("the role assignments on "+group, err)
	}
	if len(holders) > 0 {
		plan.Found = append(plan.Found, fmt.Sprintf("%d assignment(s) of \"%s\" on %s", len(holders),
			machineHolderRole, group))
		plan.Steps = append(plan.Steps, holderAssignmentRemovalStep(runner, cluster, holders))
	}
	switch {
	case stays > 0:
		plan.note("The resource group " + group + " stays with the capacity reservation groups that have linked " +
			"machines, and so does the control-plane identity's role on it.")
	case tagValue(found.Tags, createdByTag) != createdByZoorikctl:
		plan.note("The resource group " + group + " is not tagged " + createdByTag + "=" + createdByZoorikctl +
			", so it stays: remove it where you made it.")
	default:
		contributors, err := assignmentsOf(ctx, runner, subscription, scope, contributorRoleID)
		if err != nil {
			return unread("the role assignments on "+group, err)
		}
		if len(contributors) > 0 {
			ids := make([]string, 0, len(contributors))
			for _, assignment := range contributors {
				ids = append(ids, assignment.ID)
			}
			plan.Steps = append(plan.Steps, contributorRemovalStep(runner, cluster, ids))
		}
		plan.Steps = append(plan.Steps, holdResourceGroupRemovalStep(runner, cluster))
	}
	return true
}

func endHoldsStep(runner *Runner, cluster AzureCluster, name string, atPlan []reservationMember) Step {
	group := holdGroupName(cluster)
	zero := func(member string) Command {
		return Cmd(azureCLI, "capacity", "reservation", "update", "--subscription", cluster.Subscription,
			"--resource-group", group, "--capacity-reservation-group", name, "--capacity-reservation-name", member,
			"--capacity", "0", "-o", "none")
	}
	held := func(ctx context.Context) ([]string, error) {
		members, err := reservationMembers(ctx, runner, cluster, name)
		if NotFound(err) {
			return nil, nil
		}
		var names []string
		for _, member := range members {
			if member.Sku.Capacity > 0 {
				names = append(names, member.Name)
			}
		}
		return names, err
	}
	var commands []string
	for _, member := range atPlan {
		if member.Sku.Capacity > 0 {
			commands = append(commands, zero(member.Name).String())
		}
	}
	return Step{
		Title: "End the holds in the capacity reservation group " + name,
		Why: "Each member's capacity goes to 0, so the group holds nothing for this cluster. A machine linked to it " +
			"keeps running.",
		Commands: commands,
		Check: func(ctx context.Context) (bool, error) {
			names, err := held(ctx)
			return err == nil && len(names) == 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			names, err := held(ctx)
			if err != nil {
				return err
			}
			for _, member := range names {
				if err := runner.Run(ctx, zero(member)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func reservationGroupRemovalStep(runner *Runner, cluster AzureCluster, name string,
	atPlan []reservationMember) Step {
	group := holdGroupName(cluster)
	removeMember := func(member string) Command {
		return Cmd(azureCLI, "capacity", "reservation", "delete", "--subscription", cluster.Subscription,
			"--resource-group", group, "--capacity-reservation-group", name, "--capacity-reservation-name", member,
			"--yes", "-o", "none")
	}
	removeGroup := Cmd(azureCLI, "capacity", "reservation", "group", "delete", "--subscription",
		cluster.Subscription, "--resource-group", group, "--capacity-reservation-group", name, "--yes", "-o", "none")
	commands := make([]string, 0, len(atPlan)+1)
	for _, member := range atPlan {
		commands = append(commands, removeMember(member.Name).String())
	}
	commands = append(commands, removeGroup.String())
	gone := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, reservationGroupShow(cluster, name))
		if NotFound(err) {
			return true, nil
		}
		return false, err
	}
	kept := ""
	return Step{
		Title: "Delete the capacity reservation group " + name + " from " + group,
		Why: "Zoorik held capacity for this cluster's new machines in it, and no machine is linked to it. Its " +
			"members go first, as Azure deletes a group only once it has none.",
		Commands: commands,
		Check: func(ctx context.Context) (bool, error) {
			if kept != "" {
				return true, nil
			}
			return gone(ctx)
		},
		Apply: func(ctx context.Context, note func(string)) error {
			var shown reservationGroup
			err := runner.JSON(ctx, reservationGroupShow(cluster, name), &shown)
			if NotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			if linked := len(shown.VirtualMachinesAssociated); linked > 0 {
				kept = fmt.Sprintf("it stays: %d machine(s) are linked to it now", linked)
				return nil
			}
			members, err := reservationMembers(ctx, runner, cluster, name)
			if err != nil {
				return err
			}
			for _, member := range members {
				if err := runner.Run(ctx, removeMember(member.Name)); err != nil && !NotFound(err) {
					return err
				}
			}
			return runner.Run(ctx, removeGroup)
		},
		Kept: func() string { return kept },
	}
}

func holderAssignmentRemovalStep(runner *Runner, cluster AzureCluster, idsAtPlan []string) Step {
	group, scope := holdGroupName(cluster), holdScope(cluster)
	assigned := func(ctx context.Context) ([]string, error) {
		ids, err := roleAssignmentsAt(ctx, runner, cluster.Subscription, scope, machineHolderRole, "")
		if NotFound(err) {
			return nil, nil
		}
		return ids, err
	}
	cleanup := &lockedCleanup{what: "The \"" + machineHolderRole + "\" role assignments on resource group " + group}
	return Step{
		Title: "Remove the \"" + machineHolderRole + "\" assignments on resource group " + group,
		Why: "Each let an identity change the capacity reservations in " + group + "; they were made for the " +
			"agent.",
		Commands: []string{unassignCommand(cluster.Subscription, idsAtPlan).String()},
		Check: func(ctx context.Context) (bool, error) {
			ids, err := assigned(ctx)
			return err == nil && len(ids) == 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			ids, err := assigned(ctx)
			if err != nil || len(ids) == 0 {
				return err
			}
			return cleanup.run(ctx, runner, unassignCommand(cluster.Subscription, ids))
		},
		Kept:     cleanup.kept,
		Leftover: cleanup.leftover,
	}
}

func contributorRemovalStep(runner *Runner, cluster AzureCluster, idsAtPlan []string) Step {
	group, scope := holdGroupName(cluster), holdScope(cluster)
	assigned := func(ctx context.Context) ([]string, error) {
		assignments, err := assignmentsOf(ctx, runner, cluster.Subscription, scope, contributorRoleID)
		if NotFound(err) {
			return nil, nil
		}
		ids := make([]string, 0, len(assignments))
		for _, assignment := range assignments {
			ids = append(ids, assignment.ID)
		}
		return ids, err
	}
	cleanup := &lockedCleanup{what: "The \"Contributor\" role assignments on resource group " + group}
	return Step{
		Title: "Remove the \"Contributor\" assignments on resource group " + group,
		Why: "They let the cluster's control-plane identity link machines to the capacity reservation groups, which " +
			"are gone.",
		Commands: []string{unassignCommand(cluster.Subscription, idsAtPlan).String()},
		Check: func(ctx context.Context) (bool, error) {
			ids, err := assigned(ctx)
			return err == nil && len(ids) == 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			ids, err := assigned(ctx)
			if err != nil || len(ids) == 0 {
				return err
			}
			return cleanup.run(ctx, runner, unassignCommand(cluster.Subscription, ids))
		},
		Kept:     cleanup.kept,
		Leftover: cleanup.leftover,
	}
}

func holdResourceGroupRemovalStep(runner *Runner, cluster AzureCluster) Step {
	group := holdGroupName(cluster)
	remove := Cmd(azureCLI, "group", "delete", "--subscription", cluster.Subscription, "--name", group, "--yes",
		"-o", "none")
	gone := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, holdGroupShow(cluster))
		if NotFound(err) {
			return true, nil
		}
		return false, err
	}
	kept := ""
	cleanup := &lockedCleanup{what: "The resource group " + group}
	return Step{
		Title: "Delete the resource group " + group,
		Why: "zoorikctl created it for this cluster's held capacity, tagged " + clusterTag + "=" +
			clusterTagValue(cluster.ID()) + " and " + createdByTag + "=" + createdByZoorikctl + ". It is deleted only " +
			"while it holds nothing.",
		Commands: []string{remove.String()},
		Check: func(ctx context.Context) (bool, error) {
			if kept != "" {
				return true, nil
			}
			return gone(ctx)
		},
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := gone(ctx)
			if err != nil || present {
				return err
			}
			var resources []struct {
				ID string `json:"id"`
			}
			if err := runner.JSON(ctx, Cmd(azureCLI, "resource", "list", "--subscription", cluster.Subscription,
				"--resource-group", group, "-o", "json"), &resources); err != nil {
				return err
			}
			if len(resources) > 0 {
				kept = fmt.Sprintf("it stays: it still holds %d resource(s)", len(resources))
				return nil
			}
			return cleanup.run(ctx, runner, remove)
		},
		Kept: func() string {
			if left := cleanup.kept(); left != "" {
				return left
			}
			return kept
		},
		Leftover: cleanup.leftover,
	}
}
