package cloud

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

const (
	auditTitle = "Guard's read of the audit logs"

	logAnalyticsReaderRole = "Log Analytics Data Reader"

	auditPolicyPrefix = "zoorik-guard-audit-"

	eksAuditLogType = "audit"

	kubeAudit = "kube-audit"

	kubeAuditAdmin = "kube-audit-admin"

	auditCategoryGroup = "audit"

	allLogsCategoryGroup = "allLogs"

	dedicatedTables = "Dedicated"

	auditTable = "AKSAudit"

	auditAdminTable = "AKSAuditAdmin"

	diagnosticsTable = "AzureDiagnostics"

	auditAll = "all"

	auditChanges = "changes"

	auditPolicyRemoved = "It let the role read the cluster's audit logs. The logs stay where they are."
)

var (
	aksAudit = purpose{aim: "Guard cannot read the audit logs", allowed: "read the cluster's diagnostic settings " +
		"and assign roles on its Log Analytics workspace (Owner, or Contributor with User Access Administrator)",
		gives: "Guard's read of the audit logs"}

	eksAudit = purpose{aim: "Guard cannot read the audit logs", allowed: "read the cluster and add inline policies " +
		"to IAM roles in the cluster's account", gives: "Guard's read of the audit logs"}

	aksAuditOff = purpose{aim: "Guard's read of the audit logs cannot be removed", allowed: "read the cluster and " +
		"delete role assignments in its Azure tenant"}

	eksAuditOff = purpose{aim: "Guard's read of the audit logs cannot be removed", allowed: "read the agent's IAM " +
		"role and delete its inline policies in the cluster's account"}
)

type Audit struct {
	NodeDeletion
	Line  string
	Shown string
}

type diagnosticSetting struct {
	WorkspaceID     string `json:"workspaceId"`
	DestinationType string `json:"logAnalyticsDestinationType"`
	Logs            []struct {
		Category      string `json:"category"`
		CategoryGroup string `json:"categoryGroup"`
		Enabled       bool   `json:"enabled"`
	} `json:"logs"`
}

func (s diagnosticSetting) kept() string {
	kept := ""
	for _, log := range s.Logs {
		switch {
		case !log.Enabled:
		case log.Category == kubeAudit || log.CategoryGroup == auditCategoryGroup ||
			log.CategoryGroup == allLogsCategoryGroup:
			return auditAll
		case log.Category == kubeAuditAdmin:
			kept = auditChanges
		}
	}
	return kept
}

func (s diagnosticSetting) line(workspace string) string {
	kept := s.kept()
	table := diagnosticsTable
	if strings.EqualFold(s.DestinationType, dedicatedTables) {
		table = auditAdminTable
		if kept == auditAll {
			table = auditTable
		}
	}
	return "loganalytics:" + workspace + ":" + table + ":" + kept
}

func auditPolicyOf(cluster EKSCluster) string {
	return boundedName(auditPolicyPrefix, cluster.Name, inlinePolicyNameLimit)
}

func auditLogGroup(cluster EKSCluster) string {
	return "/aws/eks/" + cluster.Name + "/cluster"
}

func auditPolicy(cluster EKSCluster) string {
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{
		map[string]any{"Sid": "ReadAuditLogs", "Effect": "Allow", "Action": "logs:FilterLogEvents",
			"Resource": "arn:" + cluster.Partition + ":logs:" + cluster.Region + ":" + cluster.Account +
				":log-group:" + auditLogGroup(cluster) + ":*"}}})
}

func PlanAuditEKS(ctx context.Context, runner *Runner, input Input) Audit {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: auditTitle, Credential: "your AWS CLI credentials (aws)"}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksAudit)
	if !ok {
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	if !agent.auditLogged {
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}, Line: kube.AuditLogsOff}
	}
	if agent.module {
		plan.block("The agent's role "+agent.name+" was made by the Terraform module, which does not grant the "+
			"audit log read.", "Connect with a role zoorikctl makes. Nothing has been changed for the audit logs.")
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	cluster := agent.cluster
	group := auditLogGroup(cluster)
	policyName := auditPolicyOf(cluster)
	plan.Found = append(plan.Found, "The cluster sends its audit logs to "+group)
	plan.Steps = agent.steps(runner, inlinePolicyStep(runner, cluster, agent.name, policyName, auditPolicy(cluster),
		"Allow "+agent.name+" to read the audit logs in "+group,
		"The inline policy "+policyName+" lets it filter the events of "+group+" and nothing else. The policy is "+
			"named for this cluster, so it never replaces another cluster's."))
	return Audit{NodeDeletion: NodeDeletion{Plan: plan, Bind: agent.bind(runner)}, Line: "cloudwatch:" + group,
		Shown: group}
}

