package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/setup"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type connectOptions struct {
	commonOptions
	ConnectToken         string
	APIRegion            string
	APIURL               string
	ClusterName          string
	ClusterResourceID    string
	ClusterResourceGiven bool
	CloudIdentity        string
	WebhookHostNetwork   bool
	Guard                bool
	GuardRegistry        string
	SnapshotStorage      string
	AuditWorkspace       string
	Verbose              bool
}

const agentWait = 3 * time.Minute

var (
	azureClientID = regexp.MustCompile(`^[0-9a-fA-F]{8}-([0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}$`)
	iamRoleARN    = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,512}$`)
	workspaceID   = regexp.MustCompile(`(?i)^/subscriptions/[^/]+/resourceGroups/[^/]+/providers/` +
		`Microsoft\.OperationalInsights/workspaces/[^/]+$`)
)

func parseConnect(args []string, out, errOut io.Writer) (*connectOptions, error) {
	options := &connectOptions{}
	set := flag.NewFlagSet("zoorikctl cluster connect", flag.ContinueOnError)
	targetFlags(set, &options.commonOptions)
	set.BoolVar(&options.DryRun, "dry-run", false, "print the plan and exit")
	set.StringVar(&options.ConnectToken, "connect-token", "", "connect token from the Connect dialog")
	set.StringVar(&options.APIRegion, "api-region", "us", "which control plane to ask")
	set.StringVar(&options.APIURL, "api-url", "", "control plane address, instead of --api-region")
	set.StringVar(&options.ClusterName, "cluster-name", "",
		"the name the console shows for this cluster, unless it is an AKS cluster whose node "+
			"resource group is the managed MC_ one, which shows its AKS name; defaults to the "+
			"kubeconfig's cluster name")
	set.StringVar(&options.ClusterResourceID, "cluster-resource-id", "",
		"the AKS managed cluster's ARM id or the EKS cluster's ARN; names the console's project "+
			"(resource group) and provider name when the node resource group cannot")
	set.StringVar(&options.CloudIdentity, "cloud-identity-client-id", "",
		"the Azure managed identity's client id, or the IAM role ARN for IRSA, that the agent "+
			"removes nodes with")
	set.BoolVar(&options.WebhookHostNetwork, "webhook-host-network", false,
		"move the pod webhook from port 9443 to port 10263 of the nodes' network")
	set.BoolVar(&options.Guard, "guard", false,
		"also let the agent's cloud identity push Guard's patched images to --guard-registry; needs Guard on in "+
			"the connect token")
	set.StringVar(&options.GuardRegistry, "guard-registry", "",
		"the registry picked for patched images in the console, one the cluster's nodes pull from: "+
			"<name>.azurecr.io[/path] or <account>.dkr.ecr.<region>.amazonaws.com[/path]")
	set.StringVar(&options.SnapshotStorage, "snapshot-storage", "",
		"the storage account (AKS) or S3 bucket (EKS) Guard keeps its containment snapshots in; made when it is "+
			"missing, and named from the cluster when this is left out")
	set.StringVar(&options.AuditWorkspace, "audit-workspace", "",
		"the resource id of the Log Analytics workspace Guard reads the AKS audit logs in, when the cluster sends "+
			"them to several")
	set.BoolVar(&options.Verbose, "verbose", false, "print everything connect reads and does")
	set.BoolVar(&options.Verbose, "v", false, "the same as --verbose")
	if parsed, err := parseCommon(set, args, out, errOut, &options.commonOptions); !parsed {
		return nil, err
	}
	if strings.TrimSpace(options.ConnectToken) == "" {
		return nil, usageError(set.Name(), "--connect-token is required. It is the zoorik_v1_ connect token in "+
			"the Connect dialog's command, and it is the only credential this install needs.")
	}
	options.CloudIdentity = strings.TrimSpace(options.CloudIdentity)
	if options.CloudIdentity != "" && cloudIdentityAnnotation(options.CloudIdentity) == "" {
		return nil, usageError(set.Name(), fmt.Sprintf("--cloud-identity-client-id=%q is neither an Azure "+
			"managed identity's client id (a GUID) nor an IAM role ARN "+
			"(arn:aws:iam::<account>:role/<name>).", options.CloudIdentity))
	}
	if options.Guard {
		options.GuardRegistry = strings.Trim(strings.ToLower(strings.TrimSpace(options.GuardRegistry)), "/")
		if cloud.GuardRegistryCloud(options.GuardRegistry) == "" {
			return nil, usageError(set.Name(), fmt.Sprintf("--guard needs --guard-registry, the registry Guard "+
				"pushes patched images to: an Azure container registry (<name>.azurecr.io[/path]) or an ECR "+
				"registry (<account>.dkr.ecr.<region>.amazonaws.com[/path]); got %q.", options.GuardRegistry))
		}
	}
	options.SnapshotStorage = strings.TrimSpace(options.SnapshotStorage)
	if options.SnapshotStorage != "" && !cloud.ValidSnapshotStorage(options.SnapshotStorage) {
		return nil, usageError(set.Name(), fmt.Sprintf("--snapshot-storage=%q is neither an Azure storage account "+
			"name (3 to 24 lowercase letters and digits) nor an S3 bucket name without dots (3 to 63 lowercase "+
			"letters, digits and hyphens).", options.SnapshotStorage))
	}
	options.AuditWorkspace = strings.TrimSpace(options.AuditWorkspace)
	if options.AuditWorkspace != "" && !workspaceID.MatchString(options.AuditWorkspace) {
		return nil, usageError(set.Name(), fmt.Sprintf("--audit-workspace=%q is not a Log Analytics workspace's "+
			"resource id (/subscriptions/<subscription>/resourceGroups/<resource-group>/providers/"+
			"Microsoft.OperationalInsights/workspaces/<name>).", options.AuditWorkspace))
	}
	options.ClusterResourceID = strings.TrimSpace(options.ClusterResourceID)
	options.ClusterResourceGiven = options.ClusterResourceID != ""
	if options.ClusterResourceGiven {
		if _, ok := kube.ParseClusterResource(options.ClusterResourceID); !ok {
			return nil, usageError(set.Name(), fmt.Sprintf("--cluster-resource-id=%q is neither an AKS managed "+
				"cluster's ARM id (/subscriptions/<subscription>/resourceGroups/<resource-group>/"+
				"providers/Microsoft.ContainerService/managedClusters/<name>) nor an EKS cluster's ARN "+
				"(arn:aws:eks:<region>:<account>:cluster/<name>).", options.ClusterResourceID))
		}
	}
	return options, nil
}

func runConnect(ctx context.Context, args []string, s *session) error {
	options, err := parseConnect(args, s.streams.Out, s.streams.Err)
	if err != nil || options == nil {
		return err
	}
	notice := newerNotice(ctx)

	out := s.out
	quiet := !options.Verbose && !options.DryRun
	out.SetQuiet(quiet)
	s.errs.SetQuiet(quiet)
	out.Banner("Zoorik Onboarding")
	notice(out)

	baseURL, err := api.ResolveBaseURL(options.APIRegion, options.APIURL)
	if err != nil {
		return err
	}
	target, err := kube.Load(options.Kubeconfig, options.KubeContext)
	if err != nil {
		return err
	}
	warnings := &kubeWarnings{out: out, seen: map[string]bool{}}
	target.OnWarning = warnings.add

	out.Section("Configuration")
	out.Field("Kube context", target.ContextName)
	out.Field("Cluster", text.OrNone(clusterNameFor(options, target)))
	out.Extra(func() {
		out.Field("Zoorik Region", regionLabel(options))
		out.Field("Control plane", baseURL)
		if strings.TrimSpace(options.ClusterName) != "" && target.ClusterName != "" &&
			strings.TrimSpace(options.ClusterName) != target.ClusterName {
			out.Field("Kubeconfig cluster", target.ClusterName)
		}
		if options.ClusterResourceID != "" {
			out.Field("Cluster resource", options.ClusterResourceID)
		}
		if options.CloudIdentity != "" {
			out.Field("Cloud identity", options.CloudIdentity)
		}
		out.Field("API server", target.ServerURL)
		out.Field("User", text.OrNone(target.UserName))
		out.Field("Kubeconfig", text.OrNone(target.Origin))
	})

	out.Section("API Verification")
	spinner := out.Spin("Verifying the connect token...")
	client := api.New(baseURL, options.ConnectToken)
	install, err := client.FetchAgentSetup(ctx)
	if err != nil {
		spinner.Fail("Connect token could not be verified")
		return err
	}
	spinner.Success("Connect token verified")
	out.Extra(func() {
		out.Field("Organization ID", text.OrText(install.OrganizationID,
			"none yet; one is created when the agent registers"))
		out.Field("Agent image", install.ImageRef)
	})

	docs, err := setup.Split(install.Setup)
	if err != nil {
		return err
	}
	if name := clusterNameFor(options, target); name != "" {
		setAgentConfig(docs, kube.AgentClusterNameKey, name)
	}
	if registry := kube.AgentRegistry(install.ImageRef); registry != "" {
		setReleaseParam(docs, kube.AgentRegistryKey, registry)
	} else {
		out.Warn("The agent image is not in a <registry>/coral/agent repository, so the agent " +
			"cannot move itself to a new release")
	}
	if registry := kube.NodeRegistry(docs); registry != "" {
		setReleaseParam(docs, kube.NodeRegistryKey, registry)
	}
	liveMigration := kube.SetupHasLiveMigration(docs)
	out.Extra(func() { out.Field("Live migration", liveMigrationLabel(liveMigration)) })
	if options.ClusterResourceID != "" {
		setAgentConfig(docs, kube.AgentClusterResourceIDKey, options.ClusterResourceID)
	}
	if options.CloudIdentity != "" {
		bindCloudIdentity(docs, options.CloudIdentity)
	}
	var hostNetwork []string
	if options.WebhookHostNetwork {
		if hostNetwork, err = kube.RenderWebhookHostNetwork(docs); err != nil {
			return err
		}
	}

	out.Section("Cluster Access")
	connecting := "Connecting to " + target.ServerURL + "..."
	if target.UsesCredentialPlugin() {
		spinner = out.Pending(connecting)
		out.Detail("Your kubeconfig signs in through a credential plugin; answer any sign-in prompt " +
			"it shows.")
	} else {
		spinner = out.Spin(connecting)
	}
	if err := target.Connect(); err != nil {
		spinner.Fail("Cluster could not be reached")
		return err
	}
	spinner.Success("Cluster access verified.")

	spinner = out.Spin("Identifying the cluster...")
	identity, err := kube.Identify(ctx, target)
	if err != nil {
		spinner.Fail("Cluster could not be identified")
		return err
	}
	spinner.Success("Cluster identified: " + strings.Join(nonEmpty(providerName(identity.Cloud), identity.Region), ", "))
	if err := requirePinMatches(options.ClusterResourceID, identity); err != nil {
		return err
	}
	out.Extra(func() { out.Detail(upperFirst(identity.Evidence) + ".") })
	warnings.flush()

	out.Section("Preflight Checks")
	out.Success(nodeCount(identity))
	occupant, err := readOccupant(ctx, target)
	if err != nil {
		return err
	}
	if err := adaptToPlatform(ctx, out, target, docs, install.Guard, occupant.Chart(), options); err != nil {
		return err
	}
	dropped := ""
	if occupant.Present {
		out.Info("Zoorik agent already here" + occupantSuffix(occupant) + ": it is updated in place, and nothing is removed")
		if kept := keptClusterResource(options, occupant); kept != "" {
			if reason := unkeptReason(kept, identity); reason != "" {
				out.Warn("The existing install's cluster resource " + reason)
				if !occupant.Chart() {
					dropped = kept
				}
			} else {
				setAgentConfig(docs, kube.AgentClusterResourceIDKey, kept)
				options.ClusterResourceID = kept
				out.Extra(func() { out.Detail("Cluster resource kept from the existing install: " + kept + ".") })
			}
		}
	} else {
		out.Success("No existing Zoorik agent found")
	}
	docs, guardOn, err := chartSetup(ctx, out, target, occupant, docs, install.Guard)
	if err != nil {
		return err
	}
	if guardOn && !occupant.Chart() {
		openRegistryPorts(ctx, out, target, docs)
	}
	threatsOn := kube.SetupHasThreats(docs)
	containmentOn := kube.SetupHasContainment(docs)
	if err := containmentStays(ctx, target, containmentOn); err != nil {
		return err
	}
	if err := guardFlag(out, options, occupant, guardOn); err != nil {
		return err
	}
	if err := checkGuardRegistry(ctx, out, target, identity, options); err != nil {
		return err
	}
	summary := setup.Summarize(docs)
	out.Extra(func() {
		printPlan(out, target, summary, options.DryRun)
		printWebhookPlan(out, summary, hostNetwork)
		printLiveMigrationPlan(out, liveMigration)
	})
	if out.Quiet() {
		printShortPlan(out, target, summary, liveMigration)
	}
	var guard *guardGrant
	var containment *containmentGrant
	var audit *auditGrant
	manager, err := askNodeManager(ctx, s, target, identity, occupant, options, install.NodeOptimization)
	defer func() {
		printLeftovers(out, slices.Concat(manager.leftovers(), guard.leftovers(), containment.leftovers(),
			audit.leftovers()))
	}()
	if err != nil {
		return err
	}
	if guard, err = askGuard(ctx, s, target, identity, occupant, options, manager, guardOn, threatsOn); err != nil {
		return err
	}
	containment, err = askContainment(ctx, s, target, identity, occupant, options, manager, guard, containmentOn)
	if err != nil {
		return err
	}
	docs = containment.setup(docs, occupant)
	if audit, err = askAudit(ctx, s, target, identity, occupant, options, manager, guard, threatsOn); err != nil {
		return err
	}
	docs = audit.setup(docs)
	summary = setup.Summarize(docs)
	binding := manager.binding
	if binding == nil {
		binding = guard.binding
	}
	if binding == nil {
		binding = containment.binding
	}
	if binding == nil {
		binding = audit.binding
	}
	if !manager.grantKept {
		docs = kube.WithoutGrant(docs, kube.NodeManagerGrant)
		summary = setup.Summarize(docs)
	}
	switch {
	case occupant.Chart():
	case binding != nil && binding.Annotate:
		bindCloudIdentity(docs, binding.Identity)
		options.CloudIdentity = binding.Identity
	case binding == nil && occupant.Present:
		if kept := keptCloudIdentity(options, occupant); kept != "" {
			bindCloudIdentity(docs, kept)
			options.CloudIdentity = kept
			out.Extra(func() { out.Detail("Cloud identity kept from the existing install: " + kept + ".") })
		}
	}
	if cluster := manager.cluster(); cluster != "" && !options.ClusterResourceGiven &&
		!strings.EqualFold(options.ClusterResourceID, cluster) {
		if !occupant.Chart() {
			setAgentConfig(docs, kube.AgentClusterResourceIDKey, cluster)
			matched := ", the cluster your " + providerName(identity.Cloud) + " sign-in matched."
			out.Extra(func() {
				if options.ClusterResourceID != "" {
					out.Detail("Cluster resource " + options.ClusterResourceID + " replaced by " + cluster + matched)
				} else {
					out.Detail("Cluster resource set to " + cluster + matched)
				}
			})
		}
		options.ClusterResourceID = cluster
	}
	unbound := occupant.Chart() && chartValues(out, occupant, options, binding)
	if options.DryRun {
		warnings.flush()
		rendered, err := setup.Join(docs)
		if err != nil {
			return err
		}
		out.Section("Dry Run")
		out.Info("Nothing was changed on your cluster or in your cloud. The agent setup follows, adapted to " +
			"this cluster.")
		out.Detail("After applying, a connect deletes every ClusterRole, ClusterRoleBinding, Role and " +
			"RoleBinding labelled " + kube.PartOfSelector() + " that this setup does not contain and the agent's " +
			"chart does not own, then every such ValidatingAdmissionPolicy and binding, and every such Service, " +
			"ConfigMap, DaemonSet and CustomResourceDefinition. `" + kube.ListGrantsCommand(target) + "`, `" +
			kube.ListPoliciesCommand(target) + "` and `" + kube.ListObjectsCommand(target) +
			"` list the ones on your cluster now.")
		out.Blank()
		out.Raw(strings.TrimRight(rendered, "\n"))
		return nil
	}
	if binding != nil && !binding.Annotate && occupant.CloudIdentityClientID != "" && !occupant.Chart() {
		if err := kube.RemoveCloudIdentityAnnotations(ctx, target); err != nil {
			return refusal.Wrap(refusal.CodeApply, err,
				"The existing install's cloud identity could not be removed from its service account.",
				"Nothing has been applied. Run this again.")
		}
		out.Detail("Cloud identity removed from the existing install: " + occupant.CloudIdentityClientID + ".")
	}
	if containment.off {
		if err := kube.RemoveAgentConfigKey(ctx, target, kube.AgentSnapshotStorageKey); err != nil {
			return refusal.Wrap(refusal.CodeApply, err,
				"The existing install's snapshot storage could not be removed from its configuration.",
				"Nothing has been applied. Run this again.")
		}
	}
	if err := audit.remove(ctx, target, occupant); err != nil {
		return err
	}
	if dropped != "" {
		if err := kube.RemoveAgentConfigKey(ctx, target, kube.AgentClusterResourceIDKey); err != nil {
			return refusal.Wrap(refusal.CodeApply, err,
				"The existing install's cluster resource could not be removed.",
				"Nothing has been applied. Run this again.")
		}
		out.Detail("Cluster resource removed from the existing install: " + dropped +
			". Pass --cluster-resource-id with this cluster's own id to set one.")
	}
	warnings.flush()

	if err := installSetup(ctx, out, target, docs, occupant.Chart(), threatsOn, dropped); err != nil {
		warnings.flush()
		return err
	}
	if err := manager.record(ctx, target); err != nil {
		return err
	}
	if cleared, err := kube.ClearLeaving(ctx, target); err != nil {
		out.Warn("The leaving mark an earlier disconnect left could not be removed, so Hibernation stays off")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + kube.ClearLeavingCommand(target) +
			"` removes it.")
	} else if cleared {
		out.Detail("Removed the leaving mark an earlier disconnect left, so Hibernation can run again.")
	}
	pruned := pruneStaleGrants(ctx, out, target, docs, occupant.Chart())
	pruneStaleObjects(ctx, out, target, docs, occupant.Chart())
	if !guardOn && pruned {
		removeLeftBehind(ctx, out, target, occupant.Chart(), "Guard", kube.GuardNamespace,
			"; the patched images stay in your registry")
	}
	if !liveMigration {
		if pruned {
			removeStaleLiveMigration(ctx, out, target, occupant.Chart())
		} else {
			out.Warn("The live-migration daemon from an earlier install was left in place")
			out.Detail("Its admission policies could not all be removed first, and removing its " +
				"namespace before them would stop pods being created in it. Run this command again.")
		}
	}
	warnings.flush()
	manager.provision(ctx, out)

	out.Section("Wait For Cluster")
	spinner = out.Spin("Waiting for the agent to start...")
	waitCtx, cancel := context.WithTimeout(ctx, agentWait+30*time.Second)
	defer cancel()
	if err := kube.WaitForAgent(waitCtx, target, agentWait, spinner.Note); err != nil {
		spinner.Fail("The agent did not start")
		return err
	}
	spinner.Success("Agent is running")
	restartedAt := ""
	if binding != nil && !occupant.Chart() {
		if restartedAt, err = ensureCredentialsInjected(ctx, out, target, *binding, false, agentWait,
			clusterCommand(grantVerb, target, options.Kubeconfig, options.ClusterResourceID)); err != nil {
			return err
		}
	}
	if err := guard.removeStalePush(ctx, out, target, restartedAt); err != nil {
		return err
	}

	if kube.SetupHasWebhook(docs) {
		if err := waitForWebhook(ctx, out, target, options); err != nil {
			return err
		}
	}

	spinner = out.Spin("Waiting for the agent to register...")
	status, err := waitForRedemption(ctx, target, client.FetchConnectTokenStatus, install.ExpiresAt,
		agentWait, redemptionPollInterval, spinner.Note)
	if err != nil {
		switch {
		case errors.Is(err, api.ErrStatusRefused), errors.Is(err, errRegistrationUnconfirmed):
			spinner.Warn("Registration could not be confirmed")
		case errors.Is(err, errConnectTokenExpired):
			spinner.Fail("The agent did not register")
		default:
			spinner.Fail("The agent has not registered yet")
		}
		return err
	}
	spinner.Success("Cluster registered: " + status.ClusterID)
	out.Success("Cluster is ready in the Zoorik console")
	manager.finish(ctx, out, target, install.ExpiresAt)
	warnings.flush()

	printComplete(out, options, target, summary, status,
		manager.unfinished || guard.unfinished || containment.unfinished || audit.unfinished || unbound)
	return nil
}

