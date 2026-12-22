package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	podIdentityService = "pods.eks.amazonaws.com"

	webIdentityAction = "sts:AssumeRoleWithWebIdentity"

	inlinePolicyNameLimit = 128

	clusterARNSessionTag = "aws:RequestTag/eks-cluster-arn"

	namespaceSessionTag = "aws:RequestTag/kubernetes-namespace"

	serviceAccountSessionTag = "aws:RequestTag/kubernetes-service-account"

	sourceARNKey = "aws:SourceArn"

	sourceAccountKey = "aws:SourceAccount"

	karpenterCheckStatement = "CheckKarpenterRole"
)

var clusterNameTags = []string{"eks:cluster-name", "aws:eks:cluster-name", "eks:eks-cluster-name"}

var vcpuQuotaCodes = []string{
	"L-1216C47A", "L-43DA4232", "L-6E869C2A", "L-74FC7D96", "L-DB2E81BA",
	"L-F7808C92", "L-1945791B", "L-417A185B", "L-2C3B7624", "L-7295265B",
	"L-34B43A08", "L-85EED4F7", "L-88CF9481", "L-3819A6DF", "L-B5D1601B",
	"L-7212CCBC", "L-6B0D517C", "L-E3A00192",
}

type iamRole struct {
	Role struct {
		Arn                      string          `json:"Arn"`
		AssumeRolePolicyDocument json.RawMessage `json:"AssumeRolePolicyDocument"`
		Tags                     []struct {
			Key   string `json:"Key"`
			Value string `json:"Value"`
		} `json:"Tags"`
	} `json:"Role"`
}

func (r iamRole) tag(key string) string {
	for _, tag := range r.Role.Tags {
		if strings.EqualFold(tag.Key, key) {
			return tag.Value
		}
	}
	return ""
}

type ownedRole struct {
	name   string
	role   iamRole
	exists bool
}

type podAssociation struct {
	ID                 string `json:"associationId"`
	RoleArn            string `json:"roleArn"`
	TargetRoleArn      string `json:"targetRoleArn"`
	DisableSessionTags bool   `json:"disableSessionTags"`
}

type stringList []string

func (l *stringList) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*l = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(data, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

func (l stringList) has(value string) bool {
	for _, item := range l {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

type trustStatement struct {
	Effect       string                           `json:"Effect"`
	Principal    json.RawMessage                  `json:"Principal"`
	NotPrincipal json.RawMessage                  `json:"NotPrincipal"`
	Action       stringList                       `json:"Action"`
	NotAction    json.RawMessage                  `json:"NotAction"`
	Condition    map[string]map[string]stringList `json:"Condition"`
}

func (s trustStatement) onlyPrincipal(kind, want string) bool {
	var named map[string]stringList
	if json.Unmarshal(s.Principal, &named) != nil || len(named) != 1 || len(named[kind]) == 0 {
		return false
	}
	for _, value := range named[kind] {
		if !strings.EqualFold(value, want) {
			return false
		}
	}
	return true
}

func (s trustStatement) onlyActions(allowed ...string) bool {
	if len(s.Action) == 0 || len(s.NotAction) > 0 || len(s.NotPrincipal) > 0 {
		return false
	}
	for _, action := range s.Action {
		if !stringList(allowed).has(action) {
			return false
		}
	}
	return true
}

func (s trustStatement) requires(operator, key, want string) bool {
	for name, conditions := range s.Condition {
		if name != operator {
			continue
		}
		for condition, values := range conditions {
			if strings.EqualFold(condition, key) && len(values) == 1 && values[0] == want {
				return true
			}
		}
	}
	return false
}

func nodeRemovalPolicy(cluster EKSCluster, roleName string, provisionerRoles []string) string {
	groups := "arn:" + cluster.Partition + ":autoscaling:" + cluster.Region + ":" + cluster.Account +
		":autoScalingGroup:*:autoScalingGroupName/*"
	role := "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + roleName
	quotas := make([]string, 0, len(vcpuQuotaCodes))
	for _, code := range vcpuQuotaCodes {
		quotas = append(quotas, "arn:"+cluster.Partition+":servicequotas:"+cluster.Region+":"+cluster.Account+
			":ec2/"+code)
	}
	ownedGroup := map[string]any{"autoscaling:ResourceTag/kubernetes.io/cluster/" + cluster.Name: "owned"}
	namedGroup := map[string]any{"autoscaling:ResourceTag/eks:cluster-name": cluster.Name}
	statements := []any{
		map[string]any{"Sid": "DescribeGroupsAndInstances", "Effect": "Allow",
			"Action": []string{"autoscaling:DescribeAutoScalingInstances", "autoscaling:DescribeAutoScalingGroups",
				"ec2:DescribeInstances", "ec2:DescribeVolumes"},
			"Resource": "*"},
		map[string]any{"Sid": "ReadMachineOffers", "Effect": "Allow",
			"Action": []string{"ec2:DescribeInstanceTypeOfferings", "ec2:DescribeInstanceTypes",
				"ec2:GetSpotPlacementScores", "ec2:DescribeAvailabilityZones"},
			"Resource": "*"},
		map[string]any{"Sid": "ConfirmOwnGrant", "Effect": "Allow",
			"Action": "iam:SimulatePrincipalPolicy", "Resource": role},
	}
	if len(provisionerRoles) > 0 {
		statements = append(statements, map[string]any{"Sid": karpenterCheckStatement, "Effect": "Allow",
			"Action": "iam:SimulatePrincipalPolicy", "Resource": provisionerRoles})
	}
	statements = append(statements,
		map[string]any{"Sid": "TerminateInThisClustersGroups", "Effect": "Allow",
			"Action": "autoscaling:TerminateInstanceInAutoScalingGroup", "Resource": groups,
			"Condition": map[string]any{"StringEquals": ownedGroup}},
		map[string]any{"Sid": "TerminateInThisClustersNodeGroups", "Effect": "Allow",
			"Action": "autoscaling:TerminateInstanceInAutoScalingGroup", "Resource": groups,
			"Condition": map[string]any{"StringEquals": namedGroup}},
		map[string]any{"Sid": "ReadVCPUQuotas", "Effect": "Allow",
			"Action": "servicequotas:GetServiceQuota", "Resource": quotas},
	)
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": statements})
}

func nodeRemovalPolicyOf(cluster EKSCluster) string {
	return boundedName(nodeRemovalPolicyName+"-", cluster.Name+"-"+shortHash(cluster.ARN()), inlinePolicyNameLimit)
}

func agentPodIdentityTrust(cluster EKSCluster) string {
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{
		"Effect":    "Allow",
		"Principal": map[string]any{"Service": podIdentityService},
		"Action":    []string{"sts:AssumeRole", "sts:TagSession"},
		"Condition": map[string]any{"StringEquals": map[string]any{
			sourceAccountKey:         cluster.Account,
			clusterARNSessionTag:     cluster.ARN(),
			namespaceSessionTag:      kube.AgentNamespace,
			serviceAccountSessionTag: kube.AgentServiceAccount}}}}})
}

