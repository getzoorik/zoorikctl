package cloud

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

const containmentSubscription = "00000000-0000-0000-0000-000000000000"

var containmentAKS = AzureCluster{Subscription: containmentSubscription, ResourceGroup: "rg", Name: "shop"}

func TestSnapshotStorageIsNamedFromTheCluster(t *testing.T) {
	if got := snapshotAccountOf(containmentAKS); got != "zoorikguard8af3caf00feed" {
		t.Fatalf("account = %s", got)
	}
	if got := snapshotBucketOf(testEKS); got != "zoorik-guard-snapshots-1cd0608c4714" {
		t.Fatalf("bucket = %s", got)
	}
	if got := snapshotPolicyOf(testEKS); got != "zoorik-guard-snapshots-shop" {
		t.Fatalf("policy = %s", got)
	}
}

func TestSnapshotWriterRoleMayOnlyAddABlob(t *testing.T) {
	var role struct {
		Name             string
		Actions          []string
		NotActions       []string
		DataActions      []string
		NotDataActions   []string
		AssignableScopes []string
	}
	document := snapshotWriter.definition("sub")
	if err := json.Unmarshal([]byte(document), &role); err != nil {
		t.Fatal(err)
	}
	if role.Name != "Zoorik Guard snapshot writer" || role.Actions == nil || len(role.Actions) != 0 ||
		!reflect.DeepEqual(role.DataActions,
			[]string{"Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action"}) ||
		len(role.NotActions)+len(role.NotDataActions) != 0 ||
		!reflect.DeepEqual(role.AssignableScopes, []string{"/subscriptions/sub"}) {
		t.Fatalf("role = %s", document)
	}
}

func TestACustomRoleMatchesOnlyWithExactlyItsDataActions(t *testing.T) {
	add := rolePermission{DataActions: []string{snapshotAddAction}}
	write := rolePermission{DataActions: []string{snapshotAddAction,
		"Microsoft.Storage/storageAccounts/blobServices/containers/blobs/write"}}
	if !(roleDefinition{Permissions: []rolePermission{add}}).only(nil, snapshotWriter.dataActions...) {
		t.Fatal("the writer role does not match its own data action")
	}
	if (roleDefinition{Permissions: []rolePermission{write}}).only(nil, snapshotWriter.dataActions...) {
		t.Fatal("a role that may also overwrite a blob matched the writer role")
	}
	if (roleDefinition{Permissions: []rolePermission{add}}).only(nil) {
		t.Fatal("a role with a data action matched a role without one")
	}
}

func TestSnapshotPolicyAddsUnderSnapshotsOnlyWhenNoneIsThere(t *testing.T) {
	want := `{"Statement":[{"Action":"s3:PutObject","Condition":{"Null":{"s3:if-none-match":"false"},` +
		`"StringEquals":{"s3:ResourceAccount":"111122223333"}},` +
		`"Effect":"Allow","Resource":"arn:aws:s3:::b/snapshots/*","Sid":"AddSnapshotsOnly"},` +
		`{"Action":"s3:PutObject","Condition":{"Bool":{"s3:ObjectCreationOperation":"false"},` +
		`"StringEquals":{"s3:ResourceAccount":"111122223333"}},"Effect":"Allow",` +
		`"Resource":"arn:aws:s3:::b/snapshots/*","Sid":"AddSnapshotsInParts"}],"Version":"2012-10-17"}`
	if got := snapshotPolicy(testEKS, "b"); got != want {
		t.Fatalf("policy\n%s\nwant\n%s", got, want)
	}
}

func TestTheBucketRefusesAnyoneAWriteUnderSnapshotsWithoutIfNoneMatch(t *testing.T) {
	want := `{"Action":"s3:PutObject","Condition":{"Bool":{"s3:ObjectCreationOperation":"true"},` +
		`"Null":{"s3:if-none-match":"true"}},"Effect":"Deny","Principal":"*",` +
		`"Resource":"arn:aws:s3:::b/snapshots/*","Sid":"ZoorikSnapshotsCreateOnly"}`
	if got := compactJSON(snapshotCreateOnlyStatement(testEKS, "b")); got != want {
		t.Fatalf("statement\n%s\nwant\n%s", got, want)
	}
}