func (m *nodeManager) cluster() string {
	for _, plan := range []cloud.Plan{m.plan, m.grant.Plan} {
		if plan.Matched {
			return plan.Cluster
		}
	}
	return ""
}

func installSetup(ctx context.Context, out *ui.Printer, target *kube.Target, docs []setup.Document, chart,
	threatsOn bool, dropped string) error {
	out.Section("Install Zoorik Agent")
	if !threatsOn {
		removeLeftBehind(ctx, out, target, chart, "Threats", kube.ThreatSensorNamespace, "")
	}
	total := len(docs)
	spinner := out.Spin(fmt.Sprintf("Installing the Zoorik agent (0/%d)...", total))
	results, err := kube.Apply(ctx, target, docs, func(result kube.Result, done int) {
		spinner.Note(fmt.Sprintf("%-10s %s", verb(result.Created), result.Object))
		spinner.Tick(fmt.Sprintf("Installing the Zoorik agent (%d/%d)...", done, total))
	})
	if err != nil {
		spinner.Fail(fmt.Sprintf("Agent install stopped after %d of %d object(s)", len(results), total))
		if dropped != "" {
			out.Item("removed " + kube.AgentClusterResourceIDKey + " from " + kube.AgentNamespace +
				"/" + kube.AgentConfigMap + " before the install stopped")
		}
		for _, result := range results {
			out.Item(verb(result.Created) + " " + result.Object.String())
		}
		return err
	}
	created := createdCount(results)
	spinner.Success(fmt.Sprintf("Installed the Zoorik agent: %d object(s), %d created, %d updated",
		len(results), created, len(results)-created))
	return nil
}

