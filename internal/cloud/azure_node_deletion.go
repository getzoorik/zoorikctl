package cloud

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	enableOIDCIssuerFlag = "--enable-oidc-issuer"

	enableWorkloadIdentityFlag = "--enable-workload-identity"

	managedIdentityPrincipal = "ServicePrincipal"

	nodeManagerRoleDescription = "Lets the zoorik-agent of one AKS cluster read its agent pools and delete " +
		"specific machines it has already drained. It cannot create, change or resize a pool."

	offerReaderRoleDescription = "Lets the zoorik-agent of AKS clusters read the machine sizes a subscription can " +
		"buy in a region, the compute quotas and their use and spot placement scores, and ask Azure Policy whether " +
		"a size is allowed. It changes nothing."

	offerReaderReads = "read the machine sizes on offer, the compute quotas and their use and spot placement " +
		"scores, and ask Azure Policy whether a size is allowed"

	offerReaderDefineWhy = "It reads the machine sizes the subscription can buy in a region, the compute quotas and " +
		"their use and spot placement scores, and asks Azure Policy whether a size is allowed, before Zoorik plans " +
		"new machines. It changes nothing. It is defined once per subscription."

	offerReaderAssignWhy = "Azure offers these reads only on the subscription, so the assignment is on the " +
		"subscription. It changes nothing."

	offersLeft = "the rest is set up without it, and Coral plans new machines from its own catalogue of sizes"

	clusterReaderRoleDescription = "Lets the zoorik-agent of one AKS cluster read that cluster. It changes nothing."
)

var assignmentRetryMarkers = []string{"PrincipalNotFound", "RoleDefinitionDoesNotExist", "doesn't exist"}

var nodeManagerActions = []string{
	"Microsoft.ContainerService/managedClusters/read",
	"Microsoft.ContainerService/managedClusters/agentPools/read",
	"Microsoft.ContainerService/managedClusters/agentPools/machines/read",
	"Microsoft.ContainerService/managedClusters/agentPools/deleteMachines/action",
	"Microsoft.Authorization/permissions/read",
}

var clusterReaderActions = []string{"Microsoft.ContainerService/managedClusters/read"}

var offerReaderActions = []string{
	"Microsoft.Compute/skus/read",
	"Microsoft.Compute/locations/usages/read",
	"Microsoft.Compute/locations/placementScores/generate/action",
	"Microsoft.PolicyInsights/checkPolicyRestrictions/read",
}

type readerRole struct {
	name  string
	reads string
}

var legacyReaderRoles = []readerRole{
	{spotQuotaRole, "read the spot vCPU quota and the other compute quotas and usage"},
	{spotCapacityRole, "read spot vCPU quotas and spot placement scores"},
}

type azureIdentity struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	ResourceGroup string            `json:"resourceGroup"`
	ClientID      string            `json:"clientId"`
	PrincipalID   string            `json:"principalId"`
	Tags          map[string]string `json:"tags"`
}