func TestCreateOnlyStepAddsItsStatementBesideTheBucketsOwn(t *testing.T) {
	path, captured := capturedArgs(t)
	fakeCLI(t, awsCLI, `case "$*" in
"s3api get-bucket-policy"*) echo '{"Policy":"{\"Version\":\"2012-10-17\",\"Id\":\"team\",\"Statement\":{\"Sid\":\"Logs\",\"Effect\":\"Allow\"}}"}' ;;
"s3api put-bucket-policy"*) echo "$*" > `+path+` ;;
*) exit 1 ;;
esac`)
	step := createOnlyStep(&Runner{}, testEKS, "b")
	if done, err := step.Check(context.Background()); err != nil || done {
		t.Fatalf("check = %v, %v", done, err)
	}
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	want := `--policy {"Id":"team","Statement":[{"Sid":"Logs","Effect":"Allow"},{"Action":"s3:PutObject",`
	if got := captured(); !strings.Contains(got, want) || !strings.Contains(got, `"Sid":"ZoorikSnapshotsCreateOnly"}],`+
		`"Version":"2012-10-17"}`) {
		t.Fatalf("put = %s, want %s", got, want)
	}
}

func TestCreateOnlyStepIsDoneOnceTheBucketHoldsItsStatementAndPutsItAloneOnABucketWithNoPolicy(t *testing.T) {
	fakeCLI(t, awsCLI, `case "$*" in
"s3api get-bucket-policy"*) echo '{"Policy":"{\"Statement\":[{\"Sid\":\"ZoorikSnapshotsCreateOnly\",\"Effect\":\"Deny\"}]}"}' ;;
*) exit 1 ;;
esac`)
	if done, err := createOnlyStep(&Runner{}, testEKS, "b").Check(context.Background()); err != nil || !done {
		t.Fatalf("check = %v, %v", done, err)
	}
	path, captured := capturedArgs(t)
	fakeCLI(t, awsCLI, `case "$*" in
"s3api get-bucket-policy"*) echo 'An error occurred (NoSuchBucketPolicy) when calling the GetBucketPolicy operation' >&2; exit 254 ;;
"s3api put-bucket-policy"*) echo "$*" > `+path+` ;;
*) exit 1 ;;
esac`)
	if err := createOnlyStep(&Runner{}, testEKS, "b").Apply(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := captured(); !strings.Contains(got, `--policy {"Statement":[{"Action":"s3:PutObject",`) ||
		strings.Count(got, `"Sid"`) != 1 {
		t.Fatalf("put = %s", got)
	}
}

func TestRetentionStepRefusesAnOverwriteFor30DaysAndLetsAppendBlobsGrowKeepingThePeriodOfAPolicyThere(t *testing.T) {
	for shown, period := range map[string]string{`echo '{"immutabilityPeriodSinceCreationInDays":0}'`: "30",
		`echo '{"immutabilityPeriodSinceCreationInDays":365,"state":"Unlocked","allowProtectedAppendWrites":false}'`: "365",
		`echo 'ERROR: (ContainerNotFound) The specified container does not exist.' >&2; exit 1`:                      "30"} {
		path, captured := capturedArgs(t)
		fakeCLI(t, azureCLI, `case "$*" in
"storage container immutability-policy show"*) `+shown+` ;;
"storage container immutability-policy create"*) echo "$*" > `+path+` ;;
*) exit 1 ;;
esac`)
		step := retentionStep(&Runner{}, "sub", "rg", "acct", retentionPolicy{},
			func(context.Context) (bool, error) { return true, nil })
		if done, err := step.Check(context.Background()); err != nil || done {
			t.Fatalf("%s: check = %v, %v", shown, done, err)
		}
		if err := step.Apply(context.Background(), func(string) {}); err != nil {
			t.Fatal(err)
		}
		want := "--subscription sub --resource-group rg --account-name acct --container-name snapshots --period " +
			period + " --allow-protected-append-writes true"
		if got := captured(); !strings.Contains(got, want) {
			t.Fatalf("create = %s, want %s", got, want)
		}
	}
	for _, shown := range []string{`{"immutabilityPeriodSinceCreationInDays":30,"allowProtectedAppendWrites":true}`,
		`{"immutabilityPeriodSinceCreationInDays":90,"state":"Locked","allowProtectedAppendWritesAll":true}`} {
		fakeCLI(t, azureCLI, `case "$*" in
"storage container immutability-policy show"*) echo '`+shown+`' ;;
*) exit 1 ;;
esac`)
		step := retentionStep(&Runner{}, "sub", "rg", "acct", retentionPolicy{},
			func(context.Context) (bool, error) { return true, nil })
		if done, err := step.Check(context.Background()); err != nil || !done {
			t.Fatalf("%s: check = %v, %v", shown, done, err)
		}
	}
	step := retentionStep(&Runner{}, "sub", "rg", "acct", retentionPolicy{Days: 365},
		func(context.Context) (bool, error) { return true, nil })
	if !strings.HasSuffix(step.Title, "for 365 days") || !strings.Contains(step.Commands[0], "--period 365") {
		t.Fatalf("step = %s, %v", step.Title, step.Commands)
	}
}

func containmentAKSInput(t *testing.T, script string) Input {
	t.Helper()
	clusterResource, parsed := kube.ParseClusterResource(containmentAKS.ID())
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	fakeCLI(t, azureCLI, `case "$*" in
"account show"*) echo '{}' ;;
"aks show"*) echo '{"location":"westeurope","fqdn":"shop.example","oidcIssuerProfile":{"enabled":true,
"issuerUrl":"https://issuer/"},"securityProfile":{"workloadIdentity":{"enabled":true}}}' ;;
"identity show"*) echo '{"principalId":"agent"}' ;;
`+script+`
*) echo '[]' ;;
esac`)
	return Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
}

func TestPlanContainmentAKSMakesTheStorageAndLetsTheAgentOnlyAddToItsContainer(t *testing.T) {
	input := containmentAKSInput(t, `"storage account check-name"*) echo '{"nameAvailable":true}' ;;`)
	grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "")
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	const account = "zoorikguard8af3caf00feed"
	want := []string{"Create the storage account " + account + " in rg",
		"Create the container snapshots in " + account,
		"Refuse to replace or delete a snapshot in " + account + "/snapshots for 30 days",
		"Delete each snapshot in " + account + " 30 days after it was taken",
		`Define the role "Zoorik Guard snapshot writer" in subscription ` + containmentSubscription,
		`Assign "Zoorik Guard snapshot writer" to zoorik-agent-shop on the container ` + account + "/snapshots"}
	titles := titlesOf(grant.Steps)
	if len(titles) < len(want) || !reflect.DeepEqual(titles[len(titles)-len(want):], want) {
		t.Fatalf("steps = %v, want them to end with %v", titles, want)
	}
	create := grant.Steps[len(grant.Steps)-6].Commands[0]
	for _, part := range []string{"--resource-group rg", "--location westeurope", "--kind StorageV2",
		"--sku Standard_LRS", "--https-only true", "--min-tls-version TLS1_2", "--allow-blob-public-access false",
		"--allow-shared-key-access false"} {
		if !strings.Contains(create, part) {
			t.Fatalf("%q is not in %s", part, create)
		}
	}
	assign := grant.Steps[len(grant.Steps)-1].Commands[0]
	scope := "/subscriptions/" + containmentSubscription + "/resourceGroups/rg/providers/Microsoft.Storage/" +
		"storageAccounts/" + account + "/blobServices/default/containers/snapshots"
	for _, part := range []string{"--scope " + scope, "--role '<id of Zoorik Guard snapshot writer>'",
		"--description 'Zoorik Guard for " + containmentAKS.ID() + "'"} {
		if !strings.Contains(assign, part) {
			t.Fatalf("%q is not in %s", part, assign)
		}
	}
	if grant.Storage != "https://"+account+".blob.core.windows.net/snapshots" || grant.Shown != account+"/snapshots" {
		t.Fatalf("storage = %s, shown %s", grant.Storage, grant.Shown)
	}
	if !strings.Contains(strings.Join(grant.Notes, " "), "Containment is on, so Guard can cut a pod off, stop it, "+
		"and add snapshots to "+account+"/snapshots, kept 30 days. Guard can't read, replace or delete a snapshot.") {
		t.Fatalf("notes = %v", grant.Notes)
	}
	if grant.Bind == nil {
		t.Fatal("no binding")
	}
}