func oidcProviderARN(cluster EKSCluster, issuerHostPath string) string {
	return "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":oidc-provider/" + issuerHostPath
}

func agentRoleNames(cluster EKSCluster) []string {
	return []string{
		boundedName(agentIdentityPrefix, cluster.Name, iamNameLimit),
		boundedName(agentIdentityPrefix, cluster.Name+"-"+cluster.Region, iamNameLimit),
	}
}

// agentRole is the IAM role the agent signs in with. module is set when a Terraform module made it: then its steps
// change none of its rights, and held lists the ones connect only checks.
type agentRole struct {
	cluster     EKSCluster
	via         string
	arn         string
	name        string
	reused      bool
	exists      bool
	autoMode    bool
	module      bool
	auditLogged bool
	association *podAssociation
}

func agentRoleEKS(ctx context.Context, runner *Runner, plan *Plan, input Input, p purpose) (agentRole, bool) {
	cluster, described, ok := signInEKS(ctx, runner, plan, input, p)
	if !ok {
		return agentRole{}, false
	}
	info := described.Cluster
	autoMode := described.autoModeOn()
	hostPath := strings.TrimPrefix(info.Identity.OIDC.Issuer, "https://")
	provider := oidcProviderARN(cluster, hostPath)
	plan.Found = append(plan.Found, "EKS "+text.OrText(info.Version, "version unknown")+", status "+
		text.OrText(info.Status, "unknown")+", OIDC issuer "+text.OrText(info.Identity.OIDC.Issuer, "none"))
	if autoMode {
		plan.Found = append(plan.Found, "EKS Auto Mode is on; it runs the Pod Identity Agent itself")
	}
	agent := kube.AgentNamespace + "/" + kube.AgentServiceAccount

	via, roleARN, reused := "", "", false
	var chosen iamRole
	if name, ok := roleOfAccount(input.Occupant, cluster.Account); ok && hostPath != "" {
		if role, exists, err := getRole(ctx, runner, cluster, name); err == nil && exists {
			irsa, pods := agentTrust(role, cluster, provider, hostPath)
			switch {
			case irsa:
				via, roleARN, reused, chosen = ViaIRSA, role.Role.Arn, true, role
				plan.Found = append(plan.Found, "Role "+roleARN+" already trusts "+agent+" through this cluster's IAM "+
					"OIDC provider, and nothing else")
			case !pods:
				plan.Found = append(plan.Found, "The agent's role "+role.Role.Arn+" may be assumed by more than "+agent+
					" on this cluster, so "+p.gives+" is not added to it")
			}
		}
	}
	var association *podAssociation
	if via == "" {
		found, err := agentAssociation(ctx, runner, cluster)
		if err != nil {
			plan.block("AWS would not read the EKS Pod Identity association of "+agent+": "+err.Error(),
				"Check that your credentials may list and describe the pod identity associations of "+cluster.ARN()+
					" (eks:ListPodIdentityAssociations, eks:DescribePodIdentityAssociation), and run this again. "+
					"Nothing has been changed.")
			return agentRole{}, false
		}
		association = found
	}
	if association != nil {
		role, why, err := associationUsable(ctx, runner, cluster, *association, provider, hostPath)
		if err != nil {
			plan.block("AWS would not read the role "+association.RoleArn+": "+err.Error(),
				"Check that your credentials may read IAM roles in account "+cluster.Account+", and run this again. "+
					"Nothing has been changed.")
			return agentRole{}, false
		}
		if why == "" {
			via, roleARN, reused, chosen = ViaPodIdentity, association.RoleArn, true, role
			plan.Found = append(plan.Found, "EKS Pod Identity already gives "+agent+" the role "+roleARN+", which "+
				"only "+agent+" on this cluster may assume")
		} else {
			plan.Found = append(plan.Found, "EKS Pod Identity gives "+agent+" the role "+association.RoleArn+", but "+
				why+"; the agent gets a role of its own, and the association is pointed at it")
		}
	}
	ownExists := false
	if via == "" {
		own, passed, err := agentOwnRole(ctx, runner, cluster)
		plan.Found = append(plan.Found, passed...)
		if err != nil {
			plan.block("AWS would not read the role "+strings.Join(agentRoleNames(cluster), " or ")+": "+err.Error(),
				"Check that your credentials may read IAM roles in account "+cluster.Account+", and run this again. "+
					"Nothing has been changed.")
			return agentRole{}, false
		}
		if own.name == "" {
			names := strings.Join(agentRoleNames(cluster), " and ")
			plan.block("The roles "+names+" both exist and neither is tagged "+clusterTag+"="+
				clusterTagValue(cluster.ARN())+", so zoorikctl will not use either for this cluster.",
				"Check what they are for, then delete or rename one of them, and run this again. Nothing has been "+
					"changed.")
			return agentRole{}, false
		}
		ownExists, chosen = own.exists, own.role
		roleARN = "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + own.name
		if own.exists && own.role.Role.Arn != "" {
			roleARN = own.role.Role.Arn
		}
		switch {
		case association != nil:
			via = ViaPodIdentity
		case own.exists:
			if _, pods := agentTrust(own.role, cluster, provider, hostPath); pods {
				via = ViaPodIdentity
			}
		}
		if via == "" {
			if !autoMode && !addonPresent(ctx, runner, cluster) && !addonAvailable(ctx, runner, cluster, info.Version) {
				plan.block("The Pod Identity Agent add-on is unavailable for this cluster (Kubernetes "+
					text.OrText(info.Version, "unknown")+"), so the agent has no way to receive a role.",
					"Upgrade the cluster to a Kubernetes version EKS offers the eks-pod-identity-agent add-on for "+
						"and run this again, or create an IAM role for IRSA yourself and connect with "+
						"--cloud-identity-client-id naming it. Nothing has been changed.")
				return agentRole{}, false
			}
			via = ViaPodIdentity
		}
	}
	module := chosen.tag(createdByTag) == createdByTerraform
	if module {
		plan.Module = roleNameOf(roleARN)
		plan.Found = append(plan.Found, "Role "+roleARN+" is tagged "+createdByTag+"="+createdByTerraform+", so its "+
			"rights and its EKS Pod Identity association are the Terraform module's and zoorikctl changes none of "+
			"them")
	}
	return agentRole{cluster: cluster, via: via, arn: roleARN, name: roleNameOf(roleARN), reused: reused,
		exists: ownExists, autoMode: autoMode, module: module, auditLogged: info.auditLogged(),
		association: association}, true
}

