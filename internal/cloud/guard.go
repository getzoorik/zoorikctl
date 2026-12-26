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
	guardTitle = "Guard's cloud access"

	acrPullAction = "Microsoft.ContainerRegistry/registries/pull/read"

	acrContentRead = "Microsoft.ContainerRegistry/registries/repositories/content/read"

	guardAssignmentPrefix = "Zoorik Guard for "

	guardPolicyName = "ZoorikGuardRegistry"

	guardClusterStatement = "ReadOwnCluster"

	guardReadStatement = "ReadAppImages"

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

// guardRegistryPolicy lets the role sign in to ECR, describe its own cluster, read the apps' images in pull, and push
// Guard's patched images to push and to the repositories kept.
func guardRegistryPolicy(cluster EKSCluster, pull []string, push string, kept ...string) string {
	statements := []any{
		map[string]any{"Sid": "SignInToRegistries", "Effect": "Allow", "Action": "ecr:GetAuthorizationToken",
			"Resource": "*"},
		map[string]any{"Sid": guardClusterStatement, "Effect": "Allow", "Action": "eks:DescribeCluster",
			"Resource": cluster.ARN()},
	}
	if len(pull) > 0 {
		read := make([]string, 0, len(pull))
		for _, host := range pull {
			read = append(read, ecrRepositories(cluster.Partition, host, "*"))
		}
		statements = append(statements, map[string]any{"Sid": guardReadStatement, "Effect": "Allow",
			"Action": ecrPullActions, "Resource": read})
	}
	pushed := kept
	if push != "" {
		pushed = append([]string{guardRepositories(cluster.Partition, push)}, kept...)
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

// guardPolicyHeld lists what a Terraform module's Guard policy must allow: describing its own cluster, read on each app
// registry, and push under guard/ in the Guard registry. It reads the policy once.
func guardPolicyHeld(runner *Runner, cluster EKSCluster, roleName, policyName string, pull []string,
	push string) []Held {
	var allowed map[string]stringList
	allows := func(sid, repositories string) func(ctx context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			if allowed == nil {
				read, err := allowedResources(ctx, runner, cluster, roleName, policyName)
				if err != nil {
					return false, err
				}
				allowed = read
			}
			return allowed[sid].has(repositories), nil
		}
	}
	held := []Held{{What: "cluster read: eks:DescribeCluster on " + cluster.Name, Fix: moduleApply,
		Check: allows(guardClusterStatement, cluster.ARN())}}
	for _, host := range pull {
		held = append(held, Held{What: "read on " + host, Fix: moduleAppRegistries,
			Check: allows(guardReadStatement, ecrRepositories(cluster.Partition, host, "*"))})
	}
	if push != "" {
		held = append(held, Held{What: "push to " + push, Fix: moduleGuardRegistry,
			Check: allows(guardPushStatement, guardRepositories(cluster.Partition, push))})
	}
	return held
}

// allowedResources reads the role's inline policy and lists, by statement, the resources it allows. A policy that is
// not there allows none.
func allowedResources(ctx context.Context, runner *Runner, cluster EKSCluster, roleName, policyName string) (
	map[string]stringList, error) {
	document, found, err := rolePolicy(ctx, runner, cluster, roleName, policyName)
	allowed := map[string]stringList{}
	if err != nil || !found {
		return allowed, err
	}
	var policy struct {
		Statement []struct {
			Sid      string     `json:"Sid"`
			Effect   string     `json:"Effect"`
			Resource stringList `json:"Resource"`
		} `json:"Statement"`
	}
	if err := json.Unmarshal(decodedDocument(document), &policy); err != nil {
		return nil, fmt.Errorf("the inline policy %s of %s could not be read: %w", policyName, roleName, err)
	}
	for _, statement := range policy.Statement {
		if strings.EqualFold(statement.Effect, "Allow") {
			allowed[statement.Sid] = append(allowed[statement.Sid], statement.Resource...)
		}
	}
	return allowed, nil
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
// inherited, that pulls: a built-in one, known by its ID, or one whose definition, read by its ID, allows the pull.
// A registry with anonymous pull needs none.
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
		if pullingRole(id) {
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

// roleIDOf is the ID of the assignment's role: the GUID that ends its role definition ID.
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

// PlanGuardEKS plans Guard's access in the agent role's inline policy, and the removal of its push to every repository
// but registries.Push's, which runs once the agent runs without it: until then the policy keeps that push. On a
// Terraform module's role it plans no removal, as connect changes none of its rights.
func PlanGuardEKS(ctx context.Context, runner *Runner, input Input, registries Registries) (NodeDeletion, Plan) {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: "your AWS CLI credentials (aws)"}
	pull := hostsMatching(registries.Images, ecrHost)
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}, Plan{}
	}
	cluster := agent.cluster
	policyName := guardPolicyOf(cluster)
	removal := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: plan.Credential}
	var stale []string
	if !agent.module {
		stale = stalePushes(ctx, runner, cluster, agent.name, policyName, guardRepositories(cluster.Partition,
			registries.Push))
	}
	if len(stale) > 0 {
		removal.Steps = []Step{stalePushPolicyStep(runner, cluster, agent.name, policyName,
			guardRegistryPolicy(cluster, pull, registries.Push), stale)}
	}
	does, gives := []string{"read this cluster"}, []string{"sign in to ECR", "describe this cluster"}
	if len(pull) > 0 {
		does = append(does, "read your apps' images")
		gives = append(gives, "pull images from the ECR registries your apps' images come from")
	}
	if registries.Push != "" {
		does = append(does, "push Guard's patched images")
		gives = append(gives, "push Guard's patched images under guard/ in "+registries.Push)
	}
	if !agent.module {
		plan.note("The role below may " + listed(gives) + ". It cannot delete an image or a repository.")
	}
	plan.Steps = agent.steps(runner, inlinePolicyStep(runner, cluster, agent.name, policyName,
		guardRegistryPolicy(cluster, pull, registries.Push, stale...), "Allow "+agent.name+" to "+listed(does),
		"The inline policy "+policyName+" lets it "+listed(gives)+". The policy is named for this cluster, so "+
			"it never replaces another cluster's."))
	plan.Held = agent.held(runner, guardPolicyHeld(runner, cluster, agent.name, policyName, pull,
		registries.Push)...)
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}, removal
}