func TestPlanContainmentAKSUsesTheNamedAccountWhereItIsAndSaysThePeriodItsRetentionKeeps(t *testing.T) {
	for shown, kept := range map[string]string{`{"immutabilityPeriodSinceCreationInDays":0}`: "30",
		`{"immutabilityPeriodSinceCreationInDays":7,"state":"Unlocked","allowProtectedAppendWrites":true}`:    "30",
		`{"immutabilityPeriodSinceCreationInDays":365,"state":"Unlocked","allowProtectedAppendWrites":false}`: "365"} {
		input := containmentAKSInput(t, `"storage account list"*) echo '[{"name":"acmeguard","resourceGroup":"data",
"allowBlobPublicAccess":false}]' ;;
"storage container immutability-policy show"*) echo '`+shown+`' ;;`)
		grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "acmeguard")
		if len(grant.Blockers) > 0 {
			t.Fatalf("%s: blocked: %+v", shown, grant.Blockers)
		}
		titles := strings.Join(titlesOf(grant.Steps), "|")
		if !strings.Contains(titles, "Create the storage account acmeguard in data") ||
			!strings.Contains(titles, "Delete each snapshot in acmeguard "+kept+" days after it was taken") {
			t.Fatalf("%s: steps = %v", shown, titles)
		}
		if !strings.Contains(strings.Join(grant.Notes, " "), "add snapshots to acmeguard/snapshots, kept "+kept+
			" days.") {
			t.Fatalf("%s: notes = %v", shown, grant.Notes)
		}
	}
}