func (a agentRole) steps(runner *Runner, grant Step) []Step {
	var steps []Step
	if a.via == ViaPodIdentity && !a.autoMode {
		steps = append(steps, podIdentityAddonStep(runner, a.cluster,
			"It hands the agent its role. It is an AWS-managed DaemonSet in kube-system."))
	}
	if a.module {
		return steps
	}
	if !a.reused {
		steps = append(steps, agentRoleStep(runner, a.cluster, a.name, a.exists))
	}
	steps = append(steps, grant)
	if a.via == ViaPodIdentity {
		steps = append(steps, agentAssociationStep(runner, a.cluster, a.arn, a.name, a.association))
	}
	return steps
}

// held lists, on a Terraform module's role, the rights connect checks: its trust, its EKS Pod Identity association and
// rights.
func (a agentRole) held(runner *Runner, rights ...Held) []Held {
	if !a.module {
		return nil
	}
	var held []Held
	if !a.reused {
		held = append(held, heldBy(agentRoleStep(runner, a.cluster, a.name, a.exists), "the trust that lets "+
			kube.AgentNamespace+"/"+kube.AgentServiceAccount+" assume "+a.name, moduleApply))
	}
	if a.via == ViaPodIdentity {
		held = append(held, heldBy(agentAssociationStep(runner, a.cluster, a.arn, a.name, a.association),
			"the EKS Pod Identity association of "+kube.AgentNamespace+"/"+kube.AgentServiceAccount+" with "+a.name,
			moduleApply))
	}
	return append(held, rights...)
}

func (a agentRole) bind(runner *Runner) func(ctx context.Context) (Binding, error) {
	return func(ctx context.Context) (Binding, error) {
		role, exists, err := getRole(ctx, runner, a.cluster, a.name)
		if err != nil {
			return Binding{}, err
		}
		if !exists || role.Role.Arn == "" {
			return Binding{}, fmt.Errorf("the role %s was not found", a.name)
		}
		return Binding{Identity: role.Role.Arn, Via: a.via, Annotate: a.via == ViaIRSA}, nil
	}
}

func PlanNodeDeletionEKS(ctx context.Context, runner *Runner, input Input) NodeDeletion {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: PermissionTitle, Credential: "your AWS CLI credentials (aws)"}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksNodeDeletion)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	roles, ok := provisionerRolesEKS(ctx, runner, &plan, input.Target, agent.cluster, agent.autoMode)
	if !ok {
		return NodeDeletion{Plan: plan}
	}
	if !agent.module {
		plan.note("The role below may describe Auto Scaling groups, instances and their volumes, the instance " +
			"types on offer and the zones, read spot placement scores and the region's vCPU quotas, check its own " +
			"grant and Karpenter's, and terminate an instance in a group tagged for this cluster. It cannot launch a " +
			"machine or change a group's sizes.")
	}
	policyName := nodeRemovalPolicyOf(agent.cluster)
	plan.Steps = agent.steps(runner, nodeRemovalPolicyStep(runner, agent.cluster, agent.name, policyName, roles))
	plan.Held = agent.held(runner, nodeRemovalHeld(runner, agent.cluster, agent.name, policyName, roles)...)
	return NodeDeletion{Plan: plan, Bind: agent.bind(runner), roles: roles}
}

// nodeRemovalHeld lists what a Terraform module's node-removal policy must allow: everything zoorikctl writes, and the
// check of each Karpenter role connect found. The module checks only its default Karpenter role unless told the
// others in karpenter_role_arns.
func nodeRemovalHeld(runner *Runner, cluster EKSCluster, roleName, policyName string, roles []string) []Held {
	held := []Held{{What: "node removal and machine offers: the inline policy " + policyName + " as zoorikctl " +
		"writes it", Fix: moduleApply, Check: func(ctx context.Context) (bool, error) {
		document, found, err := rolePolicy(ctx, runner, cluster, roleName, policyName)
		if err != nil || !found {
			return false, err
		}
		return sameDocument(withoutStatement(document, karpenterCheckStatement),
			nodeRemovalPolicy(cluster, roleName, nil)), nil
	}}}
	if len(roles) == 0 {
		return held
	}
	fix := moduleApply
	if slices.ContainsFunc(roles, func(role string) bool { return role != karpenterControllerRole(cluster) }) {
		fix = "set the Terraform module's karpenter_role_arns to " + hclList(roles) + ", then apply it again"
	}
	return append(held, Held{What: "Karpenter's role check: iam:SimulatePrincipalPolicy on " +
		strings.Join(roles, ", "), Fix: fix, Check: func(ctx context.Context) (bool, error) {
		allowed, err := allowedResources(ctx, runner, cluster, roleName, policyName)
		if err != nil {
			return false, err
		}
		for _, role := range roles {
			if !allowed[karpenterCheckStatement].has(role) {
				return false, nil
			}
		}
		return true, nil
	}})
}

