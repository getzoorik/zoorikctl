package cloud

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

const auditWorkspace = "/subscriptions/" + containmentSubscription + "/resourceGroups/logs/providers/" +
	"Microsoft.OperationalInsights/workspaces/team-logs"

func auditEKSInput(t *testing.T, logging string) Input {
	t.Helper()
	input := containmentEKSInput(t, `"iam get-role-policy"*) exit 1 ;;`)
	if logging == "" {
		return input
	}
	role := "arn:aws:iam::111122223333:role/zoorik-agent-shop"
	fakeCLI(t, awsCLI, `case "$*" in
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"`+testEKS.ARN()+`","endpoint":"https://shop.example",
"status":"ACTIVE","identity":{"oidc":{"issuer":"https://oidc.eks.eu-west-1.amazonaws.com/id/ABC"}},
"logging":`+logging+`}}' ;;
"eks list-pod-identity-associations"*) echo '{"associations":[{"associationId":"a-1"}]}' ;;
"eks describe-pod-identity-association"*) echo '{"association":{"associationId":"a-1","roleArn":"`+role+`"}}' ;;
"eks describe-addon"*) echo '{}' ;;
"iam get-role "*) echo '{"Role":{"Arn":"`+role+`","AssumeRolePolicyDocument":`+agentPodIdentityTrust(testEKS)+`,
"Tags":[{"Key":"zoorik-cluster","Value":"`+testEKS.ARN()+`"},{"Key":"zoorik-created-by","Value":"zoorikctl"}]}}' ;;
*) exit 1 ;;
esac`)
	return input
}

func TestPlanAuditEKSLetsTheRoleOnlyFilterTheClustersAuditLogGroup(t *testing.T) {
	input := auditEKSInput(t, `{"clusterLogging":[{"types":["api"],"enabled":false},`+
		`{"types":["audit","authenticator"],"enabled":true}]}`)
	grant := PlanAuditEKS(context.Background(), &Runner{}, input)
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if grant.Line != "cloudwatch:/aws/eks/shop/cluster" || grant.Shown != "/aws/eks/shop/cluster" {
		t.Fatalf("line = %q, shown %q", grant.Line, grant.Shown)
	}
	titles := strings.Join(titlesOf(grant.Steps), "|")
	if !strings.Contains(titles, "Allow zoorik-agent-shop to read the audit logs in /aws/eks/shop/cluster") {
		t.Fatalf("steps = %s", titles)
	}
	want := `{"Statement":[{"Action":"logs:FilterLogEvents","Effect":"Allow",` +
		`"Resource":"arn:aws:logs:eu-west-1:111122223333:log-group:/aws/eks/shop/cluster:*","Sid":"ReadAuditLogs"}],` +
		`"Version":"2012-10-17"}`
	if got := auditPolicy(testEKS); got != want {
		t.Fatalf("policy\n%s\nwant\n%s", got, want)
	}
	if got := auditPolicyOf(testEKS); got != "zoorik-guard-audit-shop" {
		t.Fatalf("policy name = %s", got)
	}
}

func TestPlanAuditEKSReadsOffWhereTheClusterLogsNoAudit(t *testing.T) {
	for _, logging := range []string{`{"clusterLogging":[{"types":["audit"],"enabled":false}]}`, ""} {
		grant := PlanAuditEKS(context.Background(), &Runner{}, auditEKSInput(t, logging))
		if len(grant.Blockers) > 0 || grant.Line != "off" || len(grant.Steps) != 0 {
			t.Fatalf("logging %s: line = %q, steps %v, blockers %+v", logging, grant.Line, titlesOf(grant.Steps),
				grant.Blockers)
		}
	}
}

func auditAKSInput(t *testing.T, settings string) Input {
	t.Helper()
	return containmentAKSInput(t, `"monitor diagnostic-settings list"*) echo '`+settings+`' ;;
"monitor log-analytics workspace show"*) echo '{"name":"team-logs","customerId":"11111111-2222-3333-4444-555555555555"}' ;;`)
}