// PlanGuardAKS plans Guard's access, and the removal of the agent identity's Guard push access to every registry but
// registries.Push, which runs once the agent runs without it. A failed read leaves both plans empty but its blocker.
func PlanGuardAKS(ctx context.Context, runner *Runner, input Input, registries Registries) (NodeDeletion, Plan) {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	push := hostOf(registries.Push)
	pull := hostsMatching(registries.Images, acrHost)
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}, Plan{}
	}
	cluster := agent.cluster
	var extended *roleDefinition
	if !agent.module {
		if extended, ok = roleToDefine(ctx, runner, &plan, cluster.Subscription, clusterReader); !ok {
			return NodeDeletion{Plan: plan}, Plan{}
		}
	}
	subscriptions := tenantSubscriptions(ctx, runner, cluster.Subscription)
	found := map[string]containerRegistry{}
	if len(pull) > 0 || push != "" {
		registries, err := acrRegistries(ctx, runner, subscriptions)
		if err != nil {
			plan.block("Azure would not list the container registries of subscription "+cluster.Subscription+": "+
				err.Error(), "Check that your sign-in may read them, and run this again. Nothing has been changed.")
			return NodeDeletion{Plan: plan}, Plan{}
		}
		found = registries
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
	gives := []string{"read this cluster"}
	if len(pull) > 0 {
		gives = append(gives, "pull images from the container registries your apps' images come from")
	}
	if push != "" {
		gives = append(gives, "push Guard's patched images to "+push)
	}
	if !agent.module {
		plan.note("The identity below may " + listed(gives) + ". It cannot delete an image or change a registry.")
	}
	plan.Steps, plan.Held = append(plan.Steps, agent.steps...), agent.held
	if !agent.module {
		plan.Steps = append(plan.Steps, roleDefinitionStep(runner, cluster.Subscription, clusterReader, extended))
	}
	agent.grant(&plan, clusterReaderAssignmentStep(runner, cluster, agent), "cluster read: \""+clusterReaderRole+
		"\" on "+cluster.Name, moduleApply)
	for _, host := range pull {
		if id := found[host].ID; id != "" && host != push {
			agent.grant(&plan, registryAssignmentStep(runner, cluster, agent, acrPull, host, id), "read on "+host,
				moduleAppRegistries)
		}
	}
	if push != "" {
		agent.grant(&plan, registryAssignmentStep(runner, cluster, agent, acrPush, push, found[push].ID),
			"push to "+registries.Push, moduleGuardRegistry)
	}
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)},
		stalePushRemoval(ctx, runner, agent, subscriptions, found[push].ID)
}

