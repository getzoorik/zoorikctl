package cloud

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	guardTitle = "Guard's registry access"

	acrPullRole = "AcrPull"

	acrPushRole = "AcrPush"

	guardAssignmentPrefix = "Zoorik Guard for "

	guardPolicyName = "ZoorikGuardRegistry"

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
	ID          string `json:"id"`
	LoginServer string `json:"loginServer"`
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

func guardRegistryPolicy(partition string, pull []string, push string) string {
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
	if push != "" {
		host, path, _ := strings.Cut(push, "/")
		prefix := "guard/*"
		if path != "" {
			prefix = path + "/guard/*"
		}
		statements = append(statements, map[string]any{"Sid": "PushPatchedImages", "Effect": "Allow",
			"Action": ecrPushActions, "Resource": ecrRepositories(partition, host, prefix)})
	}
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": statements})
}

func PlanGuardEKS(ctx context.Context, runner *Runner, input Input, registries Registries) NodeDeletion {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: guardTitle, Credential: "your AWS CLI credentials (aws)"}
	if registries.Push != "" && GuardRegistryCloud(registries.Push) != kube.CloudAWS {
		plan.block("The Guard registry "+registries.Push+" is not an ECR registry, and this is an EKS cluster.",
			"Pass --guard-registry with an ECR registry the cluster pulls from "+
				"(<account>.dkr.ecr.<region>.amazonaws.com[/path]), and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}
	}
	pull := hostsMatching(registries.Images, ecrHost)
	if len(pull) == 0 && registries.Push == "" {
		return NodeDeletion{Plan: plan}
	}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	cluster := agent.cluster
	policyName := guardPolicyOf(cluster)
	title := "Allow " + agent.name + " to read your apps' images"
	gives := "pull images from the ECR registries your apps' images come from"
	if registries.Push != "" {
		title += " and push Guard's patched images"
		gives += ", and push Guard's patched images under guard/ in " + registries.Push
	}
	plan.note("The role below may sign in to ECR, " + gives + ". It cannot delete an image or a repository.")
	plan.Steps = agent.steps(runner, inlinePolicyStep(runner, cluster, agent.name, policyName,
		guardRegistryPolicy(cluster.Partition, pull, registries.Push), title,
		"The inline policy "+policyName+" lets it sign in to ECR and "+gives+". The policy is named for this "+
			"cluster, so it never replaces another cluster's."))
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}
}

func PlanGuardAKS(ctx context.Context, runner *Runner, input Input, registries Registries) NodeDeletion {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: guardTitle, Credential: "your Azure CLI sign-in (az)"}
	push := hostOf(registries.Push)
	if push != "" && GuardRegistryCloud(push) != kube.CloudAzure {
		plan.block("The Guard registry "+registries.Push+" is not an Azure container registry, and this is an AKS "+
			"cluster.", "Pass --guard-registry with an Azure container registry the cluster pulls from "+
			"(<name>.azurecr.io[/path]), and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}
	}
	pull := hostsMatching(registries.Images, acrHost)
	if len(pull) == 0 && push == "" {
		return NodeDeletion{Plan: plan}
	}
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksGuard)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	cluster := agent.cluster
	found, err := acrRegistries(ctx, runner, tenantSubscriptions(ctx, runner, cluster.Subscription))
	if err != nil {
		plan.block("Azure would not list the container registries of subscription "+cluster.Subscription+": "+
			err.Error(), "Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}
	}
	if push != "" && found[push] == "" {
		plan.block("Your sign-in sees no container registry "+push+" in this cluster's Azure tenant.",
			"Pass --guard-registry with an Azure container registry of this tenant that the cluster pulls from, "+
				"or sign in with an account that can read "+push+", and run this again. Nothing has been changed.")
		return NodeDeletion{Plan: plan}
	}
	var unseen []string
	for _, host := range pull {
		if found[host] == "" {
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
		if id := found[host]; id != "" && host != push {
			plan.Steps = append(plan.Steps, registryAssignmentStep(runner, cluster, agent, acrPullRole, host, id))
		}
	}
	if push != "" {
		plan.Steps = append(plan.Steps, registryAssignmentStep(runner, cluster, agent, acrPushRole, push,
			found[push]))
	}
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner)}
}

func acrRegistries(ctx context.Context, runner *Runner, subscriptions []string) (map[string]string, error) {
	found := map[string]string{}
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
			found[strings.ToLower(registry.LoginServer)] = registry.ID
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
			assigned, err := assignWhenListed(ctx, runner, func(ctx context.Context) (string, error) {
				return role, nil
			}, func(roleName string) Command { return assign(id, roleName) })
			if err != nil {
				return err
			}
			if assigned == "" {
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