// karpenterControllerRole is the role connect gives the Karpenter controller it installs, which the Terraform module
// checks by default.
func karpenterControllerRole(cluster EKSCluster) string {
	return "arn:" + cluster.Partition + ":iam::" + cluster.Account + ":role/" + namesFor(cluster).controllerRole
}

// hclList writes values as a Terraform list of strings.
func hclList(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, `"`+value+`"`)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// rolePolicy reads the role's inline policy document. found is false when the role has none.
func rolePolicy(ctx context.Context, runner *Runner, cluster EKSCluster, roleName, policyName string) (
	json.RawMessage, bool, error) {
	var got struct {
		PolicyDocument json.RawMessage `json:"PolicyDocument"`
	}
	err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role-policy", "--role-name", roleName,
		"--policy-name", policyName)...), &got)
	switch {
	case NotFound(err):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return got.PolicyDocument, true, nil
}

// withoutStatement is the policy document without the statement sid.
func withoutStatement(document json.RawMessage, sid string) json.RawMessage {
	var policy map[string]any
	if json.Unmarshal(decodedDocument(document), &policy) != nil {
		return document
	}
	statements, _ := policy["Statement"].([]any)
	kept := make([]any, 0, len(statements))
	for _, statement := range statements {
		if named, _ := statement.(map[string]any); named == nil || named["Sid"] != sid {
			kept = append(kept, statement)
		}
	}
	if statements != nil {
		policy["Statement"] = kept
	}
	trimmed, err := json.Marshal(policy)
	if err != nil {
		return document
	}
	return trimmed
}

func provisionerRolesEKS(ctx context.Context, runner *Runner, plan *Plan, target *kube.Target, cluster EKSCluster,
	autoMode bool) ([]string, bool) {
	if autoMode {
		var described struct {
			Cluster struct {
				RoleArn string `json:"roleArn"`
			} `json:"cluster"`
		}
		describe := Cmd(awsCLI, awsArgs(cluster, "eks", "describe-cluster", "--name", cluster.Name)...)
		if err := runner.JSON(ctx, describe, &described); err != nil {
			plan.block("AWS would not describe the cluster: "+err.Error(),
				"Check that your credentials may read "+cluster.ARN()+" (`"+describe.String()+"`), and run this "+
					"again. Nothing has been changed.")
			return nil, false
		}
		if described.Cluster.RoleArn == "" {
			plan.note("AWS names no cluster role for " + cluster.Name + ", so the agent cannot check the customer's " +
				"rules on the role EKS Auto Mode starts machines with.")
			return nil, true
		}
		plan.Found = append(plan.Found, "EKS Auto Mode starts machines with the cluster role "+
			described.Cluster.RoleArn)
		return []string{described.Cluster.RoleArn}, true
	}
	accounts, err := kube.KarpenterAccounts(ctx, target)
	if err != nil {
		plan.block("Karpenter's controllers on this cluster could not be read: "+err.Error(),
			"Check that your kube credentials may read Deployments and ServiceAccounts, and run this again. "+
				"Nothing has been changed.")
		return nil, false
	}
	if len(accounts) == 0 {
		role := karpenterControllerRole(cluster)
		plan.Found = append(plan.Found, "No Karpenter controller runs yet, so Karpenter's role is "+role+
			", the one connect creates")
		return []string{role}, true
	}
	var roles []string
	for _, account := range accounts {
		subject := account.Namespace + "/" + account.Name
		role := account.RoleARN
		if role == "" {
			associated, err := serviceAccountRole(ctx, runner, cluster, account.Namespace, account.Name)
			if err != nil {
				plan.block("AWS would not read the EKS Pod Identity association of "+subject+": "+err.Error(),
					"Check that your credentials may list and describe the pod identity associations of "+
						cluster.ARN()+", and run this again. Nothing has been changed.")
				return nil, false
			}
			role = associated
		}
		if role == "" {
			plan.note("Karpenter runs as " + subject + ", which has no IAM role through IRSA or EKS Pod Identity, " +
				"so the agent cannot check the customer's rules on Karpenter's role.")
			continue
		}
		plan.Found = append(plan.Found, "Karpenter runs as "+subject+" with the role "+role)
		if !stringList(roles).has(role) {
			roles = append(roles, role)
		}
	}
	return roles, true
}

func serviceAccountRole(ctx context.Context, runner *Runner, cluster EKSCluster, namespace, name string) (string,
	error) {
	ids, err := associationIDs(ctx, runner, cluster, namespace, name)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	association, err := describeAssociation(ctx, runner, cluster, ids[0])
	if err != nil {
		return "", err
	}
	return association.RoleArn, nil
}

