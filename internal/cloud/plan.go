package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/kube"
)

const (
	ProvisionerNAP = "AKS Node Auto Provisioning"

	ProvisionerKarpenter = "Karpenter"

	ProvisionerAutoMode = "EKS Auto Mode"

	crdWait = 5 * time.Minute

	crdPoll = 5 * time.Second

	stepSettleWait = time.Minute

	PermissionTitle = "the cloud permission"

	ViaAzureWorkloadIdentity = "Azure workload identity"

	ViaPodIdentity = "EKS Pod Identity"

	ViaIRSA = "IRSA"

	agentIdentityPrefix = "zoorik-agent-"

	agentCredentialName = "zoorik-agent"

	clusterTag = "zoorik-cluster"

	createdByTag = "zoorik-created-by"

	createdByZoorikctl = "zoorikctl"

	createdByTerraform = "terraform"

	moduleAppRegistries = "add the registry to the Terraform module's app_registries"

	moduleGuardRegistry = "set the Terraform module's guard_registry to the registry"

	moduleApply = "apply the Terraform module again"

	nodeManagerRole = "Zoorik Node Manager v1"

	offerReaderRole = "Zoorik Machine Offer Reader v2"

	clusterReaderRole = "Zoorik Cluster Reader v1"

	spotQuotaRole = "Zoorik Spot Quota Reader v1"

	spotCapacityRole = "Zoorik Spot Capacity Reader v1"

	nodeRemovalPolicyName = "ZoorikNodeRemoval"

	aksRecordKey = "aks.json"

	eksRecordKey = "eks.json"

	azureIdentityNameLimit = 128

	tokenExchangeAudience = "api://AzureADTokenExchange"

	stsAudience = "sts.amazonaws.com"

	tagValueLimit = 256

	hashedTagPrefix = "sha256:"
)

type Step struct {
	Title      string
	Why        string
	Commands   []string
	NotInPlace string
	Done       bool
	Check      func(ctx context.Context) (bool, error)
	Apply      func(ctx context.Context, note func(string)) error
	Kept       func() string
	// Leftover is the old Zoorik access this step could not remove; nil when there is none.
	Leftover func() *Leftover
}

// Leftover is old Zoorik access that zoorikctl could not remove: a delete lock kept it, or Azure refused the delete.
// Zoorik works without removing it; an admin removes it by hand with Command.
type Leftover struct {
	What    string
	Lock    string
	Refused string
	Command string
}

// Leftovers lists the old access the plan's steps left in place.
func (p Plan) Leftovers() []Leftover {
	var left []Leftover
	for _, step := range p.Steps {
		if step.Leftover == nil {
			continue
		}
		if item := step.Leftover(); item != nil {
			left = append(left, *item)
		}
	}
	return left
}

// Held is a right of an identity or role a Terraform module made. Connect only checks it, and Fix says how the module
// adds it.
type Held struct {
	What  string
	Fix   string
	Check func(ctx context.Context) (bool, error)
}

func heldBy(step Step, what, fix string) Held {
	return Held{What: what, Fix: fix, Check: step.Check}
}

type Blocker struct {
	What    string
	Remedy  string
	Tooling bool
}

type Plan struct {
	Cloud       string
	Provisioner string
	Cluster     string
	Matched     bool
	Credential  string
	Found       []string
	Blockers    []Blocker
	Notes       []string
	Steps       []Step
	Summary     string
	CannotRun   *Blocker
	RecordKey   string
	RecordPools string
	BuiltIn     []string
	SwitchOff   func(pinned []string) []Step
	// Module names the agent's identity or role when a Terraform module made it: connect changes none of its rights,
	// and Held lists them.
	Module string
	Held   []Held
}

type Binding struct {
	Identity string
	Via      string
	Annotate bool
}

func (b Binding) InjectedEnv() (string, string) {
	switch b.Via {
	case ViaAzureWorkloadIdentity:
		return "AZURE_CLIENT_ID", b.Identity
	case ViaIRSA:
		return "AWS_ROLE_ARN", b.Identity
	}
	return "AWS_CONTAINER_CREDENTIALS_FULL_URI", ""
}

type NodeDeletion struct {
	Plan
	Bind  func(ctx context.Context) (Binding, error)
	roles []string
}

func (d NodeDeletion) ProvisionerRole() string {
	if len(d.roles) == 0 {
		return ""
	}
	return d.roles[0]
}

type VMDisks struct {
	Plan
	TaggedFor string
}

func (p VMDisks) Later() string {
	if p.Cloud == kube.CloudAWS {
		return vmGrantLaterAWS
	}
	return vmGrantLaterAzure
}

type Input struct {
	Target   *kube.Target
	Found    kube.Autoprovisioner
	Resource *kube.ClusterResource
	Kept     *kube.ClusterResource
	Region   string
	Occupant string
}

type purpose struct {
	aim     string
	allowed string
	gives   string
	removal bool
}