func pruneStaleGrants(ctx context.Context, out *ui.Printer, target *kube.Target,
	installed []setup.Document, chart bool) bool {
	stale, err := kube.StaleGrants(ctx, target, installed, chart)
	if err != nil {
		out.Warn("Grants from an earlier install could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + kube.ListGrantsCommand(target) +
			"` lists them; delete any this setup does not contain.")
		return false
	}
	if !removeStale(ctx, out, target, stale, "grant(s)") {
		return false
	}
	policies, err := kube.StaleAdmissionPolicies(ctx, target, installed, chart)
	if err != nil {
		out.Warn("Admission policies from an earlier install could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + kube.ListPoliciesCommand(target) +
			"` lists them; delete any this setup does not contain.")
		return false
	}
	return removeStale(ctx, out, target, policies, "admission policy object(s)")
}

func pruneStaleObjects(ctx context.Context, out *ui.Printer, target *kube.Target,
	installed []setup.Document, chart bool) {
	stale, err := kube.StaleObjects(ctx, target, installed, chart)
	if err != nil {
		out.Warn("Objects from an earlier install could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + kube.ListObjectsCommand(target) +
			"` lists them; delete any this setup does not contain.")
		return
	}
	removeStale(ctx, out, target, stale, "object(s)")
}