func planCleanupEKS(ctx context.Context, runner *Runner, plan *Plan, cluster EKSCluster, occupant string) {
	policy := nodeRemovalPolicyOf(cluster)
	own, _, err := agentOwnRole(ctx, runner, cluster)
	if err != nil {
		plan.block("AWS would not read the role "+strings.Join(agentRoleNames(cluster), " or ")+": "+err.Error(),
			"Check that your credentials may read IAM roles in account "+cluster.Account+", and run this disconnect "+
				"again. Nothing has been changed.")
		return
	}
	association, err := agentAssociation(ctx, runner, cluster)
	if err != nil {
		plan.block("AWS would not read the EKS Pod Identity association of "+kube.AgentNamespace+"/"+
			kube.AgentServiceAccount+": "+err.Error(),
			"Check that your credentials may list and describe the pod identity associations of "+cluster.ARN()+
				", and run this disconnect again. Nothing has been changed.")
		return
	}

	var holders []string
	if own.exists {
		holders = append(holders, own.name)
		plan.Found = append(plan.Found, "Role "+own.role.Role.Arn+", tagged "+clusterTag+"="+
			clusterTagValue(cluster.ARN()))
	} else {
		plan.Found = append(plan.Found, "No role "+strings.Join(agentRoleNames(cluster), " or ")+" tagged for this "+
			"cluster")
	}
	var others []string
	if name, ok := roleOfAccount(occupant, cluster.Account); ok {
		others = append(others, name)
	}
	if association != nil {
		if name, ok := roleOfAccount(association.RoleArn, cluster.Account); ok {
			others = append(others, name)
		}
	}
	for _, name := range others {
		if stringList(holders).has(name) {
			continue
		}
		if present, err := hasInlinePolicy(ctx, runner, cluster, name, policy); err == nil && !present {
			continue
		}
		holders = append(holders, name)
		plan.Found = append(plan.Found, "Role "+name+", which the agent used, may hold the inline policy "+policy)
	}
	for _, name := range holders {
		plan.Steps = append(plan.Steps, policyRemovalStep(runner, cluster, name, policy,
			"It let the role terminate instances in this cluster's Auto Scaling groups."))
	}
	var checked stringList
	for _, name := range append(append([]string{}, holders...), others...) {
		if checked.has(name) {
			continue
		}
		checked = append(checked, name)
		for _, guard := range []struct{ policy, why string }{{guardPolicyOf(cluster), guardPolicyRemoved},
			{snapshotPolicyOf(cluster), snapshotPolicyRemoved}, {auditPolicyOf(cluster), auditPolicyRemoved}} {
			if present, err := hasInlinePolicy(ctx, runner, cluster, name, guard.policy); err == nil && !present {
				continue
			}
			plan.Found = append(plan.Found, "Role "+name+" holds the inline policy "+guard.policy)
			plan.Steps = append(plan.Steps, policyRemovalStep(runner, cluster, name, guard.policy, guard.why))
		}
	}
	switch {
	case own.exists && own.role.tag(createdByTag) == createdByZoorikctl:
		plan.Steps = append(plan.Steps, ownRoleRemoval(ctx, runner, cluster, own)...)
	case own.exists:
		plan.note("Role " + own.name + " is not tagged " + createdByTag + "=" + createdByZoorikctl + ", so it stays, " +
			"without Zoorik's policy: remove it where you made it.")
	}
	plan.note("The EKS Pod Identity Agent add-on and the cluster's IAM OIDC provider stay; other workloads may use " +
		"them. A role zoorikctl did not create keeps everything else it holds.")
}

func policyRemovalStep(runner *Runner, cluster EKSCluster, roleName, policy, why string) Step {
	deletePolicy := Cmd(awsCLI, awsArgs(cluster, "iam", "delete-role-policy", "--role-name", roleName,
		"--policy-name", policy)...)
	policyGone := func(ctx context.Context) (bool, error) {
		present, err := hasInlinePolicy(ctx, runner, cluster, roleName, policy)
		return err == nil && !present, err
	}
	return Step{
		Title:    "Remove the inline policy " + policy + " from " + roleName,
		Why:      why,
		Commands: []string{deletePolicy.String()},
		Check:    policyGone,
		Apply: func(ctx context.Context, note func(string)) error {
			gone, err := policyGone(ctx)
			if err != nil || gone {
				return err
			}
			return runner.Run(ctx, deletePolicy)
		},
	}
}

func ownRoleRemoval(ctx context.Context, runner *Runner, cluster EKSCluster, own ownedRole) []Step {
	associations := func(ctx context.Context) ([]string, error) {
		return associationsOf(ctx, runner, cluster, own.role.Role.Arn)
	}
	dissociate := func(id string) Command {
		return Cmd(awsCLI, awsArgs(cluster, "eks", "delete-pod-identity-association", "--cluster-name",
			cluster.Name, "--association-id", id)...)
	}
	idsAtPlan, err := associations(ctx)
	if err != nil || len(idsAtPlan) == 0 {
		idsAtPlan = []string{"<association id>"}
	}
	dissociations := make([]string, 0, len(idsAtPlan))
	for _, id := range idsAtPlan {
		dissociations = append(dissociations, dissociate(id).String())
	}
	deleteRole := Cmd(awsCLI, awsArgs(cluster, "iam", "delete-role", "--role-name", own.name)...)
	roleGone := func(ctx context.Context) (bool, error) {
		_, exists, err := getRole(ctx, runner, cluster, own.name)
		return err == nil && !exists, err
	}
	return []Step{
		{
			Title:    "Remove the pod identity association of " + kube.AgentNamespace + "/" + kube.AgentServiceAccount,
			Why:      "It handed " + own.name + " to the agent's service account on this cluster.",
			Commands: dissociations,
			Check: func(ctx context.Context) (bool, error) {
				ids, err := associations(ctx)
				return err == nil && len(ids) == 0, err
			},
			Apply: func(ctx context.Context, note func(string)) error {
				ids, err := associations(ctx)
				if err != nil {
					return err
				}
				for _, id := range ids {
					if err := runner.Run(ctx, dissociate(id)); err != nil {
						return err
					}
				}
				return nil
			},
		},
		{
			Title: "Delete the role " + own.name,
			Why: "zoorikctl created it for this cluster, tagged " + clusterTag + "=" + clusterTagValue(cluster.ARN()) +
				" and " + createdByTag + "=" + createdByZoorikctl + ".",
			Commands: []string{deleteRole.String()},
			Check:    roleGone,
			Apply: func(ctx context.Context, note func(string)) error {
				gone, err := roleGone(ctx)
				if err != nil || gone {
					return err
				}
				return runner.Run(ctx, deleteRole)
			},
		},
	}
}

