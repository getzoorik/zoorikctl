package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

type grantOptions struct {
	commonOptions
	ClusterResourceID string
}

const (
	grantCanceled = "Grant canceled."

	grantVerb = "grant-node-manager"
)

func parseGrant(args []string, out, errOut io.Writer) (*grantOptions, error) {
	options := &grantOptions{}
	set := flag.NewFlagSet("zoorikctl cluster "+grantVerb, flag.ContinueOnError)
	commonFlags(set, &options.commonOptions)
	set.StringVar(&options.ClusterResourceID, "cluster-resource-id", "",
		"the AKS managed cluster's ARM id or the EKS cluster's ARN")
	if parsed, err := parseCommon(set, args, out, errOut, &options.commonOptions); !parsed {
		return nil, err
	}
	options.ClusterResourceID = strings.TrimSpace(options.ClusterResourceID)
	if options.ClusterResourceID != "" {
		if _, ok := kube.ParseClusterResource(options.ClusterResourceID); !ok {
			return nil, usageError(set.Name(), fmt.Sprintf("--cluster-resource-id=%q is neither an AKS managed "+
				"cluster's ARM id nor an EKS cluster's ARN.", options.ClusterResourceID))
		}
	}
	return options, nil
}

func runGrant(ctx context.Context, args []string, s *session) error {
	options, err := parseGrant(args, s.streams.Out, s.streams.Err)
	if err != nil || options == nil {
		return err
	}

	out := s.out
	out.Banner("Zoorik Node Manager")
	target, err := kube.Load(options.Kubeconfig, options.KubeContext)
	if err != nil {
		return err
	}
	warnings := &kubeWarnings{out: out, seen: map[string]bool{}}
	target.OnWarning = warnings.add

	out.Section("Configuration")
	out.Success("Kubeconfig loaded.")
	out.Field("Kube context", target.ContextName)
	out.Field("Cluster", text.OrNone(target.ClusterName))
	out.Field("API server", target.ServerURL)
	out.Field("Kubeconfig", text.OrNone(target.Origin))
	if options.ClusterResourceID != "" {
		out.Field("Cluster resource", options.ClusterResourceID)
	}

	out.Section("Cluster Access")
	spinner := out.Spin("Connecting to " + target.ServerURL + "...")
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
	spinner.Success("Cluster identified")
	out.Field("Provider", providerName(identity.Cloud))
	if identity.Region != "" {
		out.Field("Region", identity.Region)
	}
	if err := requirePinMatches(options.ClusterResourceID, identity); err != nil {
		return err
	}
	warnings.flush()

	if identity.Cloud == kube.CloudLocal {
		out.Success("A local cluster: Zoorik runs no machine there, so there is nothing to grant")
		return nil
	}
	occupant, err := readOccupant(ctx, target)
	if err != nil {
		return err
	}
	if !occupant.Present {
		return refusal.New(refusal.CodeWrongCluster, "The Zoorik agent is not installed on "+target.ContextName+".",
			"Connect it with the command from the Connect dialog; connect grants this itself. Nothing has been "+
				"changed.")
	}
	out.Success("Zoorik agent found" + occupantSuffix(occupant))
	resource := clusterResourceOf(options.ClusterResourceID)
	kept := keptResourceOf(occupant, identity)
	later := clusterCommand(grantVerb, target, options.Kubeconfig, options.ClusterResourceID)

	out.Section("Plan")
	plan := planNodeDeletion(ctx, out, target, identity, resource, kept, occupant.CloudIdentityClientID)
	binding, err := settleNodeDeletion(ctx, s, plan, options.Yes, options.DryRun)
	if err != nil || binding == nil {
		return err
	}

	out.Section("Bind The Agent")
	unset := occupant.Chart() && chartBinding(out, occupant, *binding, plan.Cluster)
	if !occupant.Chart() {
		restart, err := bindInstalledAgent(ctx, out, target, occupant, *binding, plan.Cluster)
		if err != nil {
			return err
		}
		if _, err := ensureCredentialsInjected(ctx, out, target, *binding, restart, agentWait, later); err != nil {
			return err
		}
	}
	if role := plan.ProvisionerRole(); role != "" {
		noted, err := kube.NoteProvisionerRole(ctx, target, role)
		if err != nil {
			return refusal.Wrap(refusal.CodeApply, err, "The connect record "+kube.AgentNamespace+"/"+
				kube.ConnectRecordName+" could not name the role "+role+".", "The cloud side is set up and stays. "+
				"Run this again.")
		}
		if noted {
			out.Success("The connect record names " + role + " as provisionerRole")
		}
	}
	warnings.flush()

	out.Blank()
	if unset {
		out.Info("Zoorik reads the pools and removes machines in " + plan.Cluster + " once the agent runs with the " +
			"values above.")
		return nil
	}
	out.Success("Zoorik may now read the pools and remove machines in " + plan.Cluster + ".")
	out.Paragraph("", "The agent reports the grant on its next capability probe, within a few minutes. Running this "+
		"again changes nothing.")
	return nil
}