func removeStale(ctx context.Context, out *ui.Printer, target *kube.Target, stale []setup.Object,
	noun string) bool {
	if len(stale) == 0 {
		return true
	}
	removed, err := kube.DeleteStale(ctx, target, stale, func(grant setup.Object) {
		out.Extra(func() { out.Item("deleted " + grant.String()) })
	})
	if err != nil {
		out.Warn(fmt.Sprintf("%d %s from an earlier install could not be removed", len(stale)-len(removed),
			noun))
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". The agent does not need them; remove them with:")
		for _, grant := range stale[len(removed):] {
			out.Dim(kube.DeleteGrantCommand(target, grant))
		}
		return false
	}
	out.Success(fmt.Sprintf("Removed %d %s from an earlier install that this setup no longer contains",
		len(removed), noun))
	return true
}

type kubeWarnings struct {
	out     *ui.Printer
	mu      sync.Mutex
	seen    map[string]bool
	pending []string
}

func (w *kubeWarnings) add(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[message] {
		return
	}
	w.seen[message] = true
	w.pending = append(w.pending, message)
	w.out.Log("  ! Kubernetes warning: " + message)
}

func (w *kubeWarnings) flush() {
	w.mu.Lock()
	pending := w.pending
	w.pending = nil
	w.mu.Unlock()
	for _, message := range pending {
		w.out.Warn("Kubernetes: " + message)
	}
}