func signInEKS(ctx context.Context, runner *Runner, plan *Plan, input Input, p purpose) (EKSCluster,
	eksDescription, bool) {
	if !runner.Available(awsCLI) {
		plan.blockTooling("`aws` is not installed on this machine, so "+p.aim+" from here.",
			"Install the AWS CLI v2, sign in as someone allowed to "+p.allowed+", and "+again(p.removal)+
				". Nothing has been changed.")
		return EKSCluster{}, eksDescription{}, false
	}
	cluster, err := resolveEKSCluster(ctx, runner, input)
	if err != nil && input.Resource == nil && input.Kept != nil {
		if kept, keptErr := eksClusterOf(*input.Kept); keptErr == nil {
			plan.Found = append(plan.Found, "The nodes did not lead to the EKS cluster ("+text.OneLine(err.Error())+
				"), so the cluster resource the agent holds is used")
			cluster, err = kept, nil
		}
	}
	if err != nil {
		plan.block(err.Error(), unresolvedEKS(err, p.removal))
		return EKSCluster{}, eksDescription{}, false
	}
	described, ok := describeEKSCluster(ctx, runner, plan, cluster, p)
	if !ok {
		return EKSCluster{}, eksDescription{}, false
	}
	if resource, parsed := kube.ParseClusterResource(described.Cluster.Arn); parsed {
		if exact, err := eksClusterOf(resource); err == nil {
			cluster = exact
			plan.Cluster = cluster.ARN()
		}
	}
	if mismatch := eksTargetMismatch(ctx, runner, input.Target, cluster, described); mismatch != "" {
		plan.block(mismatch, wrongCluster(p.removal))
		return EKSCluster{}, eksDescription{}, false
	}
	plan.Matched = true
	return cluster, described, true
}

func unresolvedEKS(err error, removal bool) string {
	var failed *CommandError
	switch {
	case errors.As(err, &failed):
		return "Check that your AWS CLI credentials are current (`aws sso login`, or AWS_PROFILE) and may list the " +
			"EKS clusters of the region, and " + again(removal) + ". Nothing has been changed."
	case removal:
		return "zoorikctl could not tell from the nodes and the API server which EKS cluster this is. Nothing has " +
			"been changed."
	}
	return "Pass --cluster-resource-id with the EKS cluster's ARN (arn:aws:eks:<region>:<account>:cluster/<name>). " +
		"Nothing has been changed."
}

func eksTargetMismatch(ctx context.Context, runner *Runner, target *kube.Target, cluster EKSCluster,
	described eksDescription) string {
	endpoint := described.Cluster.Endpoint
	if endpoint != "" && serverHost(endpoint) == serverHost(target.ServerURL) {
		return ""
	}
	instance, err := kube.AWSInstanceID(ctx, target)
	if err == nil && instance != "" && instanceOfCluster(ctx, runner, cluster, instance) {
		return ""
	}
	return fmt.Sprintf("The EKS cluster %s is not the cluster %s reaches: it answers at %s, %s answers at %s, and "+
		"no node of %s was found to be an instance of %s.", cluster.ARN(), target.ContextName,
		text.OrText(serverHost(endpoint), "an unknown address"), target.ContextName, serverHost(target.ServerURL),
		target.ContextName, cluster.Name)
}