func PlanAuditAKS(ctx context.Context, runner *Runner, input Input, workspace string) Audit {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: auditTitle, Credential: "your Azure CLI sign-in (az)"}
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksAudit)
	if !ok {
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	cluster := agent.cluster
	var settings []diagnosticSetting
	if err := runner.JSON(ctx, Cmd(azureCLI, "monitor", "diagnostic-settings", "list", "--resource", cluster.ID(),
		"-o", "json"), &settings); err != nil {
		plan.block("Azure would not list the diagnostic settings of "+cluster.Name+": "+err.Error(),
			"Check that your sign-in may read them, and run this again. Nothing has been changed for the audit logs.")
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	sending := map[string]diagnosticSetting{}
	for _, setting := range settings {
		if setting.kept() != "" && setting.WorkspaceID != "" {
			id := strings.ToLower(setting.WorkspaceID)
			if prior, found := sending[id]; !found || prior.kept() != auditAll {
				sending[id] = setting
			}
		}
	}
	if workspace != "" {
		named, found := sending[strings.ToLower(workspace)]
		if !found {
			plan.block("No diagnostic setting of "+cluster.Name+" sends its audit logs to "+workspace+".",
				"Pass --audit-workspace with a workspace the cluster sends kube-audit or kube-audit-admin to, and "+
					"run this again. Nothing has been changed for the audit logs.")
			return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
		}
		sending = map[string]diagnosticSetting{strings.ToLower(workspace): named}
	}
	switch len(sending) {
	case 0:
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}, Line: kube.AuditLogsOff}
	case 1:
	default:
		plan.block(fmt.Sprintf("%s sends its audit logs to %d Log Analytics workspaces.", cluster.Name,
			len(sending)), "Pass --audit-workspace with the resource id of the one Guard reads, and run this again. "+
			"Nothing has been changed for the audit logs.")
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	var setting diagnosticSetting
	for _, only := range sending {
		setting = only
	}
	var shown struct {
		Name       string `json:"name"`
		CustomerID string `json:"customerId"`
	}
	err := runner.JSON(ctx, Cmd(azureCLI, "monitor", "log-analytics", "workspace", "show", "--ids",
		setting.WorkspaceID, "-o", "json"), &shown)
	if err == nil && shown.CustomerID == "" {
		err = errors.New("it names no workspace id")
	}
	if err != nil {
		plan.block("Azure would not show the Log Analytics workspace "+setting.WorkspaceID+": "+err.Error(),
			"Check that your sign-in may read it, and run this again. Nothing has been changed for the audit logs.")
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	if agent.module {
		plan.block("The agent's identity "+agent.chosen.Name+" was made by the Terraform module, which does not "+
			"grant the audit log read.", "Connect with an identity zoorikctl makes. Nothing has been changed for "+
			"the audit logs.")
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	plan.Found = append(plan.Found, "The cluster sends its audit logs to the Log Analytics workspace "+shown.Name)
	plan.Steps = append(append(plan.Steps, agent.steps...), guardAssignmentStep(runner, cluster, agent,
		logAnalyticsReaderRole, func(context.Context) (string, error) { return logAnalyticsReaderRole, nil },
		setting.WorkspaceID, "the workspace "+shown.Name, "It lets the identity read the logs in "+shown.Name+
			", so Guard sees who changed the cluster; it changes nothing there."))
	if !planAuditRemovalAKS(ctx, runner, &plan, cluster, setting.WorkspaceID) {
		return Audit{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	return Audit{NodeDeletion: NodeDeletion{Plan: plan, Bind: agent.bind(runner)},
		Line: setting.line(shown.CustomerID), Shown: shown.Name}
}

func auditAssignmentsIn(ctx context.Context, runner *Runner, cluster AzureCluster, subscription, kept string) (
	[]string, error) {
	return describedAssignments(ctx, runner, cluster, subscription, kept, nil, logAnalyticsReaderRole)
}

func PlanAuditOffAKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: auditTitle, Credential: "your Azure CLI sign-in (az)"}
	cluster, _, _, ok := signInAKS(ctx, runner, &plan, input, aksAuditOff)
	if ok {
		planAuditRemovalAKS(ctx, runner, &plan, cluster, "")
	}
	return plan
}

func planAuditRemovalAKS(ctx context.Context, runner *Runner, plan *Plan, cluster AzureCluster, kept string) bool {
	where, why := "", "It let the agent's identity read the cluster's audit logs. The logs stay where they are."
	if kept != "" {
		where, why = " on another workspace", "The cluster no longer sends its audit logs there, so Guard reads "+
			"only the workspace it does. The logs stay where they are."
	}
	for index, subscription := range tenantSubscriptions(ctx, runner, cluster.Subscription) {
		ids, err := auditAssignmentsIn(ctx, runner, cluster, subscription, kept)
		switch {
		case err != nil && index == 0:
			plan.block("Azure would not list the role assignments of subscription "+subscription+": "+err.Error(),
				"Check that your sign-in may read them, and run this again. Nothing has been changed.")
			return false
		case err != nil || len(ids) == 0:
			continue
		}
		plan.Found = append(plan.Found, fmt.Sprintf("%d \"%s\" assignment(s) for this cluster%s in subscription %s",
			len(ids), logAnalyticsReaderRole, where, subscription))
		plan.Steps = append(plan.Steps, describedAssignmentRemovalStep(runner, subscription,
			"Guard's read of the audit logs"+where+" in subscription "+subscription, why, ids,
			func(ctx context.Context) ([]string, error) {
				return auditAssignmentsIn(ctx, runner, cluster, subscription, kept)
			}))
	}
	return true
}

func PlanAuditOffEKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: auditTitle, Credential: "your AWS CLI credentials (aws)"}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksAuditOff)
	if !ok {
		return plan
	}
	policy := auditPolicyOf(agent.cluster)
	present, err := hasInlinePolicy(ctx, runner, agent.cluster, agent.name, policy)
	if err != nil {
		plan.block("AWS would not read the inline policies of "+agent.name+": "+err.Error(),
			"Check that your credentials may read IAM roles in account "+agent.cluster.Account+", and run this "+
				"again. Nothing has been changed.")
		return plan
	}
	if present {
		plan.Found = append(plan.Found, "Role "+agent.name+" holds the inline policy "+policy)
		plan.Steps = append(plan.Steps, policyRemovalStep(runner, agent.cluster, agent.name, policy,
			auditPolicyRemoved))
	}
	return plan
}