func TestPlanAuditAKSAssignsTheLogReaderOnTheWorkspaceTheClusterSendsAuditTo(t *testing.T) {
	input := auditAKSInput(t, `[{"workspaceId":"`+auditWorkspace+`","logAnalyticsDestinationType":"Dedicated",
"logs":[{"category":"kube-apiserver","enabled":true},{"category":"kube-audit","enabled":true}]}]`)
	grant := PlanAuditAKS(context.Background(), &Runner{}, input, "")
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	if grant.Line != "loganalytics:11111111-2222-3333-4444-555555555555:AKSAudit:all" || grant.Shown != "team-logs" {
		t.Fatalf("line = %q, shown %q", grant.Line, grant.Shown)
	}
	last := grant.Steps[len(grant.Steps)-1]
	if last.Title != `Assign "Log Analytics Data Reader" to zoorik-agent-shop on the workspace team-logs` {
		t.Fatalf("steps = %v", titlesOf(grant.Steps))
	}
	for _, part := range []string{"--scope " + auditWorkspace, "--role 3b03c2da-16b3-4a49-8834-0f8130efdd3b",
		"--description 'Zoorik Guard for " + containmentAKS.ID() + "'"} {
		if !strings.Contains(last.Commands[0], part) {
			t.Fatalf("%q is not in %s", part, last.Commands[0])
		}
	}
}

func TestADiagnosticSettingNamesTheTableAndWhatTheLogsKeep(t *testing.T) {
	setting := func(destination string, logs ...string) diagnosticSetting {
		var s diagnosticSetting
		s.DestinationType = destination
		for _, category := range logs {
			s.Logs = append(s.Logs, struct {
				Category      string `json:"category"`
				CategoryGroup string `json:"categoryGroup"`
				Enabled       bool   `json:"enabled"`
			}{Category: category, Enabled: true})
		}
		return s
	}
	for want, s := range map[string]diagnosticSetting{
		"loganalytics:g:AzureDiagnostics:changes": setting("", "kube-audit-admin"),
		"loganalytics:g:AzureDiagnostics:all":     setting("AzureDiagnostics", "kube-audit-admin", "kube-audit"),
		"loganalytics:g:AKSAuditAdmin:changes":    setting("Dedicated", "kube-audit-admin"),
		"loganalytics:g:AKSAudit:all":             setting("Dedicated", "kube-audit"),
	} {
		if got := s.line("g"); got != want {
			t.Fatalf("line = %s, want %s", got, want)
		}
	}
	if setting("Dedicated", "kube-apiserver").kept() != "" {
		t.Fatal("a setting without kube-audit keeps audit logs")
	}
}

func TestPlanAuditAKSNeedsTheWorkspaceNamedWhenTheLogsGoToSeveral(t *testing.T) {
	other := strings.Replace(auditWorkspace, "team-logs", "other-logs", 1)
	settings := `[{"workspaceId":"` + auditWorkspace + `","logs":[{"category":"kube-audit","enabled":true}]},
{"workspaceId":"` + other + `","logs":[{"category":"kube-audit-admin","enabled":true}]}]`
	grant := PlanAuditAKS(context.Background(), &Runner{}, auditAKSInput(t, settings), "")
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "2 Log Analytics workspaces") ||
		grant.Line != "" {
		t.Fatalf("blockers = %+v, line %q", grant.Blockers, grant.Line)
	}
	named := PlanAuditAKS(context.Background(), &Runner{}, auditAKSInput(t, settings), strings.ToUpper(auditWorkspace))
	if len(named.Blockers) > 0 || named.Line != "loganalytics:11111111-2222-3333-4444-555555555555:"+
		"AzureDiagnostics:all" {
		t.Fatalf("blockers = %+v, line %q", named.Blockers, named.Line)
	}
	missing := PlanAuditAKS(context.Background(), &Runner{}, auditAKSInput(t, settings),
		strings.Replace(auditWorkspace, "team-logs", "nowhere", 1))
	if len(missing.Blockers) != 1 || !strings.Contains(missing.Blockers[0].What, "nowhere") {
		t.Fatalf("blockers = %+v", missing.Blockers)
	}
}

func TestPlanAuditAKSReadsOffWithoutASettingThatSendsAuditLogs(t *testing.T) {
	grant := PlanAuditAKS(context.Background(), &Runner{}, auditAKSInput(t, `[{"workspaceId":"`+auditWorkspace+
		`","logs":[{"category":"kube-audit","enabled":false}]}]`), "")
	if len(grant.Blockers) > 0 || grant.Line != "off" || len(grant.Steps) != 0 {
		t.Fatalf("line = %q, steps %v, blockers %+v", grant.Line, titlesOf(grant.Steps), grant.Blockers)
	}
}