type federatedCredential struct {
	Name    string `json:"name"`
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

type roleAssignment struct {
	ID               string `json:"id"`
	PrincipalID      string `json:"principalId"`
	PrincipalType    string `json:"principalType"`
	Scope            string `json:"scope"`
	Description      string `json:"description"`
	RoleDefinitionID string `json:"roleDefinitionId"`
}

type rolePermission struct {
	Actions        []string `json:"actions"`
	NotActions     []string `json:"notActions"`
	DataActions    []string `json:"dataActions"`
	NotDataActions []string `json:"notDataActions"`
}

type roleDefinition struct {
	ID               string           `json:"id"`
	AssignableScopes []string         `json:"assignableScopes"`
	Permissions      []rolePermission `json:"permissions"`
}

func (d roleDefinition) only(allowed []string, allowedData ...string) bool {
	var actions, data, others []string
	for _, permission := range d.Permissions {
		actions = append(actions, permission.Actions...)
		data = append(data, permission.DataActions...)
		others = append(others, permission.NotActions...)
		others = append(others, permission.NotDataActions...)
	}
	return len(others) == 0 && sameSet(actions, allowed) && sameSet(data, allowedData)
}

func (d roleDefinition) allows() string {
	var actions, notActions, dataActions, notDataActions []string
	for _, permission := range d.Permissions {
		actions = append(actions, permission.Actions...)
		notActions = append(notActions, permission.NotActions...)
		dataActions = append(dataActions, permission.DataActions...)
		notDataActions = append(notDataActions, permission.NotDataActions...)
	}
	parts := []string{"actions [" + strings.Join(actions, ", ") + "]"}
	for _, extra := range []struct {
		label  string
		listed []string
	}{{"not-actions", notActions}, {"data actions", dataActions}, {"not-data-actions", notDataActions}} {
		if len(extra.listed) > 0 {
			parts = append(parts, extra.label+" ["+strings.Join(extra.listed, ", ")+"]")
		}
	}
	return strings.Join(parts, ", ")
}

// customRole is a role zoorikctl defines once per subscription. allows says what it lets an identity do.
type customRole struct {
	name        string
	description string
	actions     []string
	dataActions []string
	allows      string
}

var (
	nodeManager = customRole{name: nodeManagerRole, description: nodeManagerRoleDescription,
		actions: nodeManagerActions, allows: "read the cluster, its agent pools and their machines, and delete " +
			"named machines"}

	offerReader = customRole{name: offerReaderRole, description: offerReaderRoleDescription,
		actions: offerReaderActions}

	clusterReader = customRole{name: clusterReaderRole, description: clusterReaderRoleDescription,
		actions: clusterReaderActions, allows: "read the cluster"}
)

func (r customRole) document(scopes []string) map[string]any {
	return map[string]any{
		"Name":             r.name,
		"IsCustom":         true,
		"Description":      r.description,
		"Actions":          append([]string{}, r.actions...),
		"NotActions":       []string{},
		"DataActions":      append([]string{}, r.dataActions...),
		"NotDataActions":   []string{},
		"AssignableScopes": scopes,
	}
}

func (r customRole) definition(subscription string) string {
	return compactJSON(r.document([]string{"/subscriptions/" + subscription}))
}

func (r customRole) extension(existing roleDefinition, subscription string) string {
	document := r.document(append(append([]string{}, existing.AssignableScopes...), "/subscriptions/"+subscription))
	document["Id"] = existing.ID
	document["RoleName"] = r.name
	return compactJSON(document)
}

func (r customRole) id(ctx context.Context, runner *Runner, subscription string) (string, error) {
	return customRoleID(ctx, runner, subscription, r.name, r.actions, r.dataActions...)
}

// agentIdentity is the managed identity the agent signs in with. module is set when a Terraform module made it: then
// steps change none of its rights, and held lists the ones connect only checks.
type agentIdentity struct {
	cluster  AzureCluster
	location string
	chosen   azureIdentity
	show     Command
	steps    []Step
	module   bool
	held     []Held
}

func agentIdentityAKS(ctx context.Context, runner *Runner, plan *Plan, input Input, p purpose) (agentIdentity, bool) {
	cluster, shown, showCommand, ok := signInAKS(ctx, runner, plan, input, p)
	if !ok {
		return agentIdentity{}, false
	}
	subscription := cluster.Subscription
	issuer := shown.issuer()
	plan.Found = append(plan.Found, "Workload identity "+onOff(shown.workloadIdentity())+", OIDC issuer "+
		text.OrText(issuer, "off"))
	trusting := issuer != "" && shown.workloadIdentity()
	if !trusting {
		help, _ := runner.Output(ctx, Cmd(azureCLI, "aks", "update", "--help"))
		if !strings.Contains(string(help), enableWorkloadIdentityFlag) {
			plan.block("This Azure CLI cannot turn on workload identity: `az aks update` has no "+
				enableWorkloadIdentityFlag+".", azureUpgrade()+" and run this again. Nothing has been changed.")
			return agentIdentity{}, false
		}
	}

	var identities []azureIdentity
	if err := runner.JSON(ctx, Cmd(azureCLI, "identity", "list", "--subscription", subscription, "-o", "json"),
		&identities); err != nil {
		plan.block("Azure would not list the managed identities of subscription "+subscription+": "+err.Error(),
			"Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return agentIdentity{}, false
	}
	name := boundedName(agentIdentityPrefix, cluster.Name, azureIdentityNameLimit)
	chosen := azureIdentity{Name: name, ResourceGroup: cluster.ResourceGroup}
	own, ownFound := findIdentity(identities, name, cluster.ResourceGroup)
	reused := false
	if issuer != "" {
		trusted, found, passed := trustedIdentity(ctx, runner, cluster, issuer, identities, input.Occupant, p.gives)
		plan.Found = append(plan.Found, passed...)
		if found {
			chosen, reused = trusted, true
			plan.Found = append(plan.Found, "Managed identity "+trusted.Name+" in "+trusted.ResourceGroup+
				" already trusts "+kube.AgentNamespace+"/"+kube.AgentServiceAccount+" on this cluster, and nothing else")
		}
	}
	if !reused && ownFound {
		if !ownIdentityUsable(ctx, runner, plan, cluster, own, issuer, p.gives) {
			return agentIdentity{}, false
		}
		chosen = own
	}

	identityShow := Cmd(azureCLI, "identity", "show", "--subscription", subscription, "--resource-group",
		chosen.ResourceGroup, "--name", chosen.Name, "-o", "json")
	agent := agentIdentity{cluster: cluster, location: shown.Location, chosen: chosen, show: identityShow,
		module: tagValue(chosen.Tags, createdByTag) == createdByTerraform}
	if agent.module {
		plan.Module = chosen.Name
		plan.Found = append(plan.Found, "Managed identity "+chosen.Name+" is tagged "+createdByTag+"="+
			createdByTerraform+", so its rights are the Terraform module's and zoorikctl changes none of them")
	}
	if !trusting {
		agent.steps = append(agent.steps, workloadIdentityStep(runner, cluster, shown, showCommand))
	}
	switch credential := federatedCredentialStep(runner, cluster, chosen, issuer, showCommand); {
	case reused:
	case agent.module:
		agent.held = append(agent.held, heldBy(credential, "the federated credential "+agentCredentialName+" for "+
			kube.AgentNamespace+"/"+kube.AgentServiceAccount, moduleApply))
	default:
		agent.steps = append(agent.steps, identityStep(runner, cluster, chosen, shown.Location, identityShow),
			credential)
	}
	return agent, true
}

// grant adds a right of the identity to the plan: a step to make, or, on a Terraform module's identity, a right to
// check, which fix adds.
func (a agentIdentity) grant(plan *Plan, step Step, what, fix string) {
	if a.module {
		plan.Held = append(plan.Held, heldBy(step, what, fix))
		return
	}
	plan.Steps = append(plan.Steps, step)
}

func (a agentIdentity) bind(runner *Runner) func(ctx context.Context) (Binding, error) {
	return func(ctx context.Context) (Binding, error) {
		var bound azureIdentity
		if err := runner.JSON(ctx, a.show, &bound); err != nil {
			return Binding{}, err
		}
		if bound.ClientID == "" {
			return Binding{}, fmt.Errorf("Azure reports no client id for the managed identity %s", a.chosen.Name)
		}
		return Binding{Identity: bound.ClientID, Via: ViaAzureWorkloadIdentity, Annotate: true}, nil
	}
}

func PlanNodeDeletionAKS(ctx context.Context, runner *Runner, input Input) NodeDeletion {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: PermissionTitle, Credential: "your Azure CLI sign-in (az)"}
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksNodeDeletion)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	cluster, chosen, identityShow := agent.cluster, agent.chosen, agent.show
	subscription := cluster.Subscription
	if agent.module {
		plan.Steps, plan.Held = agent.steps, agent.held
		agent.grant(&plan, roleAssignmentStep(runner, cluster, chosen, identityShow), "node removal: \""+
			nodeManagerRole+"\" on "+cluster.Name, moduleApply)
		agent.grant(&plan, offerReaderAssignmentStep(runner, cluster, chosen, identityShow, func() string {
			return ""
		}), "machine offers: \""+offerReaderRole+"\" on subscription "+subscription, moduleApply)
		return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}
	}

	extended, ok := roleToDefine(ctx, runner, &plan, subscription, nodeManager)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	offersExtended, ok := roleToDefine(ctx, runner, &plan, subscription, offerReader)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	legacy := map[string][]string{}
	for _, role := range legacyNodeRemovalRoles {
		if chosen.PrincipalID == "" {
			break
		}
		ids, err := roleAssignmentsOn(ctx, runner, cluster, role, chosen.PrincipalID)
		if err != nil {
			plan.block("Azure would not list the role assignments on "+cluster.ID()+": "+err.Error(),
				"Check that your sign-in may read them, and run this again. Nothing has been changed.")
			return NodeDeletion{Plan: plan}
		}
		if len(ids) > 0 {
			legacy[role] = ids
			plan.Found = append(plan.Found, chosen.Name+" holds \""+role+"\" on "+cluster.Name+"; \""+
				nodeManagerRole+"\" replaces it")
		}
	}

	plan.note("The identity below may read this cluster, its agent pools and their machines, and delete a named " +
		"machine of one of its agent pools. It cannot create, change or resize a pool. On the subscription it may " +
		"only " + offerReaderReads + ".")

	plan.Steps = append(plan.Steps, agent.steps...)
	plan.Steps = append(plan.Steps, roleDefinitionStep(runner, subscription, nodeManager, extended),
		roleAssignmentStep(runner, cluster, chosen, identityShow))
	for _, role := range legacyNodeRemovalRoles {
		if ids := legacy[role]; len(ids) > 0 {
			plan.Steps = append(plan.Steps, legacyAssignmentRemovalStep(runner, cluster, chosen, identityShow, role, ids))
		}
	}
	plan.Steps = append(plan.Steps, offerReaderSteps(runner, cluster, chosen, identityShow, offersExtended)...)
	if chosen.PrincipalID != "" && !legacyReaderRemoval(ctx, runner, &plan, cluster, []string{chosen.PrincipalID}) {
		return NodeDeletion{Plan: plan}
	}

	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}
}

