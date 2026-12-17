package cloud

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	guardTitle = "Guard's registry access"

	acrPullRole = "AcrPull"

	acrPushRole = "AcrPush"

	// acrPushRoleID is the definition id of the built-in role AcrPush, the same in every Azure tenant.
	acrPushRoleID = "8311e382-0749-4cb8-b61a-304f252e45ec"

	acrPullAction = "Microsoft.ContainerRegistry/registries/pull/read"

	acrContentRead = "Microsoft.ContainerRegistry/registries/repositories/content/read"

	guardAssignmentPrefix = "Zoorik Guard for "

	guardPolicyName = "ZoorikGuardRegistry"

	guardPushStatement = "PushPatchedImages"

	guardPolicyRemoved = "It let the role sign in to ECR, read the apps' images and push Guard's patched images. " +
		"The patched images stay in the registry."
)

var (
	acrHost = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*\.azurecr\.io$`)

	ecrHost = regexp.MustCompile(`^([0-9]{12})\.dkr\.ecr\.([a-z0-9-]+)\.amazonaws\.com(\.cn)?$`)

	ecrPullActions = []string{"ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer", "ecr:BatchCheckLayerAvailability"}

	ecrPushActions = []string{"ecr:InitiateLayerUpload", "ecr:UploadLayerPart", "ecr:CompleteLayerUpload",
		"ecr:PutImage", "ecr:CreateRepository", "ecr:DescribeRepositories", "ecr:DescribeImages",
		"ecr:BatchCheckLayerAvailability", "ecr:BatchGetImage", "ecr:GetDownloadUrlForLayer"}

	// acrPullingRoleIDs are the definition ids, the same in every Azure tenant, of the built-in roles that pull from
	// a container registry: AcrPull, AcrPush, Reader, Contributor, Owner, Container Registry Repository Reader,
	// Writer and Contributor, and Container Registry Data Importer and Data Reader.
	acrPullingRoleIDs = []string{"7f951dda-4ed3-4680-a7ca-43fe172d538d", acrPushRoleID,
		"acdd72a7-3385-48ef-bd42-f606fba81ae7", "b24988ac-6180-42a0-ab88-20f7382dd24c",
		"8e3af657-a8ff-443c-a75c-2fe8c4bcb635", "b93aa761-3e63-49ed-ac28-beffa264f7ac",
		"2a1e307c-b015-4ebd-883e-5b7698a07328", "2efddaa5-3f1f-4df3-97df-af3f13818f4c",
		"577a9874-89fd-4f24-9dbd-b5034d0ad23a"}
)

type Registries struct {
	Push   string
	Images []string
}

type containerRegistry struct {
	ID                   string `json:"id"`
	LoginServer          string `json:"loginServer"`
	AnonymousPullEnabled bool   `json:"anonymousPullEnabled"`
}

func GuardRegistryCloud(registry string) string {
	host := hostOf(registry)
	switch {
	case acrHost.MatchString(host):
		return kube.CloudAzure
	case ecrHost.MatchString(host):
		return kube.CloudAWS
	}
	return ""
}

// OtherCloudGuardRegistry refuses a Guard registry of another cloud than the cluster's. A local cluster has none.
func OtherCloudGuardRegistry(cloudName, registry string) *Blocker {
	if cloudName == kube.CloudLocal || GuardRegistryCloud(registry) == cloudName {
		return nil
	}
	if cloudName == kube.CloudAWS {
		return &Blocker{What: "The Guard registry " + registry + " is not an ECR registry, and this is an EKS " +
			"cluster.", Remedy: "Run this again with --guard and a --guard-registry that is an ECR registry the " +
			"cluster pulls from (<account>.dkr.ecr.<region>.amazonaws.com[/path]). Nothing has been applied."}
	}
	return &Blocker{What: "The Guard registry " + registry + " is not an Azure container registry, and this is an " +
		"AKS cluster.", Remedy: "Run this again with --guard and a --guard-registry that is an Azure container " +
		"registry the cluster pulls from (<name>.azurecr.io[/path]). Nothing has been applied."}
}

func hostOf(registry string) string {
	host, _, _ := strings.Cut(registry, "/")
	return host
}

func hostsMatching(hosts []string, pattern *regexp.Regexp) []string {
	var matched []string
	for _, host := range hosts {
		if pattern.MatchString(host) {
			matched = append(matched, host)
		}
	}
	return matched
}

func guardPolicyOf(cluster EKSCluster) string {
	return boundedName(guardPolicyName+"-", cluster.Name+"-"+shortHash(cluster.ARN()), inlinePolicyNameLimit)
}

func ecrRepositories(partition, host, repositories string) string {
	match := ecrHost.FindStringSubmatch(host)
	return "arn:" + partition + ":ecr:" + match[2] + ":" + match[1] + ":repository/" + repositories
}

// guardRepositories is the repositories Guard pushes its patched images to in push: <push>/guard/*.
func guardRepositories(partition, push string) string {
	if push == "" {
		return ""
	}
	host, path, _ := strings.Cut(push, "/")
	prefix := "guard/*"
	if path != "" {
		prefix = path + "/guard/*"
	}
	return ecrRepositories(partition, host, prefix)
}

// guardRegistryPolicy lets the role sign in to ECR, read the apps' images in pull, and push Guard's patched images
// to push and to the repositories kept.
func guardRegistryPolicy(partition string, pull []string, push string, kept ...string) string {
	statements := []any{map[string]any{"Sid": "SignInToRegistries", "Effect": "Allow",
		"Action": "ecr:GetAuthorizationToken", "Resource": "*"}}
	if len(pull) > 0 {
		read := make([]string, 0, len(pull))
		for _, host := range pull {
			read = append(read, ecrRepositories(partition, host, "*"))
		}
		statements = append(statements, map[string]any{"Sid": "ReadAppImages", "Effect": "Allow",
			"Action": ecrPullActions, "Resource": read})
	}
	pushed := kept
	if push != "" {
		pushed = append([]string{guardRepositories(partition, push)}, kept...)
	}
	if len(pushed) > 0 {
		var resource any = pushed
		if len(pushed) == 1 {
			resource = pushed[0]
		}
		statements = append(statements, map[string]any{"Sid": guardPushStatement, "Effect": "Allow",
			"Action": ecrPushActions, "Resource": resource})
	}
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": statements})
}

// stalePushes reads the role's Guard policy and lists the repositories it lets Guard push to other than keep. A
// policy that is not there or not read lists none: the policy step reads it again before it changes anything.
func stalePushes(ctx context.Context, runner *Runner, cluster EKSCluster, roleName, policyName,
	keep string) []string {
	var got struct {
		PolicyDocument json.RawMessage `json:"PolicyDocument"`
	}
	if runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role-policy", "--role-name", roleName,
		"--policy-name", policyName)...), &got) != nil {
		return nil
	}
	var policy struct {
		Statement []struct {
			Sid      string     `json:"Sid"`
			Resource stringList `json:"Resource"`
		} `json:"Statement"`
	}
	if json.Unmarshal(decodedDocument(got.PolicyDocument), &policy) != nil {
		return nil
	}
	var stale []string
	for _, statement := range policy.Statement {
		for _, repositories := range statement.Resource {
			if statement.Sid == guardPushStatement && repositories != keep && !slices.Contains(stale, repositories) {
				stale = append(stale, repositories)
			}
		}
	}
	return stale
}

// stalePushPolicyStep puts the role's Guard policy back without its push to the repositories Guard no longer pushes
// to. A refused put leaves that push in place until the next connect, and the connect carries on.
func stalePushPolicyStep(runner *Runner, cluster EKSCluster, roleName, policyName, policy string,
	stale []string) Step {
	step := inlinePolicyStep(runner, cluster, roleName, policyName, policy, "Remove Guard's push access to "+
		strings.Join(stale, " and "), "Guard no longer pushes patched images there. The patched images stay in the "+
		"registry.")
	apply, check, kept, removed := step.Apply, step.Check, "", false
	step.Check = func(ctx context.Context) (bool, error) {
		if removed {
			return true, nil
		}
		in, err := check(ctx)
		return in && err == nil, nil
	}
	step.Apply = func(ctx context.Context, note func(string)) error {
		err := apply(ctx, note)
		if err != nil && ctx.Err() == nil {
			kept, err = "left in place until the next connect: "+text.OneLine(err.Error()), nil
		}
		removed = err == nil && kept == ""
		return err
	}
	step.Kept = func() string { return kept }
	return step
}

// CheckGuardRegistryEKS reads, changing nothing, whether the Guard registry is an ECR registry of the cluster's
// account that its pods already pull from. CannotRun refuses it; a blocker says why that could not be read.
func CheckGuardRegistryEKS(ctx context.Context, runner *Runner, input Input, registry string,
	images []string) Plan {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: "your AWS CLI credentials (aws)"}
	cluster, _, ok := signInEKS(ctx, runner, &plan, input, eksGuardCheck)
	if !ok {
		return plan
	}
	push := hostOf(registry)
	var own []string
	for _, host := range hostsMatching(images, ecrHost) {
		if ecrHost.FindStringSubmatch(host)[1] == cluster.Account {
			own = append(own, host)
		}
	}
	if !slices.Contains(own, push) {
		plan.CannotRun = patchUnpullable(cluster.Name, push, own, "")
	}
	return plan
}

// CheckGuardRegistryAKS reads, changing nothing, whether the cluster's nodes pull from the Guard registry.
// CannotRun refuses a registry they do not pull from; a blocker says why that could not be read.
func CheckGuardRegistryAKS(ctx context.Context, runner *Runner, input Input, registry string,
	images []string) Plan {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	cluster, shown, _, ok := signInAKS(ctx, runner, &plan, input, aksGuardCheck)
	if !ok {
		return plan
	}
	found, err := acrRegistries(ctx, runner, tenantSubscriptions(ctx, runner, cluster.Subscription))
	if err != nil {
		plan.block("Azure would not list the container registries of subscription "+cluster.Subscription+": "+
			err.Error(), "")
		return plan
	}
	push := hostOf(registry)
	switch {
	case found[push].ID == "":
		plan.block("Your sign-in sees no container registry "+push+" in this cluster's Azure tenant.", "")
		return plan
	case found[push].AnonymousPullEnabled:
		return plan
	}
	kubelet, err := shown.kubelet(ctx, runner)
	switch {
	case err != nil:
		plan.block("Azure would not show the service principal "+shown.ServicePrincipalProfile.ClientID+" the "+
			"nodes of "+cluster.Name+" pull with: "+err.Error(), "Sign in with az as someone who may read that "+
			"service principal in Microsoft Entra ID, and run this again.")
		return plan
	case kubelet == "":
		plan.block("Azure names no kubelet identity for "+cluster.Name+".", "Check that `az aks show` names the "+
			"identity the nodes pull with, and run this again.")
		return plan
	}
	pulls, err := nodesPull(ctx, runner, kubelet, found[push])
	if err != nil {
		plan.block("Azure would not list the role assignments on "+push+": "+err.Error(), "")
		return plan
	}
	if pulls {
		return plan
	}
	var pulled []string
	for _, host := range hostsMatching(images, acrHost) {
		if host == push || found[host].ID == "" {
			continue
		}
		if ok, _ := nodesPull(ctx, runner, kubelet, found[host]); ok {
			pulled = append(pulled, host)
		}
	}
	attach := Cmd(azureCLI, append(append([]string{"aks", "update"}, cluster.selector()...), "--attach-acr",
		found[push].ID)...)
	plan.CannotRun = patchUnpullable(cluster.Name, push, pulled, attach.String())
	return plan
}

// nodesPull reads whether the kubelet identity, itself or through a group, holds a role on the registry, on it or
// inherited, that pulls: a built-in one, or one whose definition allows the pull. A registry with anonymous pull
// needs none.
func nodesPull(ctx context.Context, runner *Runner, kubelet string, registry containerRegistry) (bool, error) {
	if registry.AnonymousPullEnabled {
		return true, nil
	}
	subscription := subscriptionOf(registry.ID)
	var listed []roleAssignment
	if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
		"--assignee-object-id", kubelet, "--scope", registry.ID, "--include-inherited", "--include-groups",
		"--fill-role-definition-name", "false", "--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
		return false, err
	}
	var unknown []string
	for _, assignment := range listed {
		id := roleIDOf(assignment)
		if slices.Contains(acrPullingRoleIDs, id) {
			return true, nil
		}
		if assignment.RoleDefinitionID != "" && !slices.Contains(unknown, id) {
			unknown = append(unknown, id)
		}
	}
	var unread error
	for _, id := range unknown {
		var definitions []roleDefinition
		if err := runner.JSON(ctx, Cmd(azureCLI, "role", "definition", "list", "--subscription", subscription,
			"--name", id, "--scope", registry.ID, "-o", "json"), &definitions); err != nil {
			unread = err
			continue
		}
		for _, definition := range definitions {
			if definition.pulls() {
				return true, nil
			}
		}
	}
	return false, unread
}

func roleIDOf(assignment roleAssignment) string {
	return strings.ToLower(path.Base(assignment.RoleDefinitionID))
}

// pulls says whether the role lets an identity pull from a container registry.
func (d roleDefinition) pulls() bool {
	for _, permission := range d.Permissions {
		if grants(permission.Actions, permission.NotActions, acrPullAction) ||
			grants(permission.DataActions, permission.NotDataActions, acrContentRead) {
			return true
		}
	}
	return false
}

func grants(allowed, denied []string, action string) bool {
	return matchesAny(allowed, action) && !matchesAny(denied, action)
}

// matchesAny matches an Azure operation against role patterns, where * stands for any text.
func matchesAny(patterns []string, operation string) bool {
	for _, pattern := range patterns {
		quoted := strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*")
		if regexp.MustCompile("(?i)^" + quoted + "$").MatchString(operation) {
			return true
		}
	}
	return false
}

func patchUnpullable(cluster, push string, pulled []string, attach string) *Blocker {
	remedy := "Run this again with --guard and a --guard-registry they pull from"
	if len(pulled) > 0 {
		remedy += ", such as " + strings.Join(pulled, " or ")
	}
	if attach != "" {
		remedy += ", or let them pull from " + push + " first: `" + attach + "`"
	}
	return &Blocker{What: "The nodes of " + cluster + " cannot pull Guard's patched images from " + push + ".",
		Remedy: remedy + ". Nothing has been applied."}
}

// PlanGuardEKS plans Guard's registry access in the agent role's inline policy, and the removal of its push to every
// repository but registries.Push's, which runs once the agent runs without it: until then the policy keeps that push.
// With nothing to grant, it reads only what the removal needs, and a failed read leaves both plans empty.
func PlanGuardEKS(ctx context.Context, runner *Runner, input Input, registries Registries) (NodeDeletion, Plan) {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: "your AWS CLI credentials (aws)"}
	pull := hostsMatching(registries.Images, ecrHost)
	nothing := len(pull) == 0 && registries.Push == ""
	read := &plan
	if nothing {
		read = &Plan{}
	}
	agent, ok := agentRoleEKS(ctx, runner, read, input, eksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}, Plan{}
	}
	cluster := agent.cluster
	policyName := guardPolicyOf(cluster)
	policy := guardRegistryPolicy(cluster.Partition, pull, registries.Push)
	removal := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: read.Credential}
	stale := stalePushes(ctx, runner, cluster, agent.name, policyName, guardRepositories(cluster.Partition,
		registries.Push))
	if len(stale) > 0 {
		removal.Steps = []Step{stalePushPolicyStep(runner, cluster, agent.name, policyName, policy, stale)}
	}
	if nothing {
		return NodeDeletion{Plan: plan}, removal
	}
	title := "Allow " + agent.name + " to read your apps' images"
	gives := "pull images from the ECR registries your apps' images come from"
	if registries.Push != "" {
		title += " and push Guard's patched images"
		gives += ", and push Guard's patched images under guard/ in " + registries.Push
	}
	plan.note("The role below may sign in to ECR, " + gives + ". It cannot delete an image or a repository.")
	plan.Steps = agent.steps(runner, inlinePolicyStep(runner, cluster, agent.name, policyName,
		guardRegistryPolicy(cluster.Partition, pull, registries.Push, stale...), title,
		"The inline policy "+policyName+" lets it sign in to ECR and "+gives+". The policy is named for this "+
			"cluster, so it never replaces another cluster's."))
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}, removal
}

// PlanGuardAKS plans Guard's registry access, and the removal of the agent identity's Guard push access to every
// registry but registries.Push, which runs once the agent runs without it. With nothing to grant, it reads only what
// the removal needs, and a failed read leaves both plans empty.
func PlanGuardAKS(ctx context.Context, runner *Runner, input Input, registries Registries) (NodeDeletion, Plan) {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	push := hostOf(registries.Push)
	pull := hostsMatching(registries.Images, acrHost)
	if len(pull) == 0 && push == "" {
		agent, ok := agentIdentityAKS(ctx, runner, &Plan{}, input, aksGuard)
		if !ok {
			return NodeDeletion{Plan: plan}, Plan{}
		}
		return NodeDeletion{Plan: plan}, stalePushRemoval(ctx, runner, agent,
			tenantSubscriptions(ctx, runner, agent.cluster.Subscription), "")
	}
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}, Plan{}
	}
	cluster := agent.cluster
	subscriptions := tenantSubscriptions(ctx, runner, cluster.Subscription)
	found, err := acrRegistries(ctx, runner, subscriptions)
	if err != nil {
		plan.block("Azure would not list the container registries of subscription "+cluster.Subscription+": "+
			err.Error(), "Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}, Plan{}
	}
	if push != "" && found[push].ID == "" {
		plan.block("Your sign-in sees no container registry "+push+" in this cluster's Azure tenant.",
			"Pass --guard-registry with an Azure container registry of this tenant that the cluster pulls from, "+
				"or sign in with an account that can read "+push+", and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}, Plan{}
	}
	var unseen []string
	for _, host := range pull {
		if found[host].ID == "" {
			unseen = append(unseen, host)
		}
	}
	if len(unseen) > 0 {
		plan.note("Your sign-in sees no container registry " + strings.Join(unseen, ", ") + " in this Azure " +
			"tenant, so Guard cannot read the images from there.")
	}
	gives := "pull images from the container registries your apps' images come from"
	if push != "" {
		gives += ", and push Guard's patched images to " + push
	}
	plan.note("The identity below may " + gives + ". It cannot delete an image or change a registry.")
	plan.Steps = append(plan.Steps, agent.steps...)
	for _, host := range pull {
		if id := found[host].ID; id != "" && host != push {
			plan.Steps = append(plan.Steps, registryAssignmentStep(runner, cluster, agent, acrPullRole, host, id))
		}
	}
	if push != "" {
		plan.Steps = append(plan.Steps, registryAssignmentStep(runner, cluster, agent, acrPushRole, push,
			found[push].ID))
	}
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)},
		stalePushRemoval(ctx, runner, agent, subscriptions, found[push].ID)
}

// stalePushRemoval plans, from one list of the agent identity's role assignments per subscription, the removal of
// its Guard AcrPush on every registry but keep. An identity not made yet holds none.
func stalePushRemoval(ctx context.Context, runner *Runner, agent agentIdentity, subscriptions []string,
	keep string) Plan {
	removal := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	principal := agent.chosen.PrincipalID
	if principal == "" {
		return removal
	}
	for index, subscription := range subscriptions {
		var listed []roleAssignment
		if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
			"--assignee-object-id", principal, "--all", "--fill-role-definition-name", "false",
			"--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
			if index == 0 {
				removal.note("Guard's push access to the registries of subscription " + subscription + " was not " +
					"checked, so any Guard no longer uses there stays: " + text.OneLine(err.Error()))
			}
			continue
		}
		var scopes []string
		ids := map[string][]string{}
		for _, assignment := range listed {
			scope := strings.ToLower(assignment.Scope)
			if roleIDOf(assignment) != acrPushRoleID || assignment.Description != guardDescription(agent.cluster) ||
				strings.EqualFold(scope, keep) {
				continue
			}
			if ids[scope] == nil {
				scopes = append(scopes, scope)
			}
			ids[scope] = append(ids[scope], assignment.ID)
		}
		for _, scope := range scopes {
			removal.Steps = append(removal.Steps, stalePushStep(runner, subscription, scope, ids[scope]))
		}
	}
	return removal
}

// stalePushStep removes Guard's push access to one registry. A refused delete leaves it in place, with the command
// for the cloud admin, and the connect carries on.
func stalePushStep(runner *Runner, subscription, registry string, ids []string) Step {
	what := "Guard's push access to " + path.Base(registry) + ".azurecr.io"
	remove := unassignCommand(subscription, ids)
	cleanup := &lockedCleanup{what: what, optional: true}
	removed := false
	return Step{
		Title:    "Remove " + what,
		Why:      "Guard no longer pushes patched images there. The patched images stay in the registry.",
		Commands: []string{remove.String()},
		Check:    func(context.Context) (bool, error) { return removed, nil },
		Apply: func(ctx context.Context, note func(string)) error {
			if err := cleanup.run(ctx, runner, remove); err != nil {
				return err
			}
			removed = cleanup.left == nil
			return nil
		},
		Kept:     cleanup.kept,
		Leftover: cleanup.leftover,
	}
}

func acrRegistries(ctx context.Context, runner *Runner, subscriptions []string) (map[string]containerRegistry,
	error) {
	found := map[string]containerRegistry{}
	for index, subscription := range subscriptions {
		var listed []containerRegistry
		if err := runner.JSON(ctx, Cmd(azureCLI, "acr", "list", "--subscription", subscription, "-o", "json"),
			&listed); err != nil {
			if index == 0 {
				return nil, err
			}
			continue
		}
		for _, registry := range listed {
			found[strings.ToLower(registry.LoginServer)] = registry
		}
	}
	return found, nil
}

func subscriptionOf(id string) string {
	parts := strings.Split(strings.Trim(id, "/"), "/")
	if len(parts) > 1 && strings.EqualFold(parts[0], "subscriptions") {
		return parts[1]
	}
	return ""
}

func guardDescription(cluster AzureCluster) string {
	return guardAssignmentPrefix + cluster.ID()
}

func registryAssignmentStep(runner *Runner, cluster AzureCluster, agent agentIdentity, role, host,
	registry string) Step {
	subscription := subscriptionOf(registry)
	assign := func(principal, roleName string) Command {
		return Cmd(azureCLI, "role", "assignment", "create", "--subscription", subscription,
			"--assignee-object-id", principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
			roleName, "--scope", registry, "--description", guardDescription(cluster), "-o", "none")
	}
	principal := principalOf(runner, agent.show)
	why := "It lets the identity pull images from " + host + ", so Guard can scan and patch the apps' images."
	if role == acrPushRole {
		why = "It lets the identity pull images from " + host + " and push Guard's patched images there. Guard " +
			"never deletes an image."
	}
	return Step{
		Title: "Assign \"" + role + "\" to " + agent.chosen.Name + " on " + host,
		Why:   why,
		Commands: []string{assign(text.OrText(agent.chosen.PrincipalID, "<principal id of "+agent.chosen.Name+">"),
			role).String()},
		Check: func(ctx context.Context) (bool, error) {
			id, err := principal(ctx)
			if err != nil || id == "" {
				return false, err
			}
			ids, err := registryAssignments(ctx, runner, subscription, registry, role, id)
			return len(ids) > 0, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			id, err := principal(ctx)
			if err != nil {
				return err
			}
			if id == "" {
				return fmt.Errorf("the managed identity %s was not found in %s", agent.chosen.Name,
					agent.chosen.ResourceGroup)
			}
			note("assigning; Azure can take a few minutes to see a new identity")
			done, err := assignWhenListed(ctx, runner, func(ctx context.Context) (string, error) {
				return role, nil
			}, func(roleName string) Command { return assign(id, roleName) })
			if err != nil {
				return err
			}
			if !done {
				return fmt.Errorf("Azure did not see the identity within %s; run this again", crdWait)
			}
			return nil
		},
	}
}

func registryAssignments(ctx context.Context, runner *Runner, subscription, scope, role, principal string) (
	[]string, error) {
	var listed []roleAssignment
	if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
		"--scope", scope, "--role", role, "--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
		return nil, err
	}
	var ids []string
	for _, assignment := range listed {
		if strings.EqualFold(assignment.Scope, scope) && strings.EqualFold(assignment.PrincipalID, principal) {
			ids = append(ids, assignment.ID)
		}
	}
	return ids, nil
}

func guardAssignmentsIn(ctx context.Context, runner *Runner, cluster AzureCluster, subscription string) ([]string,
	error) {
	var ids []string
	for _, role := range []string{acrPullRole, acrPushRole} {
		var listed []roleAssignment
		if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
			"--role", role, "--all", "--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
			return nil, err
		}
		for _, assignment := range listed {
			if assignment.Description == guardDescription(cluster) {
				ids = append(ids, assignment.ID)
			}
		}
	}
	return ids, nil
}

func planGuardCleanupAKS(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster) bool {
	for index, subscription := range tenantSubscriptions(ctx, runner, cluster.Subscription) {
		ids, err := guardAssignmentsIn(ctx, runner, cluster, subscription)
		switch {
		case err != nil && index == 0:
			plan.block("Azure would not list the role assignments of subscription "+subscription+": "+err.Error(),
				"Check that your sign-in may read them, and run this disconnect again. Nothing has been changed.")
			return false
		case err != nil || len(ids) == 0:
			continue
		}
		plan.Found = append(plan.Found, fmt.Sprintf("%d Guard registry assignment(s) in subscription %s",
			len(ids), subscription))
		plan.Steps = append(plan.Steps, guardAssignmentRemovalStep(runner, cluster, subscription, ids))
	}
	return true
}

func guardAssignmentRemovalStep(runner *Runner, cluster AzureCluster, subscription string, idsAtPlan []string) Step {
	assigned := func(ctx context.Context) ([]string, error) {
		return guardAssignmentsIn(ctx, runner, cluster, subscription)
	}
	cleanup := &lockedCleanup{what: "Guard's registry role assignments in subscription " + subscription}
	return Step{
		Title: "Remove Guard's registry role assignments in subscription " + subscription,
		Why: "They let the agent's identity pull the apps' images and push Guard's patched images. The patched " +
			"images stay in the registry.",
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