func instanceOfCluster(ctx context.Context, runner *Runner, cluster EKSCluster, instance string) bool {
	var described struct {
		Reservations []struct {
			Instances []struct {
				Tags []struct {
					Key   string `json:"Key"`
					Value string `json:"Value"`
				} `json:"Tags"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "ec2", "describe-instances", "--instance-ids", instance)...),
		&described) != nil {
		return false
	}
	for _, reservation := range described.Reservations {
		for _, found := range reservation.Instances {
			for _, tag := range found.Tags {
				if tag.Key == "kubernetes.io/cluster/"+cluster.Name {
					return true
				}
				if stringList(clusterNameTags).has(tag.Key) && tag.Value == cluster.Name {
					return true
				}
			}
		}
	}
	return false
}

func agentOwnRole(ctx context.Context, runner *Runner, cluster EKSCluster) (ownedRole, []string, error) {
	var passed []string
	free := ""
	for _, name := range agentRoleNames(cluster) {
		role, exists, err := getRole(ctx, runner, cluster, name)
		if err != nil {
			return ownedRole{}, passed, err
		}
		switch {
		case !exists:
			if free == "" {
				free = name
			}
		case taggedFor(role.tag(clusterTag), cluster.ARN()):
			return ownedRole{name: name, role: role, exists: true}, passed, nil
		default:
			owner := "without the tag " + clusterTag
			if tag := role.tag(clusterTag); tag != "" {
				owner = "for another cluster (" + clusterTag + "=" + tag + ")"
			}
			passed = append(passed, "The role "+name+" exists "+owner+", so zoorikctl leaves it alone")
		}
	}
	return ownedRole{name: free}, passed, nil
}

// associationUsable reads the role the association hands the agent, and says why the agent may not keep it: "" when it
// may.
func associationUsable(ctx context.Context, runner *Runner, cluster EKSCluster, association podAssociation,
	provider, hostPath string) (iamRole, string, error) {
	if association.TargetRoleArn != "" {
		return iamRole{}, "it hands the agent the role " + association.TargetRoleArn + " in another account", nil
	}
	name, ok := roleOfAccount(association.RoleArn, cluster.Account)
	if !ok {
		return iamRole{}, "that role is not in account " + cluster.Account, nil
	}
	role, exists, err := getRole(ctx, runner, cluster, name)
	if err != nil {
		return iamRole{}, "", err
	}
	if !exists {
		return iamRole{}, "that role no longer exists", nil
	}
	if _, pods := agentTrust(role, cluster, provider, hostPath); !pods {
		return iamRole{}, "its trust lets more than " + kube.AgentNamespace + "/" + kube.AgentServiceAccount +
			" on this cluster assume it", nil
	}
	return role, "", nil
}

func agentRoleStep(runner *Runner, cluster EKSCluster, roleName string, exists bool) Step {
	agent := kube.AgentNamespace + "/" + kube.AgentServiceAccount
	trust := agentPodIdentityTrust(cluster)
	why := "The role the agent signs in to AWS with. Only EKS Pod Identity may assume it, and only for " +
		agent + " on this cluster: its trust checks the session tags EKS sets for the cluster, namespace and " +
		"service account."
	tag := clusterTagValue(cluster.ARN())
	create := Cmd(awsCLI, awsArgs(cluster, "iam", "create-role", "--role-name", roleName,
		"--assume-role-policy-document", trust, "--tags", "Key="+clusterTag+",Value="+tag,
		"Key="+createdByTag+",Value="+createdByZoorikctl)...)
	update := Cmd(awsCLI, awsArgs(cluster, "iam", "update-assume-role-policy", "--role-name", roleName,
		"--policy-document", trust)...)
	state := func(ctx context.Context) (bool, bool, error) {
		role, present, err := getRole(ctx, runner, cluster, roleName)
		if err != nil || !present {
			return present, false, err
		}
		return true, sameDocument(role.Role.AssumeRolePolicyDocument, trust), nil
	}
	title, command := "Create the role "+roleName, create
	if exists {
		title, command = "Let only "+agent+" on "+cluster.Name+" assume the role "+roleName, update
	}
	return Step{
		Title:    title,
		Why:      why + " The tag " + clusterTag + "=" + tag + " lets disconnect find it.",
		Commands: []string{command.String()},
		Check: func(ctx context.Context) (bool, error) {
			present, trusted, err := state(ctx)
			return present && trusted, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			present, trusted, err := state(ctx)
			switch {
			case err != nil:
				return err
			case !present:
				return runner.Run(ctx, create)
			case trusted:
				return nil
			}
			note("replacing the trust policy of " + roleName)
			return runner.Run(ctx, update)
		},
	}
}

func nodeRemovalPolicyStep(runner *Runner, cluster EKSCluster, roleName, policyName string,
	provisionerRoles []string) Step {
	checks := "confirm its own grant with a policy simulation"
	if len(provisionerRoles) > 0 {
		checks = "confirm its own grant and check Karpenter's role " + strings.Join(provisionerRoles, ", ") +
			" with a policy simulation"
	}
	return inlinePolicyStep(runner, cluster, roleName, policyName, nodeRemovalPolicy(cluster, roleName,
		provisionerRoles),
		"Allow "+roleName+" to read machine offers and remove drained machines of "+cluster.Name+" only",
		"The inline policy "+policyName+" lets it describe Auto Scaling groups, EC2 instances and "+
			"their EBS volumes, "+checks+", and terminate an instance only in a group of this region tagged "+
			"kubernetes.io/cluster/"+cluster.Name+"=owned or eks:cluster-name="+cluster.Name+". Before Zoorik plans "+
			"new machines it may read the instance types on offer, the zones, spot placement scores and the "+
			"account's vCPU quotas in this region. It cannot launch a machine or change a group's sizes. IAM cannot "+
			"require ShouldDecrementDesiredCapacity; the agent always sends it as true. The policy is named for "+
			"this cluster, so it never replaces another cluster's.")
}

func inlinePolicyStep(runner *Runner, cluster EKSCluster, roleName, policyName, policy, title, why string) Step {
	put := Cmd(awsCLI, awsArgs(cluster, "iam", "put-role-policy", "--role-name", roleName, "--policy-name",
		policyName, "--policy-document", policy)...)
	current := func(ctx context.Context) (bool, error) {
		var got struct {
			PolicyDocument json.RawMessage `json:"PolicyDocument"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role-policy", "--role-name", roleName,
			"--policy-name", policyName)...), &got)
		if NotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return sameDocument(got.PolicyDocument, policy), nil
	}
	return Step{
		Title:    title,
		Why:      why,
		Commands: []string{put.String()},
		Check:    current,
		Apply: func(ctx context.Context, note func(string)) error {
			done, err := current(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, put)
		},
	}
}

func agentAssociationStep(runner *Runner, cluster EKSCluster, roleARN, roleName string,
	existing *podAssociation) Step {
	agent := kube.AgentNamespace + "/" + kube.AgentServiceAccount
	create := Cmd(awsCLI, awsArgs(cluster, "eks", "create-pod-identity-association", "--cluster-name", cluster.Name,
		"--namespace", kube.AgentNamespace, "--service-account", kube.AgentServiceAccount, "--role-arn", roleARN)...)
	update := func(association podAssociation) Command {
		args := []string{"eks", "update-pod-identity-association", "--cluster-name", cluster.Name,
			"--association-id", association.ID, "--role-arn", roleARN}
		if association.DisableSessionTags {
			args = append(args, "--no-disable-session-tags")
		}
		return Cmd(awsCLI, awsArgs(cluster, args...)...)
	}
	title, command := "Give "+agent+" the role "+roleName, create
	if existing != nil {
		title, command = "Point the pod identity association of "+agent+" at "+roleName, update(*existing)
	}
	bound := func(association *podAssociation) bool {
		return association != nil && strings.EqualFold(association.RoleArn, roleARN) &&
			!association.DisableSessionTags && association.TargetRoleArn == ""
	}
	return Step{
		Title: title,
		Why: "An EKS Pod Identity association: only that service account on this cluster receives the role's " +
			"credentials, with the session tags the role's trust checks.",
		Commands: []string{command.String()},
		Check: func(ctx context.Context) (bool, error) {
			association, err := agentAssociation(ctx, runner, cluster)
			return bound(association), err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			association, err := agentAssociation(ctx, runner, cluster)
			switch {
			case err != nil:
				return err
			case association == nil:
				return runner.Run(ctx, create)
			case bound(association):
				return nil
			case association.TargetRoleArn != "":
				return fmt.Errorf("the pod identity association %s also hands the agent the role %s in another "+
					"account; remove its target role and run this again", association.ID, association.TargetRoleArn)
			}
			note("pointing the association " + association.ID + " at " + roleName)
			return runner.Run(ctx, update(*association))
		},
	}
}

func getRole(ctx context.Context, runner *Runner, cluster EKSCluster, name string) (iamRole, bool, error) {
	var role iamRole
	err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role", "--role-name", name)...), &role)
	if NotFound(err) {
		return iamRole{}, false, nil
	}
	if err != nil {
		return iamRole{}, false, err
	}
	return role, true, nil
}