func planCleanupAKS(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster, shown aksCluster) {
	subscription, group := cluster.Subscription, cluster.ResourceGroup

	var holders []string
	var unassign []Step
	for _, role := range append([]string{nodeManagerRole}, legacyNodeRemovalRoles...) {
		assignments, err := assignmentsAt(ctx, runner, subscription, cluster.ID(), role)
		if err != nil {
			plan.block("Azure would not list the role assignments on "+cluster.ID()+": "+err.Error(),
				"Check that your sign-in may read them, and run this disconnect again. Nothing has been changed.")
			return
		}
		ids := make([]string, 0, len(assignments))
		for _, assignment := range assignments {
			ids = append(ids, assignment.ID)
			holders = append(holders, assignment.PrincipalID)
		}
		if len(ids) > 0 {
			plan.Found = append(plan.Found, fmt.Sprintf("%d assignment(s) of \"%s\" on %s", len(ids), role,
				cluster.Name))
		} else if role != nodeManagerRole {
			continue
		}
		unassign = append(unassign, assignmentRemovalStep(runner, cluster, role, ids))
	}
	for _, read := range append([]readerRole{{offerReaderRole, offerReaderReads}}, legacyReaderRoles...) {
		held, err := subscriptionAssignments(ctx, runner, subscription, read.name, holders)
		if err != nil {
			plan.block("Azure would not list the role assignments on subscription "+subscription+": "+err.Error(),
				"Check that your sign-in may read them, and run this disconnect again. Nothing has been changed.")
			return
		}
		if len(held) > 0 {
			plan.Found = append(plan.Found, fmt.Sprintf("%d assignment(s) of \"%s\" on subscription %s held by the "+
				"agent's identity", len(held), read.name, subscription))
			plan.Steps = append(plan.Steps, subscriptionAssignmentRemovalStep(runner, subscription, read.name,
				read.reads, holders, held))
		}
	}
	plan.Steps = append(plan.Steps, unassign...)
	if !planGuardCleanupAKS(ctx, runner, plan, cluster) {
		return
	}

	name := boundedName(agentIdentityPrefix, cluster.Name, azureIdentityNameLimit)
	identityShow := Cmd(azureCLI, "identity", "show", "--subscription", subscription, "--resource-group", group,
		"--name", name, "-o", "json")
	var found azureIdentity
	err := runner.JSON(ctx, identityShow, &found)
	switch {
	case NotFound(err):
		plan.Found = append(plan.Found, "No managed identity "+name+" in "+group)
	case err != nil:
		plan.block("Azure would not read the managed identity "+name+": "+err.Error(),
			"Check that your sign-in may read managed identities in "+group+", and run this disconnect again. "+
				"Nothing has been changed.")
		return
	case !taggedFor(tagValue(found.Tags, clusterTag), cluster.ID()):
		plan.note("Managed identity " + name + " is not tagged " + clusterTag + "=" + clusterTagValue(cluster.ID()) +
			", so zoorikctl did not create it for this cluster; it is left alone.")
	case tagValue(found.Tags, createdByTag) != createdByZoorikctl:
		plan.note("Managed identity " + name + " is not tagged " + createdByTag + "=" + createdByZoorikctl + ", so it " +
			"stays, without Zoorik's role: remove it where you made it.")
	default:
		plan.Found = append(plan.Found, "Managed identity "+name+" in "+group+", tagged "+clusterTag+"="+
			clusterTagValue(cluster.ID()))
		plan.Steps = append(plan.Steps, ownIdentityRemoval(runner, cluster, name, identityShow)...)
	}
	for _, role := range append(append([]string{nodeManagerRole}, legacyNodeRemovalRoles...), offerReaderRole,
		spotQuotaRole, spotCapacityRole, clusterReaderRole) {
		definitions, err := customRoles(ctx, runner, subscription, role)
		if err != nil {
			plan.block("Azure would not list the role \""+role+"\": "+err.Error(),
				"Check that your sign-in may read role definitions in subscription "+subscription+", and run this "+
					"disconnect again. Nothing has been changed.")
			return
		}
		if len(definitions) == 0 {
			continue
		}
		if others := otherAssignments(ctx, runner, cluster, definitions, holders); others > 0 {
			plan.note(fmt.Sprintf("The role \"%s\" stays: %d other assignment(s) in subscription %s still use it.",
				role, others, subscription))
			continue
		}
		plan.Found = append(plan.Found, "The role \""+role+"\", defined for subscription "+subscription)
		plan.Steps = append(plan.Steps, roleRemovalStep(runner, subscription, role))
	}
	if shown.napOn() {
		plan.note("Workload identity, the OIDC issuer and Node Auto Provisioning stay on, so a cluster autoscaler " +
			"connect turned off stays off.")
	} else {
		plan.note("Workload identity and the OIDC issuer stay on.")
	}
}

func otherAssignments(ctx context.Context, runner *Runner, cluster AzureCluster, definitions []roleDefinition,
	holders []string) int {
	others := 0
	for _, definition := range definitions {
		var assignments []roleAssignment
		if runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", cluster.Subscription,
			"--role", definition.ID, "--all", "--fill-principal-name", "false", "-o", "json"), &assignments) != nil {
			return 0
		}
		for _, assignment := range assignments {
			if !strings.EqualFold(assignment.Scope, cluster.ID()) && !stringList(holders).has(assignment.PrincipalID) {
				others++
			}
		}
	}
	return others
}

func subscriptionAssignments(ctx context.Context, runner *Runner, subscription, role string, holders []string) (
	[]string, error) {
	if len(holders) == 0 {
		return nil, nil
	}
	assignments, err := assignmentsAt(ctx, runner, subscription, "/subscriptions/"+subscription, role)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, assignment := range assignments {
		if stringList(holders).has(assignment.PrincipalID) {
			ids = append(ids, assignment.ID)
		}
	}
	return ids, nil
}

func subscriptionAssignmentRemovalStep(runner *Runner, subscription, role, reads string,
	holders, idsAtPlan []string) Step {
	assigned := func(ctx context.Context) ([]string, error) {
		return subscriptionAssignments(ctx, runner, subscription, role, holders)
	}
	cleanup := &lockedCleanup{what: "The \"" + role + "\" role assignment of the agent's identity on " +
		"subscription " + subscription}
	return Step{
		Title: "Remove the \"" + role + "\" assignment of the agent's identity on subscription " + subscription,
		Why: "It let the identity " + reads + " in this subscription; it was made for the agent. Other clusters' " +
			"assignments of the role stay.",
		Commands: []string{unassignCommand(subscription, idsAtPlan).String()},
		Check: func(ctx context.Context) (bool, error) {
			ids, err := assigned(ctx)
			return err == nil && len(ids) == 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			ids, err := assigned(ctx)
			if err != nil || len(ids) == 0 {
				return err
			}
			return cleanup.run(ctx, runner, unassignCommand(subscription, ids))
		},
		Kept:     cleanup.kept,
		Leftover: cleanup.leftover,
	}
}

func legacyReaderRemoval(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster,
	holders []string) bool {
	subscription := cluster.Subscription
	for _, read := range legacyReaderRoles {
		held, err := subscriptionAssignments(ctx, runner, subscription, read.name, holders)
		if err != nil {
			plan.block("Azure would not list the role assignments on subscription "+subscription+": "+err.Error(),
				"Check that your sign-in may read them, and run this again. Nothing has been changed.")
			return false
		}
		if len(held) > 0 {
			plan.Found = append(plan.Found, "The agent's identity holds \""+read.name+"\" on subscription "+
				subscription+"; \""+offerReaderRole+"\" replaces it")
			plan.Steps = append(plan.Steps, subscriptionAssignmentRemovalStep(runner, subscription, read.name,
				read.reads, holders, held))
		}
		definitions, err := customRoles(ctx, runner, subscription, read.name)
		if err != nil {
			plan.block("Azure would not list the role \""+read.name+"\": "+err.Error(),
				"Check that your sign-in may read role definitions in subscription "+subscription+", and run this "+
					"again. Nothing has been changed.")
			return false
		}
		if len(definitions) > 0 && otherAssignments(ctx, runner, cluster, definitions, holders) == 0 {
			plan.Steps = append(plan.Steps, roleRemovalStep(runner, subscription, read.name))
		}
	}
	return true
}