var (
	aksProvisioner = purpose{aim: "Zoorik cannot run the machines", allowed: "update the cluster and its node pools"}

	aksNodeDeletion = purpose{aim: "the cloud permission cannot be granted", allowed: "create managed identities, " +
		"custom roles and role assignments in the cluster's subscription (Owner, or Contributor with User Access " +
		"Administrator)", gives: "node removal"}

	aksRemoval = purpose{aim: "the cloud changes zoorikctl made cannot be looked for",
		allowed: "update the cluster and its agent pools and delete managed identities and role assignments in " +
			"the cluster's subscription", removal: true}

	eksProvisioner = purpose{aim: "Zoorik cannot run the machines", allowed: "create IAM roles, OIDC providers, " +
		"SQS queues, EventBridge rules and Fargate profiles, and update the cluster, its node groups and Auto " +
		"Scaling groups"}

	eksNodeDeletion = purpose{aim: "the cloud permission cannot be granted", allowed: "create IAM roles and EKS pod " +
		"identity associations in the cluster's account", gives: "node removal"}

	aksGuard = purpose{aim: "Guard cannot get its cloud access", allowed: "create managed identities and custom " +
		"roles in the cluster's subscription and role assignments on the cluster and its container registries " +
		"(Owner, or Contributor with User Access Administrator)", gives: "Guard's cloud access"}

	eksGuard = purpose{aim: "Guard cannot get its cloud access", allowed: "create IAM roles, their inline " +
		"policies and EKS pod identity associations in the cluster's account", gives: "Guard's cloud access"}

	aksGuardCheck = purpose{aim: "Guard's registry cannot be checked", allowed: "read the cluster, its container " +
		"registries and their role assignments"}

	eksGuardCheck = purpose{aim: "Guard's registry cannot be checked", allowed: "describe the cluster"}

	eksRemoval = purpose{aim: "the cloud changes zoorikctl made cannot be looked for",
		allowed: "update the cluster, its node groups and Auto Scaling groups and delete IAM roles and EKS pod " +
			"identity associations in the cluster's account", removal: true}
)

func (s Step) InPlace(ctx context.Context) (bool, error) {
	return waitWithin(ctx, stepSettleWait, func() (bool, error) { return s.Check(ctx) })
}

func (s Step) NotInPlaceMessage() string {
	if s.NotInPlace != "" {
		return s.NotInPlace
	}
	return "\"" + s.Title + "\" was applied but is not in place"
}

func AgentSubject() string {
	return kube.AgentUser
}

func (p *Plan) block(what, remedy string) {
	p.Blockers = append(p.Blockers, Blocker{What: what, Remedy: remedy})
}

func (p *Plan) blockTooling(what, remedy string) {
	p.Blockers = append(p.Blockers, Blocker{What: what, Remedy: remedy, Tooling: true})
}

func (p *Plan) note(text string) {
	p.Notes = append(p.Notes, text)
}

func (p Plan) ToolingBlocked() bool {
	for _, blocker := range p.Blockers {
		if !blocker.Tooling {
			return false
		}
	}
	return len(p.Blockers) > 0
}

func (p Plan) Pending() []Step {
	var pending []Step
	for _, step := range p.Steps {
		if !step.Done {
			pending = append(pending, step)
		}
	}
	return pending
}

func (p Plan) Settled() []Step {
	var settled []Step
	for _, step := range p.Steps {
		if step.Done {
			settled = append(settled, step)
		}
	}
	return settled
}

var legacyNodeRemovalRoles = []string{"Zoorik Node Removal v1", "Zoorik Node Removal v2"}

func boundedName(prefix, cluster string, limit int) string {
	name := prefix + cluster
	if len(name) <= limit {
		return name
	}
	sum := sha256.Sum256([]byte(cluster))
	suffix := "-" + hex.EncodeToString(sum[:])[:8]
	keep := limit - len(prefix) - len(suffix)
	if keep < 1 {
		keep = 1
	}
	return prefix + cluster[:keep] + suffix
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(value)))
	return hex.EncodeToString(sum[:])[:8]
}

func clusterTagValue(id string) string {
	if len(id) <= tagValueLimit {
		return id
	}
	sum := sha256.Sum256([]byte(strings.ToLower(id)))
	return hashedTagPrefix + hex.EncodeToString(sum[:])
}

func taggedFor(tag, id string) bool {
	return tag != "" && strings.EqualFold(tag, clusterTagValue(id))
}

func serverHost(server string) string {
	parsed, err := url.Parse(strings.TrimSpace(server))
	if err != nil || parsed.Hostname() == "" {
		return strings.ToLower(strings.TrimSpace(server))
	}
	return strings.ToLower(parsed.Hostname())
}

func again(removal bool) string {
	if removal {
		return "run this disconnect again"
	}
	return "run this again"
}

func wrongCluster(removal bool) string {
	if removal {
		return "zoorikctl looks only at the cloud objects of the cluster it is connected to. Nothing has been changed."
	}
	return "The cluster resource came from --cluster-resource-id or from the installed agent's configuration. Pass " +
		"--cluster-resource-id with the id of the cluster this context reaches, and run this again. Nothing has " +
		"been changed."
}

func waitFor(ctx context.Context, what func() (bool, error)) (bool, error) {
	return waitWithin(ctx, crdWait, what)
}

func waitWithin(ctx context.Context, limit time.Duration, what func() (bool, error)) (bool, error) {
	deadline := time.Now().Add(limit)
	for {
		done, err := what()
		if err != nil || done {
			return done, err
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(crdPoll):
		}
	}
}