const redemptionPollInterval = 5 * time.Second

var (
	errConnectTokenExpired = errors.New("the connect token expired before the agent registered")

	errRegistrationUnconfirmed = errors.New("the agent's registration could not be confirmed")
)

func waitForRedemption(ctx context.Context, target *kube.Target,
	fetch func(context.Context) (*api.ConnectTokenStatus, error), expiresAt string,
	timeout, every time.Duration, progress func(string)) (*api.ConnectTokenStatus, error) {
	deadline := time.Now().Add(timeout)
	var lastPhase string
	var lastErr error
	for {
		status, err := fetch(ctx)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(err, api.ErrStatusRefused):
			return nil, statusRefused(err, target, expiresAt, lastPhase)
		case err != nil:
			lastErr = err
		case status.Phase == "REDEEMED":
			return status, nil
		case status.Phase == "EXPIRED":
			return nil, refusal.New(refusal.CodeCredential,
				"The connect token expired before the agent registered.",
				"Open the Connect dialog again for a new command and run it; the install already "+
					"on the cluster is re-enrolled under the new connect token, nothing is removed.").
				WithKind(errConnectTokenExpired)
		default:
			lastErr = nil
			expiresAt = text.OrText(status.ExpiresAt, expiresAt)
			if status.Phase != lastPhase {
				lastPhase = status.Phase
				progress("connect token " + strings.ToLower(status.Phase) + "; the agent has not registered yet")
			}
		}
		if time.Now().After(deadline) {
			return nil, registrationTimedOut(target, timeout, lastPhase, lastErr)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
}

func statusRefused(err error, target *kube.Target, expiresAt, lastPhase string) error {
	var refused *refusal.Refusal
	if !errors.As(err, &refused) {
		return err
	}
	next := refused.Next
	var lines []string
	if expiry, passed := expiredAt(expiresAt); passed {
		lines = append(lines, "The connect token expired at "+expiry+"; the control plane answers "+
			"for it only until then.", "Last phase seen: "+text.OrNone(lastPhase))
		next = "The agent is installed and running. Look for this cluster under Clusters in the " +
			"console. If it is not listed within a few minutes, the agent did not register before " +
			"the connect token expired and cannot register with it now: open the Connect dialog for a " +
			"new command and run it; the install already on the cluster is re-enrolled under the " +
			"new connect token, nothing is removed."
	}
	lines = append(lines, "Agent log: "+enrolmentLog(target))
	return refusal.New(refused.Code, refused.What, next).WithKind(refused.Kind).
		WithDetail(lines...).WithDetail(refused.Detail...)
}

func expiredAt(expiresAt string) (string, bool) {
	expiry, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil || time.Now().Before(expiry) {
		return "", false
	}
	return expiry.UTC().Format(time.RFC3339), true
}

func registrationTimedOut(target *kube.Target, timeout time.Duration, lastPhase string,
	lastErr error) error {
	if lastErr == nil {
		return refusal.New(refusal.CodeAgentNotReady,
			fmt.Sprintf("The agent is running but has not registered within %s.", timeout),
			"Nothing needs to be re-applied. The agent retries once a minute; what the control "+
				"plane answered is in its log: `"+enrolmentLog(target)+"`.").
			WithDetail("Last phase seen: " + text.OrNone(lastPhase))
	}
	lines := []string{"Last phase seen: " + text.OrNone(lastPhase), "Last status check: " + lastErr.Error()}
	var failed *refusal.Refusal
	if errors.As(lastErr, &failed) {
		if failed.Cause != nil {
			lines = append(lines, "Reason: "+text.OneLine(failed.Cause.Error()))
		}
		lines = append(lines, failed.Detail...)
	}
	return refusal.New(refusal.CodeAgentNotReady,
		fmt.Sprintf("The agent is running, but zoorikctl could not confirm within %s that it "+
			"registered.", timeout),
		"Nothing needs to be re-applied. Look for this cluster under Clusters in the console; if it "+
			"is not listed within a few minutes, what the control plane answered the agent is in its "+
			"log: `"+enrolmentLog(target)+"`.").
		WithKind(errRegistrationUnconfirmed).WithDetail(lines...)
}

func enrolmentLog(target *kube.Target) string {
	return target.Kubectl("-n "+kube.AgentNamespace+" logs deploy/"+kube.AgentWorkload) +
		" | grep -i enrol"
}

func liveMigrationLabel(carried bool) string {
	if carried {
		return "on: installs " + kube.LiveMigrationWorkload + " on each node"
	}
	return "off"
}

func printLiveMigrationPlan(out *ui.Printer, carried bool) {
	if !carried {
		return
	}
	out.Warn("Adds the live-migration daemon: DaemonSet " + kube.LiveMigrationNamespace + "/" +
		kube.LiveMigrationWorkload + ", a privileged pod on each Linux node (not on Fargate, EKS Auto Mode or " +
		"virtual nodes)")
	out.Detail("On each node it places two files, each replaced atomically: a static CRIU that Zoorik builds from " +
		"pinned upstream source and that needs no host libraries, at /usr/local/bin/criu (replaced only when " +
		"its sha256 differs from the digest the daemon's image carries), and Zoorik's runc wrapper, at " +
		"/usr/local/bin/zoorik-runc. It records the node's own runc at /etc/zoorik/runc-real, rewrites " +
		"containerd's /etc/containerd/config.toml with a second runtime, zoorik-runc, added (the file's " +
		"comments are not kept), and restarts containerd to load it. Where containerd does not come back with " +
		"that runtime, the daemon writes the earlier file back (with an earlier Zoorik release's switch of " +
		"containerd's own runtime undone) and restarts containerd again, and tries once more each time the " +
		"daemon restarts. containerd's own runtime is left as it is, or put back to the node's own runc where " +
		"an earlier Zoorik release pointed it at the wrapper. It removes /etc/criu/runc.conf where that file " +
		"holds only tcp-established or tcp-close. It installs no packages and changes no node pool settings. " +
		"The daemon runs AppArmor- and seccomp-unconfined so it can read the host's runtime processes, and it " +
		"can freeze, checkpoint, hold the network of and restore containers there. A node is used only after " +
		"it proves itself: the CRIU at /usr/local/bin/criu hashes to the digest the daemon's image carries, " +
		"and a short-lived Zoorik canary process in the " +
		kube.LiveMigrationNamespace + " namespace is checkpointed from one pod and restored into a second " +
		"through the zoorik-runc runtime, at daemon start and again when the node's CRIU, Zoorik's runc " +
		"wrapper, containerd version or OS image changes. Those pods run the canary program of the daemon's " +
		"own image as a non-root process with no privilege, no host access and no volume, and open no " +
		"connection; a deny-all NetworkPolicy isolates them where the cluster enforces NetworkPolicy. They " +
		"are deleted with their checkpoint when the proof ends, and a failed proof is retried after about 1 " +
		"to 36 minutes, never in a loop. A node whose canary checkpoints but does not restore is a " +
		"live-migration source only: no pod moves onto it. Any other node whose proof fails, one whose " +
		"containerd does not load the zoorik-runc runtime included, stays a normal node that never migrates " +
		"and names its reason. A checkpoint holds the pod's whole memory, the files its containers wrote and " +
		"its emptyDir volumes, memory-backed ones included, and so any secrets in them: it is written to disk " +
		"under /var/lib/zoorik/checkpoints on the two nodes of a move, sent between them over mutual TLS, and " +
		"restored on the target from those files by the zoorik-runc runtime. Every copy is removed when the " +
		"move ends, whether it succeeds or fails, and the daemon removes any it finds orphaned when it " +
		"starts. Clients of a moved pod see a pause, longer when the target machine must first pull the app's " +
		"images, and reconnect. It moves a pod only when Zoorik moves it off its node and a warm handover did " +
		"not. Disconnect removes the daemon, its namespace and its node annotations. RuntimeClass zoorik-runc " +
		"stays in the cluster (a Helm uninstall of the agent deletes it), and the zoorik-runc runtime in " +
		"containerd's configuration, /usr/local/bin/zoorik-runc, /etc/zoorik/runc-real, the criu binary, " +
		"/etc/criu and the /var/lib/zoorik/checkpoints directory stay on the nodes, with any checkpoint a " +
		"move the disconnect cut off left there. Pods a move restored keep running on the zoorik-runc runtime " +
		"until they are replaced, so remove these only after those pods are gone.")
}

func removeStaleLiveMigration(ctx context.Context, out *ui.Printer, target *kube.Target, chart bool) {
	if removed, err := kube.RemoveLiveMigrationCA(ctx, target, chart); err != nil {
		out.Warn("The live-migration CA from an earlier install could not be removed")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". This setup does not contain it; remove it with `" +
			target.Kubectl("-n "+kube.AgentNamespace+" delete secret "+kube.LiveMigrationCASecret) + "`.")
	} else if removed {
		out.Extra(func() { out.Item("deleted Secret " + kube.AgentNamespace + "/" + kube.LiveMigrationCASecret) })
	}
	installed, err := kube.LeftBehind(ctx, target, kube.LiveMigrationNamespace, chart)
	if err != nil {
		out.Warn("Whether an earlier install's live-migration daemon is still here could not be checked")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". `" + target.Kubectl("get namespace "+
			kube.LiveMigrationNamespace) + "` shows it; this setup does not contain it.")
		return
	}
	if !installed {
		return
	}
	detail, err := kube.RemoveNamespace(ctx, target, kube.LiveMigrationNamespace)
	if err != nil {
		out.Warn("The live-migration daemon from an earlier install could not be removed")
		out.Detail("Reason: " + text.OneLine(err.Error()) + ". This setup does not contain it; remove it with `" +
			target.Kubectl("delete namespace "+kube.LiveMigrationNamespace) + "`.")
		return
	}
	out.Success("Removed the live-migration daemon from an earlier install (namespace " +
		kube.LiveMigrationNamespace + " " + detail + "), as this setup does not contain it")
}