func roleRemovalStep(runner *Runner, subscription, role string) Step {
	kept := ""
	var left *Leftover
	remove := Cmd(azureCLI, "role", "definition", "delete", "--subscription", subscription, "--name", role,
		"--scope", "/subscriptions/"+subscription)
	defined := func(ctx context.Context) (bool, error) {
		definitions, err := customRoles(ctx, runner, subscription, role)
		return len(definitions) > 0, err
	}
	return Step{
		Title:    "Delete the role \"" + role + "\"",
		Why:      "zoorikctl defined it for the agent. Azure keeps it while anything is still assigned it.",
		Commands: []string{remove.String()},
		Check: func(ctx context.Context) (bool, error) {
			if kept != "" {
				return true, nil
			}
			present, err := defined(ctx)
			return err == nil && !present, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := defined(ctx)
			if err != nil || !present {
				return err
			}
			err = runner.Run(ctx, remove)
			switch {
			case stderrHas(err, "RoleDefinitionHasAssignments"):
				kept = "it stays, as something is still assigned it"
				return nil
			case stderrHas(err, "AuthorizationFailed"):
				kept = "it stays, as your sign-in may not delete it in every scope it can be assigned in"
				return nil
			case stderrHas(err, lockMarker):
				left = &Leftover{What: "The role definition \"" + role + "\" in subscription " + subscription,
					Lock: lockedScope(err), Command: remove.String()}
				kept = "left in place: " + left.Lock + " has a delete lock (see the end of this run)"
				return nil
			}
			return err
		},
		Kept:     func() string { return kept },
		Leftover: func() *Leftover { return left },
	}
}

func assignmentRemovalStep(runner *Runner, cluster AzureCluster, role string, idsAtPlan []string) Step {
	assigned := func(ctx context.Context) ([]string, error) {
		return roleAssignmentsOn(ctx, runner, cluster, role, "")
	}
	shown := idsAtPlan
	if len(shown) == 0 {
		shown = []string{"<assignment ids>"}
	}
	allows := "delete machines of this cluster's agent pools"
	if role == legacyNodeRemovalRoles[1] {
		allows += " and change those pools"
	}
	cleanup := &lockedCleanup{what: "The \"" + role + "\" role assignments on " + cluster.Name}
	return Step{
		Title: "Remove the \"" + role + "\" assignments on " + cluster.Name,
		Why: "Each lets an identity " + allows + "; they were made for the agent. An identity zoorikctl reused " +
			"keeps everything else it holds.",
		Commands: []string{unassignCommand(cluster.Subscription, shown).String()},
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

func unassignCommand(subscription string, ids []string) Command {
	args := append([]string{"role", "assignment", "delete", "--subscription", subscription, "--ids"}, ids...)
	return Cmd(azureCLI, append(args, "-o", "none")...)
}

func ownIdentityRemoval(runner *Runner, cluster AzureCluster, name string, identityShow Command) []Step {
	subscription, group := cluster.Subscription, cluster.ResourceGroup
	credentialDelete := Cmd(azureCLI, "identity", "federated-credential", "delete", "--subscription", subscription,
		"--resource-group", group, "--identity-name", name, "--name", agentCredentialName, "--yes")
	credentialGone := func(ctx context.Context) (bool, error) {
		credentials, err := federatedCredentials(ctx, runner, subscription, group, name)
		if NotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		for _, credential := range credentials {
			if credential.Name == agentCredentialName {
				return false, nil
			}
		}
		return true, nil
	}
	identityDelete := Cmd(azureCLI, "identity", "delete", "--subscription", subscription, "--resource-group", group,
		"--name", name)
	identityGone := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, identityShow)
		if NotFound(err) {
			return true, nil
		}
		return false, err
	}
	return []Step{
		{
			Title:    "Remove the federated credential " + agentCredentialName + " from " + name,
			Why:      "It let " + kube.AgentNamespace + "/" + kube.AgentServiceAccount + " sign in as " + name + ".",
			Commands: []string{credentialDelete.String()},
			Check:    credentialGone,
			Apply: func(ctx context.Context, note func(string)) error {
				gone, err := credentialGone(ctx)
				if err != nil || gone {
					return err
				}
				return runner.Run(ctx, credentialDelete)
			},
		},
		{
			Title: "Delete the managed identity " + name,
			Why: "zoorikctl created it in " + group + " for this cluster, tagged " + clusterTag + "=" +
				clusterTagValue(cluster.ID()) + " and " + createdByTag + "=" + createdByZoorikctl + ".",
			Commands: []string{identityDelete.String()},
			Check:    identityGone,
			Apply: func(ctx context.Context, note func(string)) error {
				gone, err := identityGone(ctx)
				if err != nil || gone {
					return err
				}
				return runner.Run(ctx, identityDelete)
			},
		},
	}
}

func signInAKS(ctx context.Context, runner *Runner, plan *Plan, input Input, p purpose) (AzureCluster, aksCluster,
	Command, bool) {
	if !runner.Available(azureCLI) {
		plan.blockTooling("The Azure CLI (az) is not installed on this machine, so "+p.aim+" from here.",
			"Install it (https://aka.ms/installazurecli), sign in with `az login` as someone allowed to "+p.allowed+
				", and "+again(p.removal)+". Nothing has been changed.")
		return AzureCluster{}, aksCluster{}, Command{}, false
	}
	var account struct {
		User struct {
			Name string `json:"name"`
		} `json:"user"`
	}
	if err := runner.JSON(ctx, Cmd(azureCLI, "account", "show", "-o", "json"), &account); err != nil {
		plan.blockTooling("The Azure CLI is not signed in: "+err.Error(),
			"Run `az login` as someone allowed to "+p.allowed+", and "+again(p.removal)+". Nothing has been changed.")
		return AzureCluster{}, aksCluster{}, Command{}, false
	}
	if account.User.Name != "" {
		plan.Credential = "your Azure CLI sign-in (" + account.User.Name + ")"
	}
	cluster, err := resolveAzureCluster(ctx, runner, input)
	if err != nil && input.Resource == nil && input.Kept != nil {
		if kept, keptErr := azureClusterOf(*input.Kept); keptErr == nil {
			plan.Found = append(plan.Found, "The nodes did not lead to the AKS cluster ("+text.OneLine(err.Error())+
				"), so the cluster resource the agent holds is used")
			cluster, err = kept, nil
		}
	}
	if err != nil {
		plan.block(err.Error(), unresolvedAKS(err, p.removal))
		return AzureCluster{}, aksCluster{}, Command{}, false
	}
	plan.Cluster = cluster.ID()

	var shown aksCluster
	showCommand := Cmd(azureCLI, append([]string{"aks", "show"}, append(cluster.selector(), "-o", "json")...)...)
	if err := runner.JSON(ctx, showCommand, &shown); err != nil {
		plan.block("Azure would not describe the cluster: "+err.Error(),
			"Check that your `az login` is current (sign in again if it has expired) and may read "+cluster.ID()+
				" (`"+showCommand.String()+"`), and "+again(p.removal)+". Nothing has been changed.")
		return AzureCluster{}, aksCluster{}, Command{}, false
	}
	if mismatch := aksTargetMismatch(ctx, input.Target, cluster, shown); mismatch != "" {
		plan.block(mismatch, wrongCluster(p.removal))
		return AzureCluster{}, aksCluster{}, Command{}, false
	}
	plan.Matched = true
	return cluster, shown, showCommand, true
}

func unresolvedAKS(err error, removal bool) string {
	var failed *CommandError
	switch {
	case errors.As(err, &failed):
		return "Check that your `az login` is current (sign in again if it has expired) and may read the AKS " +
			"clusters of the cluster's subscription, and " + again(removal) + ". Nothing has been changed."
	case removal:
		return "zoorikctl could not tell from the nodes which AKS cluster this is. Nothing has been changed."
	}
	return "Pass --cluster-resource-id with the AKS cluster's ARM id " +
		"(/subscriptions/<subscription>/resourceGroups/<group>/providers/Microsoft.ContainerService/" +
		"managedClusters/<name>). Nothing has been changed."
}