func hasInlinePolicy(ctx context.Context, runner *Runner, cluster EKSCluster, roleName, policy string) (bool,
	error) {
	err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "iam", "get-role-policy", "--role-name", roleName,
		"--policy-name", policy)...))
	if NotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func agentAssociations(ctx context.Context, runner *Runner, cluster EKSCluster) ([]string, error) {
	return associationIDs(ctx, runner, cluster, kube.AgentNamespace, kube.AgentServiceAccount)
}

func associationIDs(ctx context.Context, runner *Runner, cluster EKSCluster, namespace, serviceAccount string) (
	[]string, error) {
	var listed struct {
		Associations []struct {
			AssociationID string `json:"associationId"`
		} `json:"associations"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "list-pod-identity-associations",
		"--cluster-name", cluster.Name, "--namespace", namespace, "--service-account", serviceAccount)...),
		&listed); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(listed.Associations))
	for _, association := range listed.Associations {
		ids = append(ids, association.AssociationID)
	}
	return ids, nil
}

func describeAssociation(ctx context.Context, runner *Runner, cluster EKSCluster, id string) (*podAssociation,
	error) {
	var described struct {
		Association podAssociation `json:"association"`
	}
	if err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-pod-identity-association",
		"--cluster-name", cluster.Name, "--association-id", id)...), &described); err != nil {
		return nil, err
	}
	if described.Association.ID == "" {
		described.Association.ID = id
	}
	return &described.Association, nil
}

func agentAssociation(ctx context.Context, runner *Runner, cluster EKSCluster) (*podAssociation, error) {
	ids, err := agentAssociations(ctx, runner, cluster)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return describeAssociation(ctx, runner, cluster, ids[0])
}

func associationsOf(ctx context.Context, runner *Runner, cluster EKSCluster, roleARN string) ([]string, error) {
	ids, err := agentAssociations(ctx, runner, cluster)
	if err != nil {
		return nil, err
	}
	var matched []string
	for _, id := range ids {
		association, err := describeAssociation(ctx, runner, cluster, id)
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(association.RoleArn, roleARN) {
			matched = append(matched, id)
		}
	}
	return matched, nil
}

func addonPresent(ctx context.Context, runner *Runner, cluster EKSCluster) bool {
	return runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-addon", "--cluster-name", cluster.Name,
		"--addon-name", podIdentityAddon)...)) == nil
}

func addonAvailable(ctx context.Context, runner *Runner, cluster EKSCluster, version string) bool {
	if version == "" {
		return false
	}
	var listed struct {
		Addons []struct {
			AddonVersions []json.RawMessage `json:"addonVersions"`
		} `json:"addons"`
	}
	if runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "eks", "describe-addon-versions", "--addon-name",
		podIdentityAddon, "--kubernetes-version", version)...), &listed) != nil {
		return false
	}
	for _, addon := range listed.Addons {
		if len(addon.AddonVersions) > 0 {
			return true
		}
	}
	return false
}

func roleOfAccount(arn, account string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(arn), ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "iam" || parts[4] != account ||
		!strings.HasPrefix(parts[5], "role/") {
		return "", false
	}
	return roleNameOf(arn), true
}

func roleNameOf(arn string) string {
	return arn[strings.LastIndex(arn, "/")+1:]
}

func trustStatements(document json.RawMessage) []trustStatement {
	var parsed struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if json.Unmarshal(decodedDocument(document), &parsed) != nil {
		return nil
	}
	var many []trustStatement
	if json.Unmarshal(parsed.Statement, &many) == nil {
		return many
	}
	var one trustStatement
	if json.Unmarshal(parsed.Statement, &one) == nil {
		return []trustStatement{one}
	}
	return nil
}

func agentTrust(role iamRole, cluster EKSCluster, provider, hostPath string) (bool, bool) {
	irsa, pods := false, false
	for _, statement := range trustStatements(role.Role.AssumeRolePolicyDocument) {
		if !strings.EqualFold(statement.Effect, "Allow") {
			continue
		}
		switch {
		case irsaStatement(statement, provider, hostPath):
			irsa = true
		case podIdentityStatement(statement, cluster):
			pods = true
		default:
			return false, false
		}
	}
	return irsa, pods
}

func irsaStatement(statement trustStatement, provider, hostPath string) bool {
	return hostPath != "" && statement.onlyPrincipal("Federated", provider) &&
		statement.onlyActions(webIdentityAction) &&
		statement.requires("StringEquals", hostPath+":sub", AgentSubject()) &&
		statement.requires("StringEquals", hostPath+":aud", stsAudience)
}

func podIdentityStatement(statement trustStatement, cluster EKSCluster) bool {
	boundToCluster := statement.requires("StringEquals", clusterARNSessionTag, cluster.ARN()) ||
		statement.requires("ArnEquals", sourceARNKey, cluster.ARN()) ||
		statement.requires("StringEquals", sourceARNKey, cluster.ARN())
	return boundToCluster && statement.onlyPrincipal("Service", podIdentityService) &&
		statement.onlyActions("sts:AssumeRole", "sts:TagSession") && statement.Action.has("sts:AssumeRole") &&
		statement.requires("StringEquals", namespaceSessionTag, kube.AgentNamespace) &&
		statement.requires("StringEquals", serviceAccountSessionTag, kube.AgentServiceAccount)
}

func decodedDocument(document json.RawMessage) []byte {
	var encoded string
	if json.Unmarshal(document, &encoded) != nil {
		return document
	}
	if decoded, err := url.QueryUnescape(encoded); err == nil {
		return []byte(decoded)
	}
	return []byte(encoded)
}

func sameDocument(document json.RawMessage, want string) bool {
	var got, expected any
	if json.Unmarshal(decodedDocument(document), &got) != nil || json.Unmarshal([]byte(want), &expected) != nil {
		return false
	}
	return reflect.DeepEqual(got, expected)
}