func TestPlanAuditOffEKSRemovesTheAuditPolicyOnly(t *testing.T) {
	input := containmentEKSInput(t, `"iam get-role-policy"*"zoorik-guard-audit-shop"*) echo '{}' ;;`)
	plan := PlanAuditOffEKS(context.Background(), &Runner{}, input)
	if len(plan.Blockers) > 0 {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	if titles := titlesOf(plan.Steps); !reflect.DeepEqual(titles,
		[]string{"Remove the inline policy zoorik-guard-audit-shop from zoorik-agent-shop"}) {
		t.Fatalf("steps = %v", titles)
	}
}

func TestPlanAuditOffAKSRemovesTheLogReaderAssignmentOnly(t *testing.T) {
	input := containmentAKSInput(t, `*"role assignment list"*"--role 3b03c2da-16b3-4a49-8834-0f8130efdd3b"*) echo '[{"id":"as-logs",
"description":"Zoorik Guard for `+containmentAKS.ID()+`"},{"id":"as-other","description":"theirs"}]' ;;`)
	plan := PlanAuditOffAKS(context.Background(), &Runner{}, input)
	if len(plan.Blockers) > 0 {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	if len(plan.Steps) != 1 || !strings.Contains(plan.Steps[0].Commands[0], "as-logs") ||
		strings.Contains(plan.Steps[0].Commands[0], "as-other") {
		t.Fatalf("steps = %v", titlesOf(plan.Steps))
	}
}

func TestDisconnectRemovesGuardsLogReaderAssignment(t *testing.T) {
	fakeCLI(t, azureCLI, `case "$*" in
*"role assignment list"*"--role 3b03c2da-16b3-4a49-8834-0f8130efdd3b"*) echo '[{"id":"as-logs","description":"Zoorik Guard for `+
		testAKS.ID()+`"}]' ;;
*) echo '[]' ;;
esac`)
	ids, err := guardAssignmentsIn(context.Background(), &Runner{}, testAKS, testAKS.Subscription)
	if err != nil || !reflect.DeepEqual(ids, []string{"as-logs"}) {
		t.Fatalf("ids = %v, %v", ids, err)
	}
}

func TestDisconnectRemovesGuardsAuditPolicy(t *testing.T) {
	role := "arn:aws:iam::111122223333:role/zoorik-agent-shop"
	fakeCLI(t, awsCLI, `case "$*" in
"iam get-role --role-name zoorik-agent-shop"*) echo '{"Role":{"Arn":"`+role+`","Tags":[{"Key":"zoorik-cluster",
"Value":"`+testEKS.ARN()+`"}]}}' ;;
"iam get-role-policy"*"zoorik-guard-audit-shop"*) echo '{}' ;;
"iam get-role"*|"iam get-role-policy"*) echo 'An error occurred (NoSuchEntity)' >&2; exit 254 ;;
"eks list-pod-identity-associations"*) echo '{"associations":[]}' ;;
*) echo '{}' ;;
esac`)
	var plan Plan
	planCleanupEKS(context.Background(), &Runner{}, &plan, testEKS, "")
	if len(plan.Blockers) > 0 {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	if titles := strings.Join(titlesOf(plan.Steps), "|"); !strings.Contains(titles,
		"Remove the inline policy zoorik-guard-audit-shop from zoorik-agent-shop") ||
		strings.Contains(titles, "zoorik-guard-snapshots-shop") {
		t.Fatalf("steps = %s", titles)
	}
}

func TestPlanAuditAKSRemovesTheReadOnAWorkspaceTheClusterNoLongerSendsTo(t *testing.T) {
	other := strings.Replace(auditWorkspace, "team-logs", "old-logs", 1)
	guard := "Zoorik Guard for " + containmentAKS.ID()
	input := containmentAKSInput(t, `"monitor diagnostic-settings list"*) echo '[{"workspaceId":"`+auditWorkspace+`",
"logs":[{"category":"kube-audit","enabled":true}]}]' ;;
"monitor log-analytics workspace show"*) echo '{"name":"team-logs","customerId":"11111111-2222-3333-4444-555555555555"}' ;;
*"role assignment list"*"--role 3b03c2da-16b3-4a49-8834-0f8130efdd3b --all"*) echo '[{"id":"as-team","scope":"`+
		strings.ToLower(auditWorkspace)+`","description":"`+guard+`"},{"id":"as-old","scope":"`+other+
		`","description":"`+guard+`"},{"id":"as-theirs","scope":"`+other+`","description":"theirs"}]' ;;`)
	grant := PlanAuditAKS(context.Background(), &Runner{}, input, "")
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	last := grant.Steps[len(grant.Steps)-1]
	if last.Title != "Remove Guard's read of the audit logs on another workspace in subscription "+
		containmentSubscription || !strings.Contains(last.Commands[0], "--ids as-old -o none") {
		t.Fatalf("steps = %v, last command %v", titlesOf(grant.Steps), last.Commands)
	}
	assign := grant.Steps[len(grant.Steps)-2]
	if assign.Title != `Assign "Log Analytics Data Reader" to zoorik-agent-shop on the workspace team-logs` {
		t.Fatalf("steps = %v", titlesOf(grant.Steps))
	}
}