func occupantSuffix(occupant kube.Occupant) string {
	if occupant.ClusterName != "" {
		return " for " + occupant.ClusterName
	}
	return ""
}

func verb(created bool) string {
	if created {
		return "created"
	}
	return "configured"
}

func printPlan(out *ui.Printer, target *kube.Target, summary setup.Summary, dryRun bool) {
	out.Section("Agent Setup")
	scope := "no cluster-scoped objects"
	if clusterScoped := len(summary.ClusterScoped); clusterScoped > 0 {
		scope = fmt.Sprintf("%d cluster-scoped; needs cluster-admin", clusterScoped)
	}
	out.Info(fmt.Sprintf("Installs %d object(s) into %s (%s)", len(summary.Objects),
		target.ContextName, scope))
	for _, image := range summary.Images {
		out.Info("Pulls " + image)
	}
	out.Info("Follows each Zoorik release on its own: admission policies " + kube.ReleasePolicy + " and " +
		kube.ReleaseImagesPolicy + " let the agent move only its own images, CRDs and roles, never widen a permission")
	for _, replicas := range summary.Replicas {
		out.Log("  " + replicas)
	}
	for _, object := range summary.Objects {
		if dryRun {
			out.Item(object.String())
		} else {
			out.Log("    " + object.String())
		}
	}
	if !dryRun {
		out.Detail("Run again with --dry-run to print the agent setup itself and the cloud plan, without " +
			"changing anything.")
	}
}