func TestPlanContainmentAKSRefusesANamedAccountWhoseRetentionRefusesAppendsOrCannotBeRead(t *testing.T) {
	locked := `echo '{"immutabilityPeriodSinceCreationInDays":365,"state":"Locked","allowProtectedAppendWrites":false}'`
	refused := `echo 'ERROR: (AuthorizationFailed) The client does not have authorization.' >&2; exit 1`
	for shown, what := range map[string]string{
		locked:  "acmeguard/snapshots keeps a locked retention policy that refuses appends",
		refused: "Azure would not show the retention policy of acmeguard/snapshots"} {
		input := containmentAKSInput(t, `"storage account list"*) echo '[{"name":"acmeguard","resourceGroup":"data",
"allowBlobPublicAccess":false}]' ;;
"storage container immutability-policy show"*) `+shown+` ;;`)
		grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "acmeguard")
		if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, what) || grant.Storage != "" {
			t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
		}
	}
}

func TestPlanContainmentAKSRefusesANamedAccountThatAllowsPublicBlobs(t *testing.T) {
	for _, allows := range []string{`,"allowBlobPublicAccess":true`, ``} {
		input := containmentAKSInput(t, `"storage account list"*) echo '[{"name":"teamlogs","resourceGroup":"data"`+
			allows+`}]' ;;`)
		grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "teamlogs")
		if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "lets anyone read a blob") ||
			!strings.Contains(grant.Blockers[0].Remedy, "--allow-blob-public-access false") || grant.Storage != "" {
			t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
		}
	}
}