// readOccupant reads the agent install already on the cluster, refusing to go on when it cannot be read: whether the
// coral-agent chart installed the agent decides what may be applied.
func readOccupant(ctx context.Context, target *kube.Target) (kube.Occupant, error) {
	occupant, err := kube.InspectOccupant(ctx, target)
	if err != nil {
		return kube.Occupant{}, refusal.Wrap(refusal.CodePermission, err,
			"The installed agent's configuration could not be read.", "Run this again once your credentials may "+
				"read "+kube.AgentNamespace+"/"+kube.AgentConfigMap+", the service account "+kube.AgentNamespace+
				"/"+kube.AgentServiceAccount+" and the Deployment "+kube.AgentNamespace+"/"+kube.AgentWorkload+
				". Nothing has been applied or changed.")
	}
	return occupant, nil
}

func planNodeDeletion(ctx context.Context, out *ui.Printer, target *kube.Target, identity kube.Identity,
	resource, kept *kube.ClusterResource, occupant string) cloud.NodeDeletion {
	runner := &cloud.Runner{OnRun: func(command cloud.Command) { out.Log("  $ " + command.String()) }}
	input := cloud.Input{Target: target, Resource: resource, Kept: kept, Region: identity.Region, Occupant: occupant}
	var plan cloud.NodeDeletion
	spinner := out.Spin("Reading what " + providerName(identity.Cloud) + " holds for this cluster...")
	switch identity.Cloud {
	case kube.CloudAzure:
		plan = cloud.PlanNodeDeletionAKS(ctx, runner, input)
	case kube.CloudAWS:
		plan = cloud.PlanNodeDeletionEKS(ctx, runner, input)
	}
	spinner.Stop()
	return plan
}

func settleNodeDeletion(ctx context.Context, s *session, plan cloud.NodeDeletion, yes, dryRun bool) (*cloud.Binding,
	error) {
	out := s.out
	if plan.Cluster != "" {
		out.Field("Cloud cluster", plan.Cluster)
	}
	for _, line := range plan.Found {
		out.Dim(line)
	}
	if len(plan.Blockers) > 0 {
		printNotes(out, plan.Notes)
		return nil, planBlocked(plan.Plan)
	}
	if err := checkSteps(ctx, out, &plan.Plan); err != nil {
		return nil, err
	}
	lacking, err := checkHeld(ctx, plan.Plan)
	if err != nil {
		return nil, err
	}
	pending := plan.Pending()
	printSetupPlan(out, plan.Plan)
	if len(lacking) > 0 {
		printLacking(out, plan.Plan, lacking)
		return nil, refusal.New(refusal.CodeApply, upperFirst(plan.Provisioner)+" is not complete in "+
			providerName(plan.Cloud)+", and zoorikctl leaves it to the Terraform module.",
			"Make the change listed above in the module, and run this again. Nothing has been changed.")
	}

	provider := providerName(plan.Cloud)
	if len(pending) == 0 {
		out.Blank()
		out.Success(upperFirst(plan.Provisioner) + ": already set up in " + provider + "; nothing was changed there.")
		binding, err := bindNodeDeletion(ctx, plan)
		if err != nil || binding == nil || !dryRun {
			return binding, err
		}
		out.Field("Identity", binding.Identity+" ("+binding.Via+")")
		out.Info("Dry run: nothing was changed. Without --dry-run, this identity is bound to the installed agent.")
		return nil, nil
	}
	if dryRun {
		out.Blank()
		out.Info("Dry run: nothing was changed. Run it again without --dry-run to make these changes.")
		return nil, nil
	}

	out.Blank()
	if err := askCloudChanges(ctx, s, plan.Plan, len(pending), yes, grantCanceled, true, fmt.Sprintf(
		"Let Zoorik read the pools and remove machines in %s, with %s? [Y/n]", text.OrText(plan.Cluster,
			"this cluster"), plan.Credential)); err != nil {
		return nil, err
	}
	if err := applySteps(ctx, out, plan.Plan, pending); err != nil {
		return nil, err
	}
	out.Success(upperFirst(plan.Provisioner) + ": set up in " + provider + " for " +
		text.OrText(plan.Cluster, "this cluster") + ".")
	return bindNodeDeletion(ctx, plan)
}