// printShortPlan says in one or two lines what connect installs; --verbose and --dry-run print the full plan.
func printShortPlan(out *ui.Printer, target *kube.Target, summary setup.Summary, liveMigration bool) {
	out.Section("Agent Setup")
	adds := "the agent and its pod webhook"
	if liveMigration {
		adds = "the agent, its pod webhook and the live-migration daemon, a privileged pod that adds the runtime " +
			"zoorik-runc to each Linux node's containerd and restarts containerd (--verbose prints the details)"
	}
	out.Info(fmt.Sprintf("Installs %s into %s: %d objects, needs cluster-admin", adds, target.ContextName,
		len(summary.Objects)))
	out.Detail("--dry-run prints every object and command without changing anything.")
}

func nonEmpty(values ...string) []string {
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			kept = append(kept, value)
		}
	}
	return kept
}

// printLeftovers tells the cloud admin, as the connect ends, which old Zoorik access a delete lock kept in place or
// Azure refused to remove, and the exact command that removes it.
func printLeftovers(out *ui.Printer, leftovers []cloud.Leftover) {
	if len(leftovers) == 0 {
		return
	}
	locks := []string{}
	refused := false
	for _, item := range leftovers {
		switch {
		case item.Lock == "":
			refused = true
		case !containsString(locks, item.Lock):
			locks = append(locks, item.Lock)
		}
	}
	why, ask := "Azure refused to remove Zoorik's old access", "Ask an admin who may delete role assignments to run:"
	if len(locks) > 0 {
		why = "A delete lock on " + strings.Join(locks, " and ") + " kept zoorikctl from removing Zoorik's old access"
		if refused {
			why += ", and Azure refused to remove the rest"
		}
		ask = "Ask an admin who may lift the lock to run:"
	}
	lines := []ui.BoxLine{
		{Text: why + ". Zoorik works as it is and does not need it. Remove it once, to keep the access tidy:",
			Indent: 2},
		{},
	}
	for _, item := range leftovers {
		what := item.What
		if item.Lock == "" {
			what += ": " + item.Refused
		}
		lines = append(lines, ui.BoxLine{Text: what, Indent: 2, Bullet: true})
	}
	lines = append(lines, ui.BoxLine{}, ui.BoxLine{Text: ask, Indent: 2})
	for _, item := range leftovers {
		lines = append(lines, ui.BoxLine{Text: item.Command, Indent: 4, Command: true})
	}
	if len(locks) > 0 {
		lines = append(lines, ui.BoxLine{}, ui.BoxLine{Text: "Lift the lock just for this, and put it back after.",
			Indent: 2})
	}
	out.WarnBox("For your cloud admin: remove Zoorik's old access", lines)
}