func TestPlanContainmentAKSRefusesANameTakenElsewhere(t *testing.T) {
	input := containmentAKSInput(t, `"storage account check-name"*) echo '{"nameAvailable":false}' ;;`)
	grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "acmeguard")
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "acmeguard is taken") ||
		grant.Storage != "" {
		t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
	}
}

func TestPlanContainmentAKSRefusesABucketName(t *testing.T) {
	input := containmentAKSInput(t, "")
	grant := PlanContainmentAKS(context.Background(), &Runner{}, input, "acme-guard")
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "not an Azure storage account name") {
		t.Fatalf("blockers = %+v", grant.Blockers)
	}
}

func capturedArgs(t *testing.T) (string, func() string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "args")
	return path, func() string {
		written, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(written)
	}
}

func TestManagementPolicyStepAddsItsRuleBesideTheAccountsOwn(t *testing.T) {
	path, captured := capturedArgs(t)
	fakeCLI(t, azureCLI, `case "$*" in
"storage account management-policy show"*) echo '{"policy":{"rules":[{"name":"keep-logs","enabled":true}]}}' ;;
"storage account management-policy create"*) echo "$*" > `+path+` ;;
*) exit 1 ;;
esac`)
	step := managementPolicyStep(&Runner{}, "sub", "rg", "acct", snapshotDays, func(context.Context) (bool, error) {
		return true, nil
	})
	if done, err := step.Check(context.Background()); err != nil || done {
		t.Fatalf("check = %v, %v", done, err)
	}
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	want := `--policy {"rules":[{"name":"keep-logs","enabled":true},{"definition":{"actions":{"baseBlob":` +
		`{"delete":{"daysAfterCreationGreaterThan":30}}},"filters":{"blobTypes":["blockBlob","appendBlob"],"prefixMatch":` +
		`["snapshots/"]}},"enabled":true,"name":"zoorik-snapshots","type":"Lifecycle"}]}`
	if got := captured(); !strings.Contains(got, want) {
		t.Fatalf("create = %s, want %s", got, want)
	}
}

func TestManagementPolicyStepLeavesARuleTheCustomerChanged(t *testing.T) {
	fakeCLI(t, azureCLI, `case "$*" in
"storage account management-policy show"*) echo '{"policy":{"rules":[{"name":"zoorik-snapshots","enabled":false}]}}' ;;
*) exit 1 ;;
esac`)
	step := managementPolicyStep(&Runner{}, "sub", "rg", "acct", snapshotDays, func(context.Context) (bool, error) {
		return true, nil
	})
	if done, err := step.Check(context.Background()); err != nil || !done {
		t.Fatalf("check = %v, %v", done, err)
	}
}

func containmentEKSInput(t *testing.T, script string) Input {
	t.Helper()
	clusterResource, parsed := kube.ParseClusterResource(testEKS.ARN())
	if !parsed {
		t.Fatal("the cluster resource does not parse")
	}
	role := "arn:aws:iam::111122223333:role/zoorik-agent-shop"
	fakeCLI(t, awsCLI, `case "$*" in
"sts get-caller-identity"*) echo '{"Account":"111122223333","Arn":"arn:aws:iam::111122223333:user/me"}' ;;
"eks describe-cluster"*) echo '{"cluster":{"arn":"`+testEKS.ARN()+`","endpoint":"https://shop.example",
"status":"ACTIVE","identity":{"oidc":{"issuer":"https://oidc.eks.eu-west-1.amazonaws.com/id/ABC"}}}}' ;;
"eks list-pod-identity-associations"*) echo '{"associations":[{"associationId":"a-1"}]}' ;;
"eks describe-pod-identity-association"*) echo '{"association":{"associationId":"a-1","roleArn":"`+role+`"}}' ;;
"eks describe-addon"*) echo '{}' ;;
"iam get-role "*) echo '{"Role":{"Arn":"`+role+`","AssumeRolePolicyDocument":`+agentPodIdentityTrust(testEKS)+`,
"Tags":[{"Key":"zoorik-cluster","Value":"`+testEKS.ARN()+`"},{"Key":"zoorik-created-by","Value":"zoorikctl"}]}}' ;;
`+script+`
*) exit 1 ;;
esac`)
	return Input{Resource: &clusterResource, Target: &kube.Target{ServerURL: "https://shop.example:443",
		Clientset: fake.NewSimpleClientset()}}
}