func notAgreed(err error) bool {
	var stopped *declined
	var refused *refusal.Refusal
	return errors.As(err, &stopped) || (errors.As(err, &refused) && refused.Code == refusal.CodeNotConfirmed)
}

func bindNodeDeletion(ctx context.Context, plan cloud.NodeDeletion) (*cloud.Binding, error) {
	if plan.Bind == nil {
		return nil, nil
	}
	binding, err := plan.Bind(ctx)
	if err != nil {
		return nil, refusal.Wrap(refusal.CodePermission, err,
			"The identity that was set up could not be read back: "+text.OneLine(err.Error()),
			"Run this again; every step already done stays done.")
	}
	return &binding, nil
}

func bindInstalledAgent(ctx context.Context, out *ui.Printer, target *kube.Target, occupant kube.Occupant,
	binding cloud.Binding, cluster string) (bool, error) {
	id := binding.Identity
	refused := func(err error) error {
		code := refusal.CodeApply
		if apierrors.IsForbidden(err) {
			code = refusal.CodePermission
		}
		return refusal.Wrap(code, err, "The agent could not be bound to "+id+".",
			"The cloud side is set up and stays. Run this again once your credentials may patch the agent's "+
				"ConfigMap, service account and Deployment in "+kube.AgentNamespace+".")
	}
	restart := false
	switch {
	case binding.Annotate:
		annotation := cloudIdentityAnnotation(id)
		if annotation == "" {
			return false, refused(fmt.Errorf("%s is neither an Azure client id nor an IAM role ARN", id))
		}
		if err := kube.SetCloudIdentityAnnotation(ctx, target, annotation, id); err != nil {
			return false, refused(err)
		}
		out.Success("Bound " + id + " to " + kube.AgentNamespace + "/" + kube.AgentServiceAccount + " (" +
			binding.Via + ")")
	case occupant.CloudIdentityClientID != "":
		if err := kube.RemoveCloudIdentityAnnotations(ctx, target); err != nil {
			return false, refused(err)
		}
		out.Success("Removed " + occupant.CloudIdentityClientID + " from the agent's service account; EKS Pod " +
			"Identity hands it " + id + " instead")
		restart = true
	}
	if cluster != "" && !strings.EqualFold(occupant.ClusterResourceID, cluster) {
		if err := kube.SetAgentConfigKey(ctx, target, kube.AgentClusterResourceIDKey, cluster); err != nil {
			return false, refused(err)
		}
		if occupant.ClusterResourceID == "" {
			out.Success("Set the agent's cluster resource to " + cluster)
		} else {
			out.Success("Corrected the agent's cluster resource from " + occupant.ClusterResourceID + " to " + cluster)
		}
		restart = true
	}
	return restart, nil
}

// clusterResources is the --cluster-resource-id given, or else the one kept from the existing install.
func clusterResources(options *connectOptions) (given, kept *kube.ClusterResource) {
	if options.ClusterResourceGiven {
		return clusterResourceOf(options.ClusterResourceID), nil
	}
	return nil, clusterResourceOf(options.ClusterResourceID)
}

func clusterResourceOf(pin string) *kube.ClusterResource {
	if parsed, ok := kube.ParseClusterResource(pin); ok {
		return &parsed
	}
	return nil
}

func keptResourceOf(occupant kube.Occupant, identity kube.Identity) *kube.ClusterResource {
	if occupant.ClusterResourceID == "" || unkeptReason(occupant.ClusterResourceID, identity) != "" {
		return nil
	}
	return clusterResourceOf(occupant.ClusterResourceID)
}