func containsString(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

func printComplete(out *ui.Printer, options *connectOptions, target *kube.Target,
	summary setup.Summary, status *api.ConnectTokenStatus, unfinished bool) {
	lines := []ui.BoxLine{
		{Text: "Cluster: " + text.OrNone(clusterNameFor(options, target)), Indent: 2},
		{Text: "Cluster ID: " + status.ClusterID, Indent: 2},
	}
	if !out.Quiet() {
		if options.ClusterResourceID != "" {
			lines = append(lines, ui.BoxLine{Text: "Cluster resource: " + options.ClusterResourceID,
				Indent: 2})
		}
		lines = append(lines, []ui.BoxLine{
			{Text: "Organization ID: " + status.OrganizationID, Indent: 2},
			{Text: "Region: " + regionLabel(options), Indent: 2},
		}...)
	}
	if console := api.ConsoleURL(options.APIRegion, options.APIURL); console != "" {
		lines = append(lines, ui.BoxLine{Text: "Console: " + console + "/clusters/" + status.ClusterID,
			Indent: 2})
	}
	if !out.Quiet() {
		lines = append(lines, resourceLines(summary)...)
	}
	if unfinished {
		out.WarnBox("Zoorik is connected, but the cloud setup is not finished", lines)
		return
	}
	out.SuccessBox("Zoorik setup complete!", lines)
}

func resourceLines(summary setup.Summary) []ui.BoxLine {
	lines := []ui.BoxLine{{}, {Text: "Kubernetes resources applied:", Indent: 2}}
	for _, namespace := range summary.Namespaces {
		lines = append(lines, ui.BoxLine{Text: "Namespace: " + namespace, Indent: 4, Bullet: true})
	}
	for _, object := range summary.Objects {
		switch object.Kind {
		case "Deployment", "DaemonSet":
			lines = append(lines, ui.BoxLine{Text: object.Kind + ": " + object.Name, Indent: 4,
				Bullet: true})
		}
	}
	lines = append(lines, ui.BoxLine{Text: fmt.Sprintf("%d object(s) in total", len(summary.Objects)),
		Indent: 4, Bullet: true})
	return lines
}

func regionLabel(options *connectOptions) string {
	if strings.TrimSpace(options.APIURL) != "" {
		return "custom (--api-url)"
	}
	return options.APIRegion
}

func providerName(cloud string) string {
	switch cloud {
	case kube.CloudAzure:
		return "Azure"
	case kube.CloudAWS:
		return "AWS"
	case kube.CloudLocal:
		return "Local"
	}
	return cloud
}

func nodeCount(identity kube.Identity) string {
	if identity.MoreNodes {
		return fmt.Sprintf("More than %d nodes found", identity.Nodes)
	}
	return fmt.Sprintf("%d node(s) found", identity.Nodes)
}

func createdCount(results []kube.Result) int {
	created := 0
	for _, result := range results {
		if result.Created {
			created++
		}
	}
	return created
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func clusterNameFor(options *connectOptions, target *kube.Target) string {
	if name := strings.TrimSpace(options.ClusterName); name != "" {
		return name
	}
	if target == nil {
		return ""
	}
	return strings.TrimSpace(target.ClusterName)
}

func setReleaseParam(docs []setup.Document, key, value string) {
	for _, doc := range docs {
		if doc.GetKind() == "ConfigMap" && doc.GetNamespace() == kube.AgentNamespace &&
			doc.GetName() == kube.ReleaseParamsConfigMap {
			_ = unstructured.SetNestedField(doc.Object, value, "data", key)
		}
	}
}

func keptClusterResource(options *connectOptions, occupant kube.Occupant) string {
	if options.ClusterResourceGiven {
		return ""
	}
	return occupant.ClusterResourceID
}

func keptCloudIdentity(options *connectOptions, occupant kube.Occupant) string {
	if options.CloudIdentity != "" || cloudIdentityAnnotation(occupant.CloudIdentityClientID) == "" {
		return ""
	}
	return occupant.CloudIdentityClientID
}

func cloudIdentityAnnotation(identity string) string {
	switch {
	case azureClientID.MatchString(identity):
		return kube.AzureWorkloadIdentityClientIDAnnotation
	case iamRoleARN.MatchString(identity):
		return kube.EKSRoleARNAnnotation
	}
	return ""
}

func bindCloudIdentity(docs []setup.Document, identity string) {
	for _, doc := range docs {
		if doc.GetKind() == "ServiceAccount" && doc.GetNamespace() == kube.AgentNamespace &&
			doc.GetName() == kube.AgentServiceAccount {
			_ = unstructured.SetNestedField(doc.Object, identity, "metadata", "annotations",
				cloudIdentityAnnotation(identity))
		}
	}
}

func setAgentConfig(docs []setup.Document, key, value string) {
	for _, doc := range docs {
		if doc.GetKind() == "ConfigMap" && doc.GetNamespace() == kube.AgentNamespace &&
			doc.GetName() == kube.AgentConfigMap {
			_ = unstructured.SetNestedField(doc.Object, value, "data", key)
		}
	}
}

func unkeptReason(pin string, identity kube.Identity) string {
	if _, ok := kube.ParseClusterResource(pin); !ok {
		return "is neither an AKS managed cluster's ARM id nor an EKS cluster's ARN."
	}
	if mismatch := pinMismatch(pin, identity); mismatch != "" {
		return "names another cluster: " + mismatch + "."
	}
	return ""
}

func requirePinMatches(pin string, identity kube.Identity) error {
	mismatch := pinMismatch(pin, identity)
	if mismatch == "" {
		return nil
	}
	return refusal.New(refusal.CodeWrongCluster,
		"--cluster-resource-id names another cluster: "+mismatch+".",
		"Copy the id from this cluster's own page in the cloud console and run this again. Nothing "+
			"has been applied.").WithDetail("Cluster resource: " + pin)
}

func pinMismatch(pin string, identity kube.Identity) string {
	resource, ok := kube.ParseClusterResource(pin)
	if !ok {
		return ""
	}
	switch {
	case identity.Nodes == 0:
		return ""
	case resource.Cloud != identity.Cloud:
		return fmt.Sprintf("it names a cluster on %s, and this cluster's nodes run on %s",
			providerName(resource.Cloud), providerName(identity.Cloud))
	case resource.Cloud == kube.CloudAWS && identity.Region != "" &&
		!strings.EqualFold(resource.Region, identity.Region):
		return fmt.Sprintf("it names a cluster in %s, and this cluster's nodes are in %s",
			resource.Region, identity.Region)
	case resource.Cloud == kube.CloudAzure && len(identity.Subscriptions) > 0 &&
		(len(identity.Subscriptions) != 1 || identity.Subscriptions[0] != resource.Account):
		return fmt.Sprintf("it names subscription %s, and this cluster's nodes run in %s",
			resource.Account, strings.Join(identity.Subscriptions, ", "))
	}
	return ""
}