func TestPlanContainmentEKSMakesTheBucketAndLetsTheRoleOnlyAddToIt(t *testing.T) {
	input := containmentEKSInput(t, `"s3api head-bucket"*) echo 'An error occurred (404) when calling the HeadBucket operation: Not Found' >&2; exit 254 ;;`)
	grant := PlanContainmentEKS(context.Background(), &Runner{}, input, "")
	if len(grant.Blockers) > 0 {
		t.Fatalf("blocked: %+v", grant.Blockers)
	}
	const bucket = "zoorik-guard-snapshots-1cd0608c4714"
	titles := titlesOf(grant.Steps)
	for _, want := range []string{"Create the bucket " + bucket + " in eu-west-1",
		"Delete each snapshot in " + bucket + " 30 days after it was taken",
		"Refuse any write over a snapshot in " + bucket,
		"Allow zoorik-agent-shop to add snapshots to " + bucket} {
		if !strings.Contains(strings.Join(titles, "|"), want) {
			t.Fatalf("steps = %v, want %q", titles, want)
		}
	}
	commands := strings.Join(grant.Steps[0].Commands, "\n")
	for _, part := range []string{"s3api create-bucket --bucket " + bucket,
		"--create-bucket-configuration LocationConstraint=eu-west-1",
		"BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true"} {
		if !strings.Contains(commands, part) {
			t.Fatalf("%q is not in %s", part, commands)
		}
	}
	lifecycle := grant.Steps[1].Commands[0]
	if !strings.Contains(lifecycle, `{"Rules":[{"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1},`+
		`"Expiration":{"Days":30},"Filter":{"Prefix":"snapshots/"},"ID":"zoorik-snapshots","Status":"Enabled"}]}`) {
		t.Fatalf("lifecycle = %s", lifecycle)
	}
	if grant.Storage != "https://"+bucket+".s3.eu-west-1.amazonaws.com" || grant.Shown != bucket {
		t.Fatalf("storage = %s, shown %s", grant.Storage, grant.Shown)
	}
}

func TestPlanContainmentEKSTakesANamedBucketOnlyWhenItBlocksPublicAccess(t *testing.T) {
	blocked := containmentEKSInput(t, `"s3api head-bucket"*) echo '{}' ;;
"s3api get-public-access-block"*) echo '{"PublicAccessBlockConfiguration":{"BlockPublicAcls":true,
"IgnorePublicAcls":true,"BlockPublicPolicy":true,"RestrictPublicBuckets":true}}' ;;`)
	if grant := PlanContainmentEKS(context.Background(), &Runner{}, blocked, "acme-guard"); len(grant.Blockers) > 0 ||
		grant.Storage == "" {
		t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
	}
	for _, answer := range []string{`echo '{"PublicAccessBlockConfiguration":{"BlockPublicAcls":true}}'`,
		`echo 'An error occurred (NoSuchPublicAccessBlockConfiguration) when calling the GetPublicAccessBlock ` +
			`operation' >&2; exit 254`} {
		open := containmentEKSInput(t, `"s3api head-bucket"*) echo '{}' ;;
"s3api get-public-access-block"*) `+answer+` ;;`)
		grant := PlanContainmentEKS(context.Background(), &Runner{}, open, "team-logs")
		if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "does not block public access") ||
			!strings.Contains(grant.Blockers[0].Remedy, "put-public-access-block --bucket team-logs") ||
			grant.Storage != "" {
			t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
		}
	}
}