func heldCloudOf(occupant kube.Occupant) string {
	if resource, ok := kube.ParseClusterResource(occupant.ClusterResourceID); ok {
		return resource.Cloud
	}
	switch {
	case azureClientID.MatchString(occupant.CloudIdentityClientID):
		return kube.CloudAzure
	case iamRoleARN.MatchString(occupant.CloudIdentityClientID):
		return kube.CloudAWS
	}
	return kube.CloudLocal
}

// ensureCredentialsInjected restarts the agent when it does not carry the binding's credentials yet, and returns the
// restart's stamp when it restarted it.
func ensureCredentialsInjected(ctx context.Context, out *ui.Printer, target *kube.Target, binding cloud.Binding,
	restart bool, wait time.Duration, later string) (string, error) {
	name, value := binding.InjectedEnv()
	if !restart {
		injected, err := kube.AgentCredentialsInjected(ctx, target, name, value, "")
		if err != nil {
			out.Warn("The agent's " + binding.Via + " credentials could not be checked: " + text.OneLine(err.Error()))
			out.Detail("If the agent does not report its cloud permission within a few minutes, run " + later + ".")
			return "", nil
		}
		restart = !injected
	}
	injected, restartedAt := true, ""
	if restart {
		spinner := out.Spin("Restarting the agent so its cloud credentials are injected...")
		var err error
		restartedAt, err = kube.RestartAgent(ctx, target, time.Now())
		if err != nil {
			spinner.Fail("The agent could not be restarted")
			code := refusal.CodeApply
			if apierrors.IsForbidden(err) {
				code = refusal.CodePermission
			}
			return "", refusal.Wrap(code, err, "The agent could not be restarted to pick up "+binding.Identity+".",
				"It is bound. Restart it with `"+target.Kubectl("-n "+kube.AgentNamespace+" rollout restart "+
					"deployment/"+kube.AgentWorkload)+"`, or run "+later+" again.")
		}
		injected, err = kube.WaitForAgentCredentials(ctx, target, name, value, restartedAt, wait)
		if err != nil {
			spinner.Warn("The agent's " + binding.Via + " credentials could not be checked: " +
				text.OneLine(err.Error()))
			out.Detail("If the agent does not report its cloud permission within a few minutes, run " + later + ".")
			return restartedAt, nil
		}
		if injected {
			waitCtx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
			defer cancel()
			if err := kube.WaitForAgent(waitCtx, target, wait, spinner.Note); err != nil {
				spinner.Fail("The agent did not start after its restart")
				return restartedAt, err
			}
			spinner.Success("Agent restarted with its " + binding.Via + " credentials")
		} else {
			spinner.Stop()
		}
	}
	if injected {
		return restartedAt, nil
	}
	out.Warn("The agent still has no " + binding.Via + " credentials")
	switch binding.Via {
	case cloud.ViaAzureWorkloadIdentity:
		out.Detail("The workload identity webhook in kube-system did not inject them. Check that it runs, then " +
			"run " + later + " again.")
	case cloud.ViaPodIdentity:
		out.Detail("EKS did not inject them. Check that the pod identity association for " + kube.AgentNamespace +
			"/" + kube.AgentServiceAccount + " exists and that the eks-pod-identity-agent DaemonSet runs in " +
			"kube-system, then run " + later + " again.")
	default:
		out.Detail("The EKS pod identity webhook did not inject them. Check the service account's " +
			kube.EKSRoleARNAnnotation + " annotation, then run " + later + " again.")
	}
	return restartedAt, nil
}

func clusterCommand(verb string, target *kube.Target, kubeconfig, clusterResourceID string) string {
	command := "zoorikctl cluster " + verb + " --kube-context=" + kube.ShellWord(target.ContextName)
	if kubeconfig != "" {
		command += " --kubeconfig=" + kube.ShellWord(kubeconfig)
	}
	if clusterResourceID != "" {
		command += " --cluster-resource-id=" + kube.ShellWord(clusterResourceID)
	}
	return command
}

func whatOf(err error) string {
	var typed *refusal.Refusal
	if errors.As(err, &typed) {
		return typed.What
	}
	return text.OneLine(err.Error())
}

func causeOf(err error) string {
	var typed *refusal.Refusal
	if errors.As(err, &typed) && typed.Cause != nil {
		return text.OneLine(typed.Cause.Error())
	}
	return whatOf(err)
}