func aksTargetMismatch(ctx context.Context, target *kube.Target, cluster AzureCluster, shown aksCluster) string {
	host := serverHost(target.ServerURL)
	for _, fqdn := range []string{shown.FQDN, shown.PrivateFQDN} {
		if fqdn != "" && strings.EqualFold(fqdn, host) {
			return ""
		}
	}
	subscription, group, err := kube.AzureNodeResourceGroup(ctx, target)
	if err == nil && group != "" && strings.EqualFold(group, shown.NodeResourceGroup) &&
		strings.EqualFold(subscription, cluster.Subscription) {
		return ""
	}
	return fmt.Sprintf("The AKS cluster %s is not the cluster %s reaches: it answers at %s with nodes in %s, and "+
		"%s answers at %s with nodes in %s.", cluster.ID(), target.ContextName,
		text.OrText(shown.FQDN, text.OrText(shown.PrivateFQDN, "an unknown address")),
		text.OrText(shown.NodeResourceGroup, "an unknown resource group"), target.ContextName, host,
		text.OrText(group, "an unknown resource group"))
}

func ownIdentityUsable(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster, own azureIdentity,
	issuer, gives string) bool {
	tag := clusterTagValue(cluster.ID())
	if !taggedFor(tagValue(own.Tags, clusterTag), cluster.ID()) {
		plan.block("A managed identity named "+own.Name+" already exists in "+own.ResourceGroup+" without the tag "+
			clusterTag+"="+tag+", so zoorikctl did not create it and will not give it "+gives+".",
			"Check what it is for. If the agent should use it, remove its other role assignments and federated "+
				"credentials and tag it "+clusterTag+"="+tag+"; otherwise delete or rename it. Then run this again. "+
				"Nothing has been changed.")
		return false
	}
	credentials, err := federatedCredentials(ctx, runner, cluster.Subscription, own.ResourceGroup, own.Name)
	if err != nil && !NotFound(err) {
		plan.block("Azure would not list the federated credentials of "+own.Name+": "+err.Error(),
			"Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return false
	}
	var others []string
	for _, credential := range credentials {
		if credential.Subject == AgentSubject() &&
			(credential.Name == agentCredentialName || sameIssuer(credential.Issuer, issuer)) {
			continue
		}
		others = append(others, trusteeOf(credential))
	}
	if len(others) > 0 {
		plan.block("The managed identity "+own.Name+" also trusts "+strings.Join(others, "; ")+", so "+gives+
			" given to it would reach them too.",
			"Remove those federated credentials from "+own.Name+", or delete the identity, and run this again. "+
				"Nothing has been changed.")
		return false
	}
	return true
}

func workloadIdentityStep(runner *Runner, cluster AzureCluster, shown aksCluster, showCommand Command) Step {
	args := append([]string{"aks", "update"}, cluster.selector()...)
	if shown.issuer() == "" {
		args = append(args, enableOIDCIssuerFlag)
	}
	if !shown.workloadIdentity() {
		args = append(args, enableWorkloadIdentityFlag)
	}
	enable := Cmd(azureCLI, append(args, "-o", "none")...)
	return Step{
		Title: "Turn on workload identity and the OIDC issuer for " + cluster.Name,
		Why: "The agent signs in to Azure as its own managed identity with a token the cluster issues to its " +
			"service account, so no secret is stored anywhere. AKS restarts its API server to start issuing " +
			"those tokens, and the OIDC issuer cannot be turned off again. No node pool, node or pod is changed; " +
			"a pod that reads a service account token only at start may need a restart afterwards, as Azure " +
			"documents.",
		Commands: []string{enable.String()},
		Check: func(ctx context.Context) (bool, error) {
			var now aksCluster
			if err := runner.JSON(ctx, showCommand, &now); err != nil {
				return false, err
			}
			return now.issuer() != "" && now.workloadIdentity(), nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			note("az aks update is running; Azure usually takes several minutes")
			return runner.Run(ctx, enable)
		},
	}
}

func identityStep(runner *Runner, cluster AzureCluster, chosen azureIdentity, location string,
	identityShow Command) Step {
	tag := clusterTagValue(cluster.ID())
	create := Cmd(azureCLI, "identity", "create", "--subscription", cluster.Subscription, "--resource-group",
		chosen.ResourceGroup, "--name", chosen.Name, "--location", location, "--tags", clusterTag+"="+tag,
		createdByTag+"="+createdByZoorikctl, "-o", "none")
	exists := func(ctx context.Context) (bool, error) {
		err := runner.Run(ctx, identityShow)
		if NotFound(err) {
			return false, nil
		}
		return err == nil, err
	}
	return Step{
		Title: "Create the managed identity " + chosen.Name + " in " + chosen.ResourceGroup,
		Why: "The identity the agent signs in to Azure with. It holds no role until the steps below, and the " +
			"tag " + clusterTag + "=" + tag + " lets disconnect find it.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := exists(ctx)
			if err != nil || present {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func federatedCredentialStep(runner *Runner, cluster AzureCluster, chosen azureIdentity, issuer string,
	showCommand Command) Step {
	credentialArgs := func(verb, issuer string) Command {
		return Cmd(azureCLI, "identity", "federated-credential", verb, "--subscription", cluster.Subscription,
			"--resource-group", chosen.ResourceGroup, "--identity-name", chosen.Name, "--name", agentCredentialName,
			"--issuer", issuer, "--subject", AgentSubject(), "--audiences", tokenExchangeAudience, "-o", "none")
	}
	currentIssuer := func(ctx context.Context) (string, error) {
		var now aksCluster
		if err := runner.JSON(ctx, showCommand, &now); err != nil {
			return "", err
		}
		return now.issuer(), nil
	}
	listed := func(ctx context.Context) ([]federatedCredential, error) {
		credentials, err := federatedCredentials(ctx, runner, cluster.Subscription, chosen.ResourceGroup, chosen.Name)
		if NotFound(err) {
			return nil, nil
		}
		return credentials, err
	}
	return Step{
		Title: "Let " + kube.AgentNamespace + "/" + kube.AgentServiceAccount + " sign in as " + chosen.Name,
		Why: "The federated credential " + agentCredentialName + " trusts only tokens this cluster's OIDC issuer " +
			"signs for that one service account.",
		Commands: []string{credentialArgs("create", text.OrText(issuer, "<issuer from step 1>")).String()},
		Check: func(ctx context.Context) (bool, error) {
			now := issuer
			if now == "" {
				read, err := currentIssuer(ctx)
				if err != nil || read == "" {
					return false, err
				}
				now = read
			}
			credentials, err := listed(ctx)
			if err != nil {
				return false, err
			}
			return trusts(credentials, now), nil
		},
		Apply: func(ctx context.Context, note func(string)) error {
			now, err := currentIssuer(ctx)
			if err != nil {
				return err
			}
			if now == "" {
				return fmt.Errorf("the cluster %s has no OIDC issuer yet; run this again once it has one", cluster.Name)
			}
			credentials, err := listed(ctx)
			if err != nil {
				return err
			}
			if trusts(credentials, now) {
				return nil
			}
			for _, credential := range credentials {
				if credential.Name != agentCredentialName {
					continue
				}
				if credential.Subject != AgentSubject() {
					return fmt.Errorf("the federated credential %s of %s trusts %s, not the agent; zoorikctl will "+
						"not change it", agentCredentialName, chosen.Name, trusteeOf(credential))
				}
				note("updating the federated credential " + agentCredentialName + " to this cluster's issuer")
				return runner.Run(ctx, credentialArgs("update", now))
			}
			return runner.Run(ctx, credentialArgs("create", now))
		},
	}
}

// roleDefinitionStep defines role in the subscription, or makes the role a subscription of this tenant already defines
// assignable here.
func roleDefinitionStep(runner *Runner, subscription string, role customRole, extended *roleDefinition) Step {
	ready := func(ctx context.Context) (bool, error) {
		return customRoleReady(ctx, runner, subscription, role.name, role.actions, role.dataActions...)
	}
	unlisted := fmt.Errorf("Azure did not list the role %q in subscription %s within %s; run this again",
		role.name, subscription, crdWait)
	awaitListed := func(ctx context.Context, note func(string), unlisted error) error {
		listed, err := roleListed(ctx, note, subscription, ready)
		if err != nil {
			return err
		}
		if !listed {
			return unlisted
		}
		return nil
	}
	if extended != nil {
		update := Cmd(azureCLI, "role", "definition", "update", "--role-definition",
			role.extension(*extended, subscription), "-o", "none")
		return Step{
			Title: "Make the role \"" + role.name + "\" assignable in subscription " + subscription,
			Why: "Custom role names are unique in an Azure tenant, and this role is already defined there for " +
				strings.Join(extended.AssignableScopes, ", ") + ". Adding this subscription to its assignable scopes " +
				"lets it be assigned on this cluster; what it allows stays the same: " + role.allows + ".",
			Commands: []string{update.String()},
			Check:    ready,
			Apply: func(ctx context.Context, note func(string)) error {
				present, err := ready(ctx)
				if err != nil || present {
					return err
				}
				if err := runner.Run(ctx, update); err != nil {
					return err
				}
				return awaitListed(ctx, note, unlisted)
			},
		}
	}
	create := Cmd(azureCLI, "role", "definition", "create", "--subscription", subscription, "--role-definition",
		role.definition(subscription), "-o", "none")
	return Step{
		Title: "Define the role \"" + role.name + "\" in subscription " + subscription,
		Why: "It may only " + role.allows + ". It is defined once per subscription and assigned only on the " +
			"clusters that use it.",
		Commands: []string{create.String()},
		Check:    ready,
		Apply: func(ctx context.Context, note func(string)) error {
			present, err := ready(ctx)
			if err != nil || present {
				return err
			}
			err = runner.Run(ctx, create)
			if stderrHas(err, "RoleDefinitionWithSameNameExists") {
				return awaitListed(ctx, note, fmt.Errorf("a custom role named %q already exists in this Azure "+
					"tenant, in a subscription your sign-in cannot list; check that it allows exactly %s and nothing "+
					"else, add \"/subscriptions/%s\" to its AssignableScopes with az role definition update, and run "+
					"this again: %w", role.name, strings.Join(append(append([]string{}, role.actions...),
					role.dataActions...), ", "), subscription, err))
			}
			if err != nil {
				return err
			}
			return awaitListed(ctx, note, unlisted)
		},
	}
}

func roleAssignmentStep(runner *Runner, cluster AzureCluster, chosen azureIdentity, identityShow Command) Step {
	assign := func(principal, role string) Command {
		return Cmd(azureCLI, "role", "assignment", "create", "--subscription", cluster.Subscription,
			"--assignee-object-id", principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
			role, "--scope", cluster.ID(), "-o", "none")
	}
	principal := principalOf(runner, identityShow)
	lookupRole := rememberRole(func(ctx context.Context) (string, error) {
		return nodeManager.id(ctx, runner, cluster.Subscription)
	})
	return Step{
		Title: "Assign \"" + nodeManagerRole + "\" to " + chosen.Name + " on " + cluster.Name + " only",
		Why: "The assignment's scope is this one managed cluster, so the identity can delete machines of this " +
			"cluster's agent pools, and nothing in any other cluster.",
		Commands: []string{assign(text.OrText(chosen.PrincipalID, "<principal id of "+chosen.Name+">"),
			shownRoleID(nodeManagerRole)).String()},
		Check: func(ctx context.Context) (bool, error) {
			role, err := lookupRole(ctx)
			if err != nil || role == "" {
				return false, err
			}
			id, err := principal(ctx)
			if err != nil || id == "" {
				return false, err
			}
			return holdsRole(ctx, runner, cluster.Subscription, cluster.ID(), role, id)
		},
		Apply: func(ctx context.Context, note func(string)) error {
			id, err := principal(ctx)
			if err != nil {
				return err
			}
			if id == "" {
				return fmt.Errorf("the managed identity %s was not found in %s", chosen.Name, chosen.ResourceGroup)
			}
			note("assigning; Azure can take a few minutes to see a new identity or role")
			done, err := assignWhenListed(ctx, runner, lookupRole, func(role string) Command { return assign(id, role) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("Azure did not see the identity or the role within %s; run this again", crdWait)
			}
			return nil
		},
	}
}

func legacyAssignmentRemovalStep(runner *Runner, cluster AzureCluster, chosen azureIdentity, identityShow Command,
	role string, idsAtPlan []string) Step {
	principal := principalOf(runner, identityShow)
	assigned := func(ctx context.Context) ([]string, error) {
		id, err := principal(ctx)
		if err != nil || id == "" {
			return nil, err
		}
		return roleAssignmentsOn(ctx, runner, cluster, role, id)
	}
	cleanup := &lockedCleanup{what: "The \"" + role + "\" role assignment of " + chosen.Name + " on " + cluster.Name}
	return Step{
		Title: "Remove the \"" + role + "\" assignment of " + chosen.Name + " on " + cluster.Name,
		Why: "\"" + nodeManagerRole + "\", assigned above, replaces it. The role \"" + role + "\" itself stays " +
			"defined for the clusters that still use it.",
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

// offerReaderSteps defines "Zoorik Machine Offer Reader v2" in the subscription and assigns it there to the identity.
func offerReaderSteps(runner *Runner, cluster AzureCluster, chosen azureIdentity, identityShow Command,
	extended *roleDefinition) []Step {
	subscription := cluster.Subscription
	ready := func(ctx context.Context) (bool, error) {
		return customRoleReady(ctx, runner, subscription, offerReaderRole, offerReaderActions)
	}
	title := "Define the role \"" + offerReaderRole + "\" in subscription " + subscription
	define := Cmd(azureCLI, "role", "definition", "create", "--subscription", subscription, "--role-definition",
		offerReader.definition(subscription), "-o", "none")
	if extended != nil {
		title = "Make the role \"" + offerReaderRole + "\" assignable in subscription " + subscription
		define = Cmd(azureCLI, "role", "definition", "update", "--role-definition",
			offerReader.extension(*extended, subscription), "-o", "none")
	}
	undefined := ""
	return []Step{
		{
			Title:    title,
			Why:      offerReaderDefineWhy,
			Commands: []string{define.String()},
			Check:    ready,
			Apply: func(ctx context.Context, note func(string)) error {
				present, err := ready(ctx)
				if err != nil || present {
					return err
				}
				err = runner.Run(ctx, define)
				exists := stderrHas(err, "RoleDefinitionWithSameNameExists")
				switch {
				case stderrHas(err, "AuthorizationFailed"):
					undefined = "not granted, as your sign-in may not define the role \"" + offerReaderRole +
						"\" on the subscription; " + offersLeft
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
					undefined = "not granted, as a role named \"" + offerReaderRole + "\" is defined in a " +
						"subscription your sign-in cannot list; " + offersLeft
					return nil
				}
				return fmt.Errorf("Azure did not list the role %q in subscription %s within %s; run this again",
					offerReaderRole, subscription, crdWait)
			},
			Kept: func() string { return undefined },
		},
		offerReaderAssignmentStep(runner, cluster, chosen, identityShow, func() string { return undefined }),
	}
}

// offerReaderAssignmentStep assigns "Zoorik Machine Offer Reader v2" on the subscription to the identity. undefined
// says why the role could not be defined, when it could not.
func offerReaderAssignmentStep(runner *Runner, cluster AzureCluster, chosen azureIdentity, identityShow Command,
	undefined func() string) Step {
	subscription := cluster.Subscription
	scope := "/subscriptions/" + subscription
	assign := func(principal, role string) Command {
		return Cmd(azureCLI, "role", "assignment", "create", "--subscription", subscription,
			"--assignee-object-id", principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
			role, "--scope", scope, "-o", "none")
	}
	principal := principalOf(runner, identityShow)
	lookupRole := rememberRole(func(ctx context.Context) (string, error) {
		return offerReader.id(ctx, runner, subscription)
	})
	unassigned := ""
	return Step{
		Title: "Assign \"" + offerReaderRole + "\" to " + chosen.Name + " on subscription " + subscription,
		Why:   offerReaderAssignWhy,
		Commands: []string{assign(text.OrText(chosen.PrincipalID, "<principal id of "+chosen.Name+">"),
			shownRoleID(offerReaderRole)).String()},
		Check: func(ctx context.Context) (bool, error) {
			role, err := lookupRole(ctx)
			if err != nil || role == "" {
				return false, err
			}
			id, err := principal(ctx)
			if err != nil || id == "" {
				return false, err
			}
			held, err := holdsRole(ctx, runner, subscription, scope, role, id)
			if stderrHas(err, "AuthorizationFailed") {
				return false, nil
			}
			return held, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			if undefined() != "" {
				unassigned = "not granted, as the role above is not defined"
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
			done, err := assignWhenListed(ctx, runner, lookupRole, func(role string) Command {
				return assign(id, role)
			})
			if stderrHas(err, "AuthorizationFailed") {
				unassigned = "not granted, as your sign-in may not assign \"" + offerReaderRole +
					"\" on subscription " + subscription + "; " + offersLeft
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
		Kept: func() string { return unassigned },
	}
}

func assignWhenListed(ctx context.Context, runner *Runner, roleID func(ctx context.Context) (string, error),
	assign func(role string) Command) (bool, error) {
	return waitFor(ctx, func() (bool, error) {
		role, err := roleID(ctx)
		if err != nil || role == "" {
			return false, err
		}
		err = runner.Run(ctx, assign(role))
		switch {
		case err == nil, stderrHas(err, "RoleAssignmentExists"):
			return true, nil
		case stderrHas(err, assignmentRetryMarkers...):
			return false, nil
		}
		return false, err
	})
}

// rememberRole keeps the role's ID once lookup finds it, as Azure's list by name can drop a role it has just
// created for some minutes.
func rememberRole(lookup func(ctx context.Context) (string, error)) func(ctx context.Context) (string, error) {
	found := ""
	return func(ctx context.Context) (string, error) {
		if found != "" {
			return found, nil
		}
		id, err := lookup(ctx)
		if err == nil {
			found = id
		}
		return id, err
	}
}

func principalOf(runner *Runner, identityShow Command) func(ctx context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		var shown azureIdentity
		err := runner.JSON(ctx, identityShow, &shown)
		if NotFound(err) {
			return "", nil
		}
		return shown.PrincipalID, err
	}
}

func trustedIdentity(ctx context.Context, runner *Runner, cluster AzureCluster, issuer string,
	identities []azureIdentity, occupant, gives string) (azureIdentity, bool, []string) {
	var candidates []azureIdentity
	seen := map[string]bool{}
	add := func(identity azureIdentity) {
		key := strings.ToLower(identity.ID)
		if seen[key] {
			return
		}
		seen[key] = true
		candidates = append(candidates, identity)
	}
	if occupant != "" {
		for _, identity := range identities {
			if strings.EqualFold(identity.ClientID, occupant) {
				add(identity)
			}
		}
	}
	var assignments []roleAssignment
	if runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", cluster.Subscription,
		"--scope", cluster.ID(), "--fill-principal-name", "false", "-o", "json"), &assignments) == nil {
		for _, assignment := range assignments {
			if !strings.EqualFold(assignment.PrincipalType, managedIdentityPrincipal) {
				continue
			}
			for _, identity := range identities {
				if strings.EqualFold(identity.PrincipalID, assignment.PrincipalID) {
					add(identity)
				}
			}
		}
	}
	var passed []string
	for _, candidate := range candidates {
		credentials, err := federatedCredentials(ctx, runner, cluster.Subscription, candidate.ResourceGroup,
			candidate.Name)
		if err != nil || !trusts(credentials, issuer) {
			continue
		}
		var others []string
		for _, credential := range credentials {
			if credential.Subject != AgentSubject() || !sameIssuer(credential.Issuer, issuer) {
				others = append(others, trusteeOf(credential))
			}
		}
		if len(others) > 0 {
			passed = append(passed, "Managed identity "+candidate.Name+" in "+candidate.ResourceGroup+" trusts "+
				kube.AgentNamespace+"/"+kube.AgentServiceAccount+" on this cluster but also "+strings.Join(others, "; ")+
				", so "+gives+" is not added to it")
			continue
		}
		return candidate, true, passed
	}
	return azureIdentity{}, false, passed
}

func federatedCredentials(ctx context.Context, runner *Runner, subscription, group, identity string) (
	[]federatedCredential, error) {
	var credentials []federatedCredential
	err := runner.JSON(ctx, Cmd(azureCLI, "identity", "federated-credential", "list", "--subscription", subscription,
		"--resource-group", group, "--identity-name", identity, "-o", "json"), &credentials)
	return credentials, err
}

func trusts(credentials []federatedCredential, issuer string) bool {
	for _, credential := range credentials {
		if sameIssuer(credential.Issuer, issuer) && credential.Subject == AgentSubject() {
			return true
		}
	}
	return false
}

func sameIssuer(got, want string) bool {
	return want != "" && strings.EqualFold(strings.TrimRight(got, "/"), strings.TrimRight(want, "/"))
}

func trusteeOf(credential federatedCredential) string {
	return credential.Subject + " from " + credential.Issuer + " (" + credential.Name + ")"
}

func customRoles(ctx context.Context, runner *Runner, subscription, role string) ([]roleDefinition, error) {
	var definitions []roleDefinition
	err := runner.JSON(ctx, Cmd(azureCLI, "role", "definition", "list", "--subscription", subscription,
		"--custom-role-only", "true", "--name", role, "--scope", "/subscriptions/"+subscription, "-o", "json"),
		&definitions)
	return definitions, err
}

func roleListed(ctx context.Context, note func(string), subscription string,
	ready func(context.Context) (bool, error)) (bool, error) {
	note("waiting for Azure to list the role in subscription " + subscription + "; it can take a few minutes")
	return waitFor(ctx, func() (bool, error) { return ready(ctx) })
}

func customRoleReady(ctx context.Context, runner *Runner, subscription, role string, actions []string,
	dataActions ...string) (bool, error) {
	id, err := customRoleID(ctx, runner, subscription, role, actions, dataActions...)
	return id != "", err
}

func customRoleID(ctx context.Context, runner *Runner, subscription, role string, actions []string,
	dataActions ...string) (string, error) {
	definitions, err := customRoles(ctx, runner, subscription, role)
	if err != nil || len(definitions) == 0 {
		return "", err
	}
	for _, definition := range definitions {
		if !definition.only(actions, dataActions...) {
			return "", nil
		}
	}
	return definitions[0].ID, nil
}

func roleToDefine(ctx context.Context, runner *Runner, plan *Plan, subscription string, role customRole) (
	*roleDefinition, bool) {
	definitions, err := customRoles(ctx, runner, subscription, role.name)
	if err != nil {
		plan.block("Azure would not list the custom roles of subscription "+subscription+": "+err.Error(),
			"Check that your sign-in may read role definitions there, and run this again. Nothing has been changed.")
		return nil, false
	}
	if len(definitions) > 0 {
		return nil, !blockCustomRole(plan, role.name, role.actions, definitions[0], role.dataActions...)
	}
	existing, found := definedElsewhere(ctx, runner, subscription, role.name)
	if !found {
		return nil, true
	}
	if blockCustomRole(plan, role.name, role.actions, existing, role.dataActions...) {
		return nil, false
	}
	plan.Found = append(plan.Found, "The role \""+role.name+"\" is already defined in this Azure tenant, "+
		"assignable in "+strings.Join(existing.AssignableScopes, ", "))
	return &existing, true
}

func definedElsewhere(ctx context.Context, runner *Runner, subscription, role string) (roleDefinition, bool) {
	for _, other := range tenantSubscriptions(ctx, runner, subscription)[1:] {
		definitions, err := customRoles(ctx, runner, other, role)
		if err != nil {
			continue
		}
		for _, definition := range definitions {
			if len(definition.AssignableScopes) > 0 {
				return definition, true
			}
		}
	}
	return roleDefinition{}, false
}

func tenantSubscriptions(ctx context.Context, runner *Runner, subscription string) []string {
	subscriptions := []string{subscription}
	var accounts []struct {
		ID       string `json:"id"`
		TenantID string `json:"tenantId"`
		State    string `json:"state"`
	}
	if runner.JSON(ctx, Cmd(azureCLI, "account", "list", "-o", "json"), &accounts) != nil {
		return subscriptions
	}
	tenant := ""
	for _, account := range accounts {
		if strings.EqualFold(account.ID, subscription) {
			tenant = account.TenantID
		}
	}
	if tenant == "" {
		return subscriptions
	}
	for _, account := range accounts {
		if !strings.EqualFold(account.ID, subscription) && strings.EqualFold(account.TenantID, tenant) &&
			strings.EqualFold(account.State, "Enabled") {
			subscriptions = append(subscriptions, account.ID)
		}
	}
	return subscriptions
}

func blockCustomRole(plan *Plan, role string, actions []string, definition roleDefinition,
	dataActions ...string) bool {
	if definition.only(actions, dataActions...) {
		return false
	}
	scope := "/subscriptions/<subscription>"
	if len(definition.AssignableScopes) > 0 {
		scope = definition.AssignableScopes[0]
	}
	plan.block("A custom role named \""+role+"\" already exists ("+text.OrText(definition.ID, "id unknown")+
		") and allows "+definition.allows()+", not exactly what zoorikctl defines, so zoorikctl will not assign it.",
		"Check what it allows and where it is assigned (`az role definition list --custom-role-only true --name "+
			kube.ShellWord(role)+" --scope "+scope+" -o json`). If it is an older or hand-made copy of "+
			"Zoorik's role, set its actions to exactly "+strings.Join(append(append([]string{}, actions...),
			dataActions...), ", ")+" with `az role "+
			"definition update`, or delete it; then run this again. Nothing has been changed.")
	return true
}

func roleAssignmentsOn(ctx context.Context, runner *Runner, cluster AzureCluster, role, principal string) (
	[]string, error) {
	return roleAssignmentsAt(ctx, runner, cluster.Subscription, cluster.ID(), role, principal)
}

func roleAssignmentsAt(ctx context.Context, runner *Runner, subscription, scope, role, principal string) (
	[]string, error) {
	assignments, err := assignmentsAt(ctx, runner, subscription, scope, role)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, assignment := range assignments {
		if principal == "" || strings.EqualFold(assignment.PrincipalID, principal) {
			ids = append(ids, assignment.ID)
		}
	}
	return ids, nil
}

func assignmentsAt(ctx context.Context, runner *Runner, subscription, scope, role string) ([]roleAssignment,
	error) {
	definitions, err := customRoles(ctx, runner, subscription, role)
	if err != nil || len(definitions) == 0 {
		return nil, err
	}
	var assignments []roleAssignment
	for _, definition := range definitions {
		listed, err := assignmentsOf(ctx, runner, subscription, scope, definition.ID)
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, listed...)
	}
	return assignments, nil
}

// assignmentsOf lists the assignments of the role roleID at exactly scope.
func assignmentsOf(ctx context.Context, runner *Runner, subscription, scope, roleID string) ([]roleAssignment,
	error) {
	var listed, assignments []roleAssignment
	if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
		"--scope", scope, "--role", roleID, "--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
		return nil, err
	}
	for _, assignment := range listed {
		if strings.EqualFold(assignment.Scope, scope) {
			assignments = append(assignments, assignment)
		}
	}
	return assignments, nil
}

// holdsRole reports whether principal holds the role roleID at exactly scope.
func holdsRole(ctx context.Context, runner *Runner, subscription, scope, roleID, principal string) (bool, error) {
	assignments, err := assignmentsOf(ctx, runner, subscription, scope, roleID)
	for _, assignment := range assignments {
		if strings.EqualFold(assignment.PrincipalID, principal) {
			return true, nil
		}
	}
	return false, err
}

func findIdentity(identities []azureIdentity, name, group string) (azureIdentity, bool) {
	for _, identity := range identities {
		if strings.EqualFold(identity.Name, name) && strings.EqualFold(identity.ResourceGroup, group) {
			return identity, true
		}
	}
	return azureIdentity{}, false
}

func tagValue(tags map[string]string, key string) string {
	for name, value := range tags {
		if strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func sameSet(got, want []string) bool {
	folded := func(values []string) map[string]bool {
		set := map[string]bool{}
		for _, value := range values {
			set[strings.ToLower(value)] = true
		}
		return set
	}
	gotSet, wantSet := folded(got), folded(want)
	if len(gotSet) != len(wantSet) {
		return false
	}
	for value := range wantSet {
		if !gotSet[value] {
			return false
		}
	}
	return true
}

// lockMarker is how Azure answers a delete under a CanNotDelete or ReadOnly management lock.
const lockMarker = "ScopeLocked"

var lockedScopePattern = regexp.MustCompile(`(?i)following scope\(s\) are locked: '([^']+)'`)

// lockedScope names the locked scope Azure reports: "resource group <name>", "subscription <id>", or the path.
func lockedScope(err error) string {
	var failed *CommandError
	if !errors.As(err, &failed) {
		return "its scope"
	}
	match := lockedScopePattern.FindStringSubmatch(failed.Stderr)
	if match == nil {
		return "its scope"
	}
	parts := strings.Split(strings.Trim(match[1], "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "resourcegroups") {
			return "resource group " + parts[i+1]
		}
	}
	if len(parts) == 2 && strings.EqualFold(parts[0], "subscriptions") {
		return "subscription " + parts[1]
	}
	return match[1]
}

// lockedCleanup removes old Zoorik access, and leaves it in place when a management lock refuses the delete:
// the new access already covers it, so the connect carries on and an admin removes it later. An optional cleanup
// leaves it in place on any refused delete.
type lockedCleanup struct {
	what     string
	optional bool
	left     *Leftover
}

func (l *lockedCleanup) run(ctx context.Context, runner *Runner, command Command) error {
	err := runner.Run(ctx, command)
	switch {
	case err == nil || ctx.Err() != nil:
		return err
	case stderrHas(err, lockMarker):
		l.left = &Leftover{What: l.what, Lock: lockedScope(err), Command: command.String()}
	case l.optional:
		l.left = &Leftover{What: l.what, Refused: refusedReason(err), Command: command.String()}
	default:
		return err
	}
	return nil
}

func (l *lockedCleanup) kept() string {
	switch {
	case l.left == nil:
		return ""
	case l.left.Lock != "":
		return "left in place: " + l.left.Lock + " has a delete lock (see the end of this run)"
	}
	return "left in place: " + l.left.Refused + " (see the end of this run)"
}

// refusedReason says in a few words why Azure did not delete old access.
func refusedReason(err error) string {
	if stderrHas(err, "AuthorizationFailed") {
		return "your sign-in may not delete it"
	}
	return "Azure did not delete it: " + text.OneLine(err.Error())
}

func (l *lockedCleanup) leftover() *Leftover { return l.left }

func stderrHas(err error, markers ...string) bool {
	var failed *CommandError
	if !errors.As(err, &failed) {
		return false
	}
	for _, marker := range markers {
		if strings.Contains(failed.Stderr, marker) {
			return true
		}
	}
	return false
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
