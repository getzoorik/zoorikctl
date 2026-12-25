package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

const (
	containmentTitle = "Guard's snapshot storage"

	snapshotContainer = "snapshots"

	snapshotPrefix = "snapshots/"

	snapshotDays = 30

	unfinishedUploadDays = 1

	snapshotRule = "zoorik-snapshots"

	snapshotCreateOnly = "ZoorikSnapshotsCreateOnly"

	snapshotWriterRole = "Zoorik Guard snapshot writer"

	snapshotWriterRoleDescription = "Lets the zoorik-agent of one AKS cluster add snapshots to Guard's snapshot " +
		"container. It cannot read, overwrite or delete one."

	snapshotAddAction = "Microsoft.Storage/storageAccounts/blobServices/containers/blobs/add/action"

	snapshotAccountPrefix = "zoorikguard"

	snapshotAccountHash = 13

	snapshotBucketPrefix = "zoorik-guard-snapshots-"

	snapshotBucketHash = 12

	snapshotPolicyPrefix = "zoorik-guard-snapshots-"

	allPublicAccessBlocked = "BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true," +
		"RestrictPublicBuckets=true"

	SnapshotsStay = "The storage and its snapshots stay, and each snapshot deletes itself 30 days after it was taken, " +
		"or once a longer retention policy on the storage ends."
)

var (
	snapshotWriter = customRole{name: snapshotWriterRole, description: snapshotWriterRoleDescription,
		dataActions: []string{snapshotAddAction}, allows: "add a snapshot to the container it is assigned on, never " +
			"read, overwrite or delete one"}

	storageAccountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

	aksContainment = purpose{aim: "Guard cannot keep a snapshot", allowed: "create storage accounts, managed " +
		"identities, custom roles and role assignments in the cluster's subscription (Owner, or Contributor with " +
		"User Access Administrator)", gives: "Guard's snapshot storage"}

	eksContainment = purpose{aim: "Guard cannot keep a snapshot", allowed: "create S3 buckets, their lifecycle " +
		"rules and bucket policies, IAM roles, their inline policies and EKS pod identity associations in the " +
		"cluster's account",
		gives: "Guard's snapshot storage"}

	aksContainmentOff = purpose{aim: "Guard's add-only access to the snapshot storage cannot be removed",
		allowed: "read the cluster and delete role assignments in the cluster's subscription"}

	eksContainmentOff = purpose{aim: "Guard's add-only access to the snapshot storage cannot be removed",
		allowed: "read the agent's IAM role and delete its inline policies in the cluster's account"}
)

type Containment struct {
	NodeDeletion
	Storage string
	Shown   string
}

func ValidSnapshotStorage(name string) bool {
	return bucketName.MatchString(name)
}

func snapshotAccountOf(cluster AzureCluster) string {
	sum := sha256.Sum256([]byte(strings.ToLower(cluster.ID())))
	return snapshotAccountPrefix + hex.EncodeToString(sum[:])[:snapshotAccountHash]
}

func snapshotBucketOf(cluster EKSCluster) string {
	sum := sha256.Sum256([]byte(cluster.ARN()))
	return snapshotBucketPrefix + hex.EncodeToString(sum[:])[:snapshotBucketHash]
}

func snapshotPolicyOf(cluster EKSCluster) string {
	return boundedName(snapshotPolicyPrefix, cluster.Name, inlinePolicyNameLimit)
}

func containmentNote(shown string, days int) string {
	return "Containment is on, so Guard can cut a pod off, stop it, and add snapshots to " + shown + ", kept " +
		fmt.Sprint(days) + " days. Guard can't read, replace or delete a snapshot."
}

type retentionPolicy struct {
	Days      int    `json:"immutabilityPeriodSinceCreationInDays"`
	State     string `json:"state"`
	Append    bool   `json:"allowProtectedAppendWrites"`
	AppendAll bool   `json:"allowProtectedAppendWritesAll"`
}

func (p retentionPolicy) appends() bool {
	return p.Append || p.AppendAll
}

func (p retentionPolicy) held() bool {
	return p.Days > 0 && p.appends()
}

func (p retentionPolicy) refusesAppends() bool {
	return strings.EqualFold(p.State, "Locked") && !p.appends()
}

func (p retentionPolicy) days() int {
	if p.Days > 0 {
		return p.Days
	}
	return snapshotDays
}

func (p retentionPolicy) kept() int {
	return max(p.days(), snapshotDays)
}