func TestPlanContainmentEKSRefusesABucketOfAnotherAccount(t *testing.T) {
	input := containmentEKSInput(t, `"s3api head-bucket"*) echo 'An error occurred (403) when calling the HeadBucket operation: Forbidden' >&2; exit 254 ;;`)
	grant := PlanContainmentEKS(context.Background(), &Runner{}, input, "theirs")
	if len(grant.Blockers) != 1 || !strings.Contains(grant.Blockers[0].What, "theirs is not in account") ||
		grant.Storage != "" {
		t.Fatalf("blockers = %+v, storage %q", grant.Blockers, grant.Storage)
	}
}

func TestLifecycleStepAddsItsRuleBesideTheBucketsOwn(t *testing.T) {
	path, captured := capturedArgs(t)
	fakeCLI(t, awsCLI, `case "$*" in
"s3api get-bucket-lifecycle-configuration"*) echo '{"Rules":[{"ID":"logs","Status":"Enabled"}]}' ;;
"s3api put-bucket-lifecycle-configuration"*) echo "$*" > `+path+` ;;
*) exit 1 ;;
esac`)
	step := lifecycleStep(&Runner{}, testEKS, "b")
	if err := step.Apply(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := captured(); !strings.Contains(got, `{"Rules":[{"ID":"logs","Status":"Enabled"},`+
		`{"AbortIncompleteMultipartUpload"`) {
		t.Fatalf("put = %s", got)
	}
}

func TestPlanContainmentOffEKSRemovesTheSnapshotPolicyOnly(t *testing.T) {
	input := containmentEKSInput(t, `"iam get-role-policy"*"zoorik-guard-snapshots-shop"*) echo '{}' ;;`)
	plan := PlanContainmentOffEKS(context.Background(), &Runner{}, input)
	if len(plan.Blockers) > 0 {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	if titles := titlesOf(plan.Steps); !reflect.DeepEqual(titles,
		[]string{"Remove the inline policy zoorik-guard-snapshots-shop from zoorik-agent-shop"}) {
		t.Fatalf("steps = %v", titles)
	}
}

func TestGuardAssignmentsInFindTheSnapshotWriter(t *testing.T) {
	fakeCLI(t, azureCLI, `case "$*" in
*"--name Zoorik Guard snapshot writer"*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-writer"}]' ;;
*"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-writer"*) echo '[{"id":"as-writer","description":"Zoorik Guard for `+
		testAKS.ID()+`"},{"id":"as-other","description":"Zoorik Guard for another"}]' ;;
*) echo '[]' ;;
esac`)
	ids, err := guardAssignmentsIn(context.Background(), &Runner{}, testAKS, testAKS.Subscription)
	if err != nil || !reflect.DeepEqual(ids, []string{"as-writer"}) {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	ids, err = snapshotAssignmentsIn(context.Background(), &Runner{}, testAKS)
	if err != nil || !reflect.DeepEqual(ids, []string{"as-writer"}) {
		t.Fatalf("snapshot ids = %v, %v", ids, err)
	}
}

func TestPlanContainmentOffAKSRemovesTheSnapshotWriterAssignmentOnly(t *testing.T) {
	input := containmentAKSInput(t, `*"--name Zoorik Guard snapshot writer"*) echo '[{"id":"/subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-writer"}]' ;;
*"role assignment list"*"--role /subscriptions/sub/providers/Microsoft.Authorization/roleDefinitions/def-writer"*) echo '[{"id":"as-writer","description":"Zoorik Guard for `+
		containmentAKS.ID()+`"}]' ;;`)
	plan := PlanContainmentOffAKS(context.Background(), &Runner{}, input)
	if len(plan.Blockers) > 0 {
		t.Fatalf("blocked: %+v", plan.Blockers)
	}
	if titles := titlesOf(plan.Steps); !reflect.DeepEqual(titles,
		[]string{"Remove Guard's add-only access to the snapshot storage"}) {
		t.Fatalf("steps = %v", titles)
	}
	if command := plan.Steps[0].Commands[0]; !strings.Contains(command, "as-writer") ||
		strings.Contains(command, "AcrPull") {
		t.Fatalf("command = %s", command)
	}
}