// PlanGuardOffAKS plans, for a connect with Guard off, the removal of the agent identity's Guard push access to every
// registry, which runs once the agent runs without it. A failed read plans none.
func PlanGuardOffAKS(ctx context.Context, runner *Runner, input Input) Plan {
	agent, ok := agentIdentityAKS(ctx, runner, &Plan{}, input, aksGuard)
	if !ok {
		return Plan{}
	}
	return stalePushRemoval(ctx, runner, agent, tenantSubscriptions(ctx, runner, agent.cluster.Subscription), "")
}

// stalePushRemoval plans, from one list of the agent identity's role assignments per subscription, the removal of
// its Guard AcrPush, known by its role ID, on every registry but keep. An identity not made yet holds none, and a
// Terraform module's identity keeps its rights.
func stalePushRemoval(ctx context.Context, runner *Runner, agent agentIdentity, subscriptions []string,
	keep string) Plan {
	removal := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	principal := agent.chosen.PrincipalID
	if principal == "" || agent.module {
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
			if roleIDOf(assignment) != acrPush.ID || assignment.Description != guardDescription(agent.cluster) ||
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

// listed joins phrases as a list: "a", "a and b", "a, b and c".
func listed(phrases []string) string {
	if len(phrases) < 2 {
		return strings.Join(phrases, "")
	}
	return strings.Join(phrases[:len(phrases)-1], ", ") + " and " + phrases[len(phrases)-1]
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

func registryAssignmentStep(runner *Runner, cluster AzureCluster, agent agentIdentity, role builtInRole, host,
	registry string) Step {
	why := "It lets the identity pull images from " + host + ", so Guard can scan and patch the apps' images."
	if role == acrPush {
		why = "It lets the identity pull images from " + host + " and push Guard's patched images there. Guard " +
			"never deletes an image."
	}
	return guardAssignmentStep(runner, cluster, agent, role.Name, role.ID, func(context.Context) (string, error) {
		return role.ID, nil
	}, registry, host, why)
}

func clusterReaderAssignmentStep(runner *Runner, cluster AzureCluster, agent agentIdentity) Step {
	lookup := rememberRole(func(ctx context.Context) (string, error) {
		return clusterReader.id(ctx, runner, cluster.Subscription)
	})
	return guardAssignmentStep(runner, cluster, agent, clusterReaderRole, shownRoleID(clusterReaderRole), lookup,
		cluster.ID(), cluster.Name+" only", "It lets the identity read this cluster, so Guard sees how it is set "+
			"up; the assignment's scope is this one cluster, and the role changes nothing.")
}

// guardAssignmentStep assigns the role roleID finds to the agent's identity on scope, with Guard's description for
// this cluster, so disconnect finds it. shown is the role's ID, or what stands for it, in the printed command.
func guardAssignmentStep(runner *Runner, cluster AzureCluster, agent agentIdentity, role, shown string,
	roleID func(ctx context.Context) (string, error), scope, on, why string) Step {
	subscription := subscriptionOf(scope)
	assign := func(principal, roleName string) Command {
		return Cmd(azureCLI, "role", "assignment", "create", "--subscription", subscription,
			"--assignee-object-id", principal, "--assignee-principal-type", managedIdentityPrincipal, "--role",
			roleName, "--scope", scope, "--description", guardDescription(cluster), "-o", "none")
	}
	principal := principalOf(runner, agent.show)
	return Step{
		Title: "Assign \"" + role + "\" to " + agent.chosen.Name + " on " + on,
		Why:   why,
		Commands: []string{assign(text.OrText(agent.chosen.PrincipalID, "<principal id of "+agent.chosen.Name+">"),
			shown).String()},
		Check: func(ctx context.Context) (bool, error) {
			found, err := roleID(ctx)
			if err != nil || found == "" {
				return false, err
			}
			id, err := principal(ctx)
			if err != nil || id == "" {
				return false, err
			}
			ids, err := scopeAssignments(ctx, runner, subscription, scope, found, id)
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
			note("assigning; Azure can take a few minutes to see a new identity or role")
			done, err := assignWhenListed(ctx, runner, roleID, func(roleName string) Command {
				return assign(id, roleName)
			})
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

// scopeAssignments lists the principal's assignments of role at exactly scope.
func scopeAssignments(ctx context.Context, runner *Runner, subscription, scope, role, principal string) (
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
	var custom []string
	if strings.EqualFold(subscription, cluster.Subscription) {
		custom = []string{clusterReaderRole, snapshotWriterRole}
	}
	return describedAssignments(ctx, runner, cluster, subscription, "", custom, acrPull.ID, acrPush.ID,
		logAnalyticsDataReader.ID)
}

func describedAssignments(ctx context.Context, runner *Runner, cluster AzureCluster, subscription, kept string,
	custom []string, roles ...string) ([]string, error) {
	for _, name := range custom {
		defined, err := customRoles(ctx, runner, subscription, name)
		if err != nil {
			return nil, err
		}
		for _, role := range defined {
			roles = append(roles, role.ID)
		}
	}
	var ids []string
	for _, role := range roles {
		var listed []roleAssignment
		if err := runner.JSON(ctx, Cmd(azureCLI, "role", "assignment", "list", "--subscription", subscription,
			"--role", role, "--all", "--fill-principal-name", "false", "-o", "json"), &listed); err != nil {
			return nil, err
		}
		for _, assignment := range listed {
			if assignment.Description == guardDescription(cluster) &&
				(kept == "" || !strings.EqualFold(assignment.Scope, kept)) {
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
		plan.Found = append(plan.Found, fmt.Sprintf("%d Guard role assignment(s) in subscription %s",
			len(ids), subscription))
		plan.Steps = append(plan.Steps, guardAssignmentRemovalStep(runner, cluster, subscription, ids))
	}
	return true
}

func guardAssignmentRemovalStep(runner *Runner, cluster AzureCluster, subscription string, idsAtPlan []string) Step {
	return describedAssignmentRemovalStep(runner, subscription, "Guard's role assignments in subscription "+
		subscription, "They let the agent's identity read this cluster, pull the apps' images, push Guard's patched "+
		"images, add snapshots to Guard's snapshot storage and read the cluster's audit logs. The patched images "+
		"stay in the registry. "+
		SnapshotsStay, idsAtPlan, func(ctx context.Context) ([]string, error) {
		return guardAssignmentsIn(ctx, runner, cluster, subscription)
	})
}

func describedAssignmentRemovalStep(runner *Runner, subscription, what, why string, idsAtPlan []string,
	assigned func(ctx context.Context) ([]string, error)) Step {
	cleanup := &lockedCleanup{what: what}
	return Step{
		Title:    "Remove " + what,
		Why:      why,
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