func retentionSelector(subscription, group, account string) []string {
	return []string{"--subscription", subscription, "--resource-group", group, "--account-name", account,
		"--container-name", snapshotContainer}
}

func retentionOf(ctx context.Context, runner *Runner, subscription, group, account string) (retentionPolicy, error) {
	var shown retentionPolicy
	err := runner.JSON(ctx, Cmd(azureCLI, append(append([]string{"storage", "container", "immutability-policy",
		"show"}, retentionSelector(subscription, group, account)...), "-o", "json")...), &shown)
	if stderrHas(err, "ContainerNotFound") || NotFound(err) {
		return retentionPolicy{}, nil
	}
	return shown, err
}

type storageAccount struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	ResourceGroup         string `json:"resourceGroup"`
	AllowBlobPublicAccess *bool  `json:"allowBlobPublicAccess"`
}

func PlanContainmentAKS(ctx context.Context, runner *Runner, input Input, name string) Containment {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: containmentTitle, Credential: "your Azure CLI sign-in (az)"}
	agent, ok := agentIdentityAKS(ctx, runner, &plan, input, aksContainment)
	if !ok {
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	if agent.module {
		plan.block("The agent's identity "+agent.chosen.Name+" was made by the Terraform module, which does not set "+
			"up containment.", "Turn Containment off in the Connect dialog, or connect with an identity zoorikctl "+
			"makes. Nothing has been changed for containment.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	cluster := agent.cluster
	subscription := cluster.Subscription
	account := name
	if account == "" {
		account = snapshotAccountOf(cluster)
	}
	if !storageAccountName.MatchString(account) {
		plan.block("--snapshot-storage "+account+" is not an Azure storage account name: 3 to 24 lowercase "+
			"letters and digits.", "Pass --snapshot-storage with such a name, or leave it out, and run this again. "+
			"Nothing has been changed.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	var accounts []storageAccount
	if err := runner.JSON(ctx, Cmd(azureCLI, "storage", "account", "list", "--subscription", subscription, "-o",
		"json"), &accounts); err != nil {
		plan.block("Azure would not list the storage accounts of subscription "+subscription+": "+err.Error(),
			"Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	group, exists := cluster.ResourceGroup, false
	for _, found := range accounts {
		if strings.EqualFold(found.Name, account) {
			group, exists = found.ResourceGroup, true
			plan.Found = append(plan.Found, "Storage account "+account+" in "+group)
			if found.AllowBlobPublicAccess == nil || *found.AllowBlobPublicAccess {
				plan.block("The storage account "+account+" lets anyone read a blob it makes public, so a "+
					"snapshot could be read from outside.", "Turn that off with az storage account update --name "+
					account+" --resource-group "+group+" --allow-blob-public-access false, or pass another "+
					"--snapshot-storage, and run this again. Nothing has been changed.")
				return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
			}
		}
	}
	var retention retentionPolicy
	if exists {
		var err error
		if retention, err = retentionOf(ctx, runner, subscription, group, account); err != nil {
			plan.block("Azure would not show the retention policy of "+account+"/"+snapshotContainer+": "+
				err.Error(), "Check that your sign-in may read it, and run this again. Nothing has been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
		if retention.refusesAppends() {
			plan.block("The container "+account+"/"+snapshotContainer+" keeps a locked retention policy that "+
				"refuses appends, so Guard could not write a snapshot to it.", "Pass --snapshot-storage with another "+
				"storage account, and run this again. Nothing has been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
	}
	if !exists {
		var named struct {
			NameAvailable bool `json:"nameAvailable"`
		}
		if err := runner.JSON(ctx, Cmd(azureCLI, "storage", "account", "check-name", "--name", account, "-o",
			"json"), &named); err != nil {
			plan.block("Azure would not say whether the storage account name "+account+" is free: "+err.Error(),
				"Check your sign-in, and run this again. Nothing has been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
		if !named.NameAvailable {
			plan.block("The storage account name "+account+" is taken outside subscription "+subscription+".",
				"Pass --snapshot-storage with another name, and run this again. Nothing has been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
	}
	extended, ok := roleToDefine(ctx, runner, &plan, subscription, snapshotWriter)
	if !ok {
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	accountID := "/subscriptions/" + subscription + "/resourceGroups/" + group +
		"/providers/Microsoft.Storage/storageAccounts/" + account
	shown := account + "/" + snapshotContainer
	plan.note(containmentNote(shown, retention.kept()))
	present := func(ctx context.Context) (bool, error) {
		var listed []storageAccount
		if err := runner.JSON(ctx, Cmd(azureCLI, "storage", "account", "list", "--subscription", subscription,
			"--resource-group", group, "-o", "json"), &listed); err != nil {
			return false, err
		}
		for _, found := range listed {
			if strings.EqualFold(found.Name, account) {
				return true, nil
			}
		}
		return false, nil
	}
	plan.Steps = append(plan.Steps, agent.steps...)
	plan.Steps = append(plan.Steps,
		storageAccountStep(runner, cluster, agent.location, subscription, group, account, present),
		snapshotContainerStep(runner, subscription, group, account, present),
		retentionStep(runner, subscription, group, account, retention, present),
		managementPolicyStep(runner, subscription, group, account, retention.kept(), present),
		roleDefinitionStep(runner, subscription, snapshotWriter, extended),
		guardAssignmentStep(runner, cluster, agent, snapshotWriterRole, shownRoleID(snapshotWriterRole),
			rememberRole(func(ctx context.Context) (string, error) {
				return snapshotWriter.id(ctx, runner, subscription)
			}), accountID+"/blobServices/default/containers/"+snapshotContainer, "the container "+shown,
			"It lets the identity add a snapshot to "+shown+" and nothing else: it cannot read, overwrite or "+
				"delete one, or reach another container."))
	return Containment{NodeDeletion: NodeDeletion{Plan: plan, Bind: agent.bind(runner)},
		Storage: "https://" + account + ".blob.core.windows.net/" + snapshotContainer, Shown: shown}
}

func storageAccountStep(runner *Runner, cluster AzureCluster, location, subscription, group, account string,
	present func(ctx context.Context) (bool, error)) Step {
	args := []string{"storage", "account", "create", "--subscription", subscription, "--resource-group", group,
		"--name", account}
	if location != "" {
		args = append(args, "--location", location)
	}
	create := Cmd(azureCLI, append(args, "--kind", "StorageV2", "--sku", "Standard_LRS", "--https-only", "true",
		"--min-tls-version", "TLS1_2", "--allow-blob-public-access", "false", "--allow-shared-key-access", "false",
		"--tags", clusterTag+"="+clusterTagValue(cluster.ID()), createdByTag+"="+createdByZoorikctl, "-o",
		"none")...)
	return Step{
		Title: "Create the storage account " + account + " in " + group,
		Why: "Guard keeps each snapshot there, in your subscription, and nothing of it reaches Zoorik. It takes " +
			"HTTPS only, no public access and no shared keys.",
		Commands: []string{create.String()},
		Check:    present,
		Apply: func(ctx context.Context, note func(string)) error {
			done, err := present(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func snapshotContainerStep(runner *Runner, subscription, group, account string,
	present func(ctx context.Context) (bool, error)) Step {
	selector := []string{"--subscription", subscription, "--resource-group", group, "--storage-account", account,
		"--name", snapshotContainer}
	create := Cmd(azureCLI, append(append([]string{"storage", "container-rm", "create"}, selector...), "-o",
		"none")...)
	exists := func(ctx context.Context) (bool, error) {
		if there, err := present(ctx); err != nil || !there {
			return false, err
		}
		var found struct {
			Exists bool `json:"exists"`
		}
		err := runner.JSON(ctx, Cmd(azureCLI, append(append([]string{"storage", "container-rm", "exists"},
			selector...), "-o", "json")...), &found)
		return found.Exists, err
	}
	return Step{
		Title:    "Create the container " + snapshotContainer + " in " + account,
		Why:      "Guard adds each snapshot to it.",
		Commands: []string{create.String()},
		Check:    exists,
		Apply: func(ctx context.Context, note func(string)) error {
			done, err := exists(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, create)
		},
	}
}

func retentionStep(runner *Runner, subscription, group, account string, found retentionPolicy,
	present func(ctx context.Context) (bool, error)) Step {
	create := func(days int) Command {
		return Cmd(azureCLI, append(append([]string{"storage", "container", "immutability-policy", "create"},
			retentionSelector(subscription, group, account)...), "--period", fmt.Sprint(days),
			"--allow-protected-append-writes", "true", "-o", "none")...)
	}
	read := func(ctx context.Context) (retentionPolicy, error) {
		if there, err := present(ctx); err != nil || !there {
			return retentionPolicy{}, err
		}
		return retentionOf(ctx, runner, subscription, group, account)
	}
	days := fmt.Sprint(found.days())
	return Step{
		Title: "Refuse to replace or delete a snapshot in " + account + "/" + snapshotContainer + " for " + days +
			" days",
		Why: "The container's time-based retention policy, unlocked, lets a blob be added and an append blob grow, " +
			"and refuses an overwrite or a delete until " + days + " days after the blob's last append. So even a " +
			"stolen credential cannot replace or delete a snapshot, though one that may add can grow a snapshot's " +
			"file, which then stays " + days + " days after that append. A policy already there keeps its period " +
			"and only gets append writes allowed. The lifecycle rule deletes each snapshot after. You may change " +
			"this policy.",
		Commands: []string{create(found.days()).String()},
		Check: func(ctx context.Context) (bool, error) {
			held, err := read(ctx)
			return err == nil && held.held(), err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			held, err := read(ctx)
			if err != nil || held.held() {
				return err
			}
			return runner.Run(ctx, create(held.days()))
		},
	}
}

func snapshotLifecycleRuleAzure() map[string]any {
	return map[string]any{"enabled": true, "name": snapshotRule, "type": "Lifecycle", "definition": map[string]any{
		"actions": map[string]any{"baseBlob": map[string]any{"delete": map[string]any{
			"daysAfterCreationGreaterThan": snapshotDays}}},
		"filters": map[string]any{"blobTypes": []string{"blockBlob", "appendBlob"},
			"prefixMatch": []string{snapshotPrefix}}}}
}

func managementPolicyStep(runner *Runner, subscription, group, account string, kept int,
	present func(ctx context.Context) (bool, error)) Step {
	selector := []string{"--subscription", subscription, "--resource-group", group, "--account-name", account}
	rules := func(ctx context.Context) ([]json.RawMessage, bool, error) {
		if there, err := present(ctx); err != nil || !there {
			return nil, false, err
		}
		var shown struct {
			Policy struct {
				Rules []json.RawMessage `json:"rules"`
			} `json:"policy"`
		}
		err := runner.JSON(ctx, Cmd(azureCLI, append(append([]string{"storage", "account", "management-policy",
			"show"}, selector...), "-o", "json")...), &shown)
		if stderrHas(err, "ManagementPolicyNotFound", "No ManagementPolicy found") || NotFound(err) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return shown.Policy.Rules, hasRuleNamed(shown.Policy.Rules, "name", snapshotRule), nil
	}
	policy := func(existing []json.RawMessage) Command {
		all := append(append([]any{}, rawValues(existing)...), snapshotLifecycleRuleAzure())
		return Cmd(azureCLI, append(append([]string{"storage", "account", "management-policy", "create"},
			selector...), "--policy", compactJSON(map[string]any{"rules": all}), "-o", "none")...)
	}
	return Step{
		Title: "Delete each snapshot in " + account + " " + fmt.Sprint(kept) + " days after it was taken",
		Why: "The lifecycle rule " + snapshotRule + " deletes the blobs under " + snapshotPrefix + " " +
			fmt.Sprint(snapshotDays) + " days after creation, once their retention has ended. The account's other " +
			"rules stay, and you may change this one.",
		Commands: []string{policy(nil).String()},
		Check: func(ctx context.Context) (bool, error) {
			_, done, err := rules(ctx)
			return done, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			existing, done, err := rules(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, policy(existing))
		},
	}
}

func hasRuleNamed(rules []json.RawMessage, key, name string) bool {
	for _, raw := range rules {
		var rule map[string]any
		if json.Unmarshal(raw, &rule) == nil && rule[key] == name {
			return true
		}
	}
	return false
}

func rawValues(raws []json.RawMessage) []any {
	values := make([]any, 0, len(raws))
	for _, raw := range raws {
		values = append(values, raw)
	}
	return values
}

func snapshotPolicy(cluster EKSCluster, bucket string) string {
	resource := "arn:" + cluster.Partition + ":s3:::" + bucket + "/" + snapshotPrefix + "*"
	owned := map[string]any{"s3:ResourceAccount": cluster.Account}
	return compactJSON(map[string]any{"Version": "2012-10-17", "Statement": []any{
		map[string]any{"Sid": "AddSnapshotsOnly", "Effect": "Allow", "Action": "s3:PutObject", "Resource": resource,
			"Condition": map[string]any{"Null": map[string]any{"s3:if-none-match": "false"}, "StringEquals": owned}},
		map[string]any{"Sid": "AddSnapshotsInParts", "Effect": "Allow", "Action": "s3:PutObject",
			"Resource": resource, "Condition": map[string]any{
				"Bool": map[string]any{"s3:ObjectCreationOperation": "false"}, "StringEquals": owned}},
	}})
}

func snapshotCreateOnlyStatement(cluster EKSCluster, bucket string) map[string]any {
	return map[string]any{"Sid": snapshotCreateOnly, "Effect": "Deny", "Principal": "*", "Action": "s3:PutObject",
		"Resource": "arn:" + cluster.Partition + ":s3:::" + bucket + "/" + snapshotPrefix + "*",
		"Condition": map[string]any{"Null": map[string]any{"s3:if-none-match": "true"},
			"Bool": map[string]any{"s3:ObjectCreationOperation": "true"}}}
}

func snapshotLifecycleRuleAWS() map[string]any {
	return map[string]any{"ID": snapshotRule, "Status": "Enabled", "Filter": map[string]any{"Prefix": snapshotPrefix},
		"Expiration":                     map[string]any{"Days": snapshotDays},
		"AbortIncompleteMultipartUpload": map[string]any{"DaysAfterInitiation": unfinishedUploadDays}}
}

func s3Host(cluster EKSCluster) string {
	if strings.HasPrefix(cluster.Partition, "aws-cn") {
		return "s3." + cluster.Region + ".amazonaws.com.cn"
	}
	return "s3." + cluster.Region + ".amazonaws.com"
}

func PlanContainmentEKS(ctx context.Context, runner *Runner, input Input, name string) Containment {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: containmentTitle, Credential: "your AWS CLI credentials (aws)"}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksContainment)
	if !ok {
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	if agent.module {
		plan.block("The agent's role "+agent.name+" was made by the Terraform module, which does not set up "+
			"containment.", "Turn Containment off in the Connect dialog, or connect with a role zoorikctl makes. "+
			"Nothing has been changed for containment.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	}
	cluster := agent.cluster
	bucket := name
	if bucket == "" {
		bucket = snapshotBucketOf(cluster)
	}
	exists, err := bucketHere(ctx, runner, cluster, bucket)
	switch {
	case stderrHas(err, "(403)", "Forbidden"):
		plan.block("The bucket "+bucket+" is not in account "+cluster.Account+", or your credentials may not read "+
			"it.", "Pass --snapshot-storage with a bucket of this account, or with a free name, and run this again. "+
			"Nothing has been changed.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	case err != nil:
		plan.block("AWS would not say whether the bucket "+bucket+" exists: "+err.Error(),
			"Check that your credentials may read S3 buckets in account "+cluster.Account+", and run this again. "+
				"Nothing has been changed.")
		return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
	case exists:
		plan.Found = append(plan.Found, "Bucket "+bucket+" in account "+cluster.Account)
		blocked, err := publicAccessBlocked(ctx, runner, cluster, bucket)
		if err != nil {
			plan.block("AWS would not say whether the bucket "+bucket+" blocks public access: "+err.Error(),
				"Check that your credentials may read its public access block, and run this again. Nothing has "+
					"been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
		if !blocked {
			plan.block("The bucket "+bucket+" does not block public access, so a snapshot could be read from "+
				"outside.", "Turn on its four public access blocks with aws s3api put-public-access-block --bucket "+
				bucket+" --public-access-block-configuration "+allPublicAccessBlocked+", or pass another "+
				"--snapshot-storage, and run this again. Nothing has been changed.")
			return Containment{NodeDeletion: NodeDeletion{Plan: plan}}
		}
	}
	policyName := snapshotPolicyOf(cluster)
	plan.note(containmentNote(bucket, snapshotDays))
	plan.Steps = append([]Step{bucketStep(runner, cluster, bucket), lifecycleStep(runner, cluster, bucket),
		createOnlyStep(runner, cluster, bucket)},
		agent.steps(runner, inlinePolicyStep(runner, cluster, agent.name, policyName, snapshotPolicy(cluster, bucket),
			"Allow "+agent.name+" to add snapshots to "+bucket,
			"The inline policy "+policyName+" lets it add a file under "+snapshotPrefix+" in "+bucket+" only "+
				"when no file of that name is there and the bucket belongs to account "+cluster.Account+", so it "+
				"never reads, replaces or deletes a snapshot. The policy is named for this cluster, so it never "+
				"replaces another cluster's."))...)
	return Containment{NodeDeletion: NodeDeletion{Plan: plan, Bind: agent.bind(runner)},
		Storage: "https://" + bucket + "." + s3Host(cluster), Shown: bucket}
}

func bucketHere(ctx context.Context, runner *Runner, cluster EKSCluster, bucket string) (bool, error) {
	err := runner.Run(ctx, Cmd(awsCLI, awsArgs(cluster, "s3api", "head-bucket", "--bucket", bucket,
		"--expected-bucket-owner", cluster.Account)...))
	if stderrHas(err, "(404)", "Not Found", "NoSuchBucket") {
		return false, nil
	}
	return err == nil, err
}

func publicAccessBlocked(ctx context.Context, runner *Runner, cluster EKSCluster, bucket string) (bool, error) {
	var shown struct {
		Configuration struct {
			BlockPublicAcls       bool
			IgnorePublicAcls      bool
			BlockPublicPolicy     bool
			RestrictPublicBuckets bool
		} `json:"PublicAccessBlockConfiguration"`
	}
	err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "s3api", "get-public-access-block", "--bucket", bucket,
		"--expected-bucket-owner", cluster.Account)...), &shown)
	if stderrHas(err, "NoSuchPublicAccessBlockConfiguration") {
		return false, nil
	}
	blocks := shown.Configuration
	return blocks.BlockPublicAcls && blocks.IgnorePublicAcls && blocks.BlockPublicPolicy &&
		blocks.RestrictPublicBuckets, err
}

func bucketStep(runner *Runner, cluster EKSCluster, bucket string) Step {
	args := []string{"s3api", "create-bucket", "--bucket", bucket}
	if cluster.Region != "us-east-1" {
		args = append(args, "--create-bucket-configuration", "LocationConstraint="+cluster.Region)
	}
	create := Cmd(awsCLI, awsArgs(cluster, args...)...)
	block := Cmd(awsCLI, awsArgs(cluster, "s3api", "put-public-access-block", "--bucket", bucket,
		"--public-access-block-configuration", allPublicAccessBlocked)...)
	present := func(ctx context.Context) (bool, error) {
		return bucketHere(ctx, runner, cluster, bucket)
	}
	return Step{
		Title: "Create the bucket " + bucket + " in " + cluster.Region,
		Why: "Guard keeps each snapshot there, in your account, and nothing of it reaches Zoorik. All four public " +
			"access blocks are on.",
		Commands: []string{create.String(), block.String()},
		Check:    present,
		Apply: func(ctx context.Context, note func(string)) error {
			done, err := present(ctx)
			if err != nil || done {
				return err
			}
			if err := runner.Run(ctx, create); err != nil {
				return err
			}
			return runner.Run(ctx, block)
		},
	}
}

func lifecycleStep(runner *Runner, cluster EKSCluster, bucket string) Step {
	rules := func(ctx context.Context) ([]json.RawMessage, bool, error) {
		var shown struct {
			Rules []json.RawMessage `json:"Rules"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "s3api", "get-bucket-lifecycle-configuration",
			"--bucket", bucket)...), &shown)
		if stderrHas(err, "NoSuchLifecycleConfiguration", "NoSuchBucket", "(404)") {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return shown.Rules, hasRuleNamed(shown.Rules, "ID", snapshotRule), nil
	}
	put := func(existing []json.RawMessage) Command {
		all := append(append([]any{}, rawValues(existing)...), snapshotLifecycleRuleAWS())
		return Cmd(awsCLI, awsArgs(cluster, "s3api", "put-bucket-lifecycle-configuration", "--bucket", bucket,
			"--lifecycle-configuration", compactJSON(map[string]any{"Rules": all}))...)
	}
	return Step{
		Title: "Delete each snapshot in " + bucket + " " + fmt.Sprint(snapshotDays) + " days after it was taken",
		Why: "The lifecycle rule " + snapshotRule + " expires the objects under " + snapshotPrefix + " after " +
			fmt.Sprint(snapshotDays) + " days, and aborts an upload left unfinished after " +
			fmt.Sprint(unfinishedUploadDays) + " day. The bucket's other rules stay, and you may change this one.",
		Commands: []string{put(nil).String()},
		Check: func(ctx context.Context) (bool, error) {
			_, done, err := rules(ctx)
			return done, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			existing, done, err := rules(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, put(existing))
		},
	}
}

func createOnlyStep(runner *Runner, cluster EKSCluster, bucket string) Step {
	policy := func(ctx context.Context) (map[string]json.RawMessage, []json.RawMessage, bool, error) {
		var shown struct {
			Policy string `json:"Policy"`
		}
		err := runner.JSON(ctx, Cmd(awsCLI, awsArgs(cluster, "s3api", "get-bucket-policy", "--bucket", bucket)...),
			&shown)
		if stderrHas(err, "NoSuchBucketPolicy", "NoSuchBucket", "(404)") {
			return nil, nil, false, nil
		}
		if err != nil {
			return nil, nil, false, err
		}
		var document map[string]json.RawMessage
		if err := json.Unmarshal([]byte(shown.Policy), &document); err != nil {
			return nil, nil, false, fmt.Errorf("the bucket policy of %s is not JSON: %w", bucket, err)
		}
		var statements []json.RawMessage
		if raw := document["Statement"]; len(raw) > 0 && json.Unmarshal(raw, &statements) != nil {
			statements = []json.RawMessage{raw}
		}
		return document, statements, hasRuleNamed(statements, "Sid", snapshotCreateOnly), nil
	}
	put := func(document map[string]json.RawMessage, statements []json.RawMessage) Command {
		written := map[string]any{"Version": "2012-10-17"}
		for key, value := range document {
			written[key] = value
		}
		written["Statement"] = append(rawValues(statements), snapshotCreateOnlyStatement(cluster, bucket))
		return Cmd(awsCLI, awsArgs(cluster, "s3api", "put-bucket-policy", "--bucket", bucket, "--policy",
			compactJSON(written))...)
	}
	return Step{
		Title: "Refuse any write over a snapshot in " + bucket,
		Why: "The bucket policy statement " + snapshotCreateOnly + " refuses, for anyone, a write under " +
			snapshotPrefix + " that does not carry If-None-Match, so even a stolen credential cannot replace a " +
			"snapshot. The bucket's other statements stay.",
		Commands: []string{put(nil, nil).String()},
		Check: func(ctx context.Context) (bool, error) {
			_, _, done, err := policy(ctx)
			return done, err
		},
		Apply: func(ctx context.Context, note func(string)) error {
			document, statements, done, err := policy(ctx)
			if err != nil || done {
				return err
			}
			return runner.Run(ctx, put(document, statements))
		},
	}
}

func snapshotAssignmentsIn(ctx context.Context, runner *Runner, cluster AzureCluster) ([]string, error) {
	return describedAssignments(ctx, runner, cluster, cluster.Subscription, "", []string{snapshotWriterRole})
}

func PlanContainmentOffAKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAzure, Provisioner: containmentTitle, Credential: "your Azure CLI sign-in (az)"}
	cluster, _, _, ok := signInAKS(ctx, runner, &plan, input, aksContainmentOff)
	if !ok {
		return plan
	}
	ids, err := snapshotAssignmentsIn(ctx, runner, cluster)
	if err != nil {
		plan.block("Azure would not list the role assignments of subscription "+cluster.Subscription+": "+
			err.Error(), "Check that your sign-in may read them, and run this again. Nothing has been changed.")
		return plan
	}
	if len(ids) > 0 {
		plan.Found = append(plan.Found, fmt.Sprintf("%d \"%s\" assignment(s) for this cluster", len(ids),
			snapshotWriterRole))
		plan.Steps = append(plan.Steps, describedAssignmentRemovalStep(runner, cluster.Subscription,
			"Guard's add-only access to the snapshot storage",
			"It let the agent's identity add snapshots to the storage. "+SnapshotsStay, ids,
			func(ctx context.Context) ([]string, error) { return snapshotAssignmentsIn(ctx, runner, cluster) }))
	}
	return plan
}

func PlanContainmentOffEKS(ctx context.Context, runner *Runner, input Input) Plan {
	plan := Plan{Cloud: kube.CloudAWS, Provisioner: containmentTitle, Credential: "your AWS CLI credentials (aws)"}
	agent, ok := agentRoleEKS(ctx, runner, &plan, input, eksContainmentOff)
	if !ok {
		return plan
	}
	policy := snapshotPolicyOf(agent.cluster)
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
			snapshotPolicyRemoved))
	}
	return plan
}

const snapshotPolicyRemoved = "It let the role add snapshots to the snapshot storage. " + SnapshotsStay
