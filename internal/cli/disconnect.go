package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/kube"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
	"github.com/getzoorik/zoorikctl/internal/ui"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	disconnectCanceled = "Disconnect canceled."

	disconnectSteps = "zoorikctl puts each node pool back as connect found it, turns the built-in pools back on if " +
		"they were on, and waits for their machines. Then Zoorik removes its pools, and zoorikctl removes the lock, " +
		"the copy-first gate, the agent and Zoorik's cloud access. Node auto provisioning (Karpenter) stays installed. " +
		"Where the live-migration daemon ran, the runtime and files it placed on the nodes stay, and RuntimeClass " +
		"zoorik-runc unless a Helm uninstall deletes it; pods a live move restored keep running on that runtime " +
		"until they are replaced, so remove those only after those pods are gone."

	disconnectStepsAKS = "AKS refuses the cluster autoscaler while node auto provisioning is on, so each node pool " +
		"gets its machine count back with its autoscaler off, and node auto provisioning adds machines in its place."
)

type unfinished struct {
	code refusal.Code
}

func (u *unfinished) Error() string {
	return "the disconnect did not finish"
}

// cloudChanges holds the cloud side of a disconnect: putBack are step 1's changes, made without a question, and
// pending are step 3's, made once the person agrees. blocked says why the node pools cannot be put back, and
// unread why Zoorik's access cannot be looked for.
type cloudChanges struct {
	cloud.Disconnect
	ending   cloud.Plan
	endHolds []cloud.Step
	putBack  []cloud.Step
	blocked  string
	pending  []cloud.Step
	unread   string
	agreed   bool
	unasked  bool
	left     []cloud.Step
}

func (c cloudChanges) clean() bool {
	return c.blocked == "" && c.unread == "" && len(c.endHolds) == 0 && len(c.putBack) == 0 &&
		len(c.pending) == 0
}

func (c cloudChanges) done() bool {
	return c.blocked == "" && c.unread == "" && len(c.left) == 0
}

func (c cloudChanges) code() refusal.Code {
	switch {
	case c.blocked != "", c.unread != "", c.agreed && len(c.left) > 0:
		return refusal.CodeApply
	case len(c.left) > 0:
		return refusal.CodeNotConfirmed
	}
	return 0
}

func parseDisconnect(args []string, out, errOut io.Writer) (*commonOptions, error) {
	options := &commonOptions{}
	set := flag.NewFlagSet("zoorikctl cluster disconnect", flag.ContinueOnError)
	commonFlags(set, options)
	if parsed, err := parseCommon(set, args, out, errOut, options); !parsed {
		return nil, err
	}
	return options, nil
}

func runDisconnect(ctx context.Context, args []string, s *session) error {
	options, err := parseDisconnect(args, s.streams.Out, s.streams.Err)
	if err != nil || options == nil {
		return err
	}

	out := s.out
	out.Banner("Zoorik Disconnect")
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
	out.Field("User", text.OrNone(target.UserName))
	out.Field("Kubeconfig", text.OrNone(target.Origin))

	if err := target.Connect(); err != nil {
		return err
	}
	occupant, _ := kube.InspectOccupant(ctx, target)
	identity, identifyErr := kube.Identify(ctx, target)

	out.Section("Plan")
	spinner := out.Spin("Reading what Zoorik holds on this cluster...")
	plan, err := kube.PlanRelease(ctx, target)
	var recorded map[string]string
	var holds *kube.HoldObjects
	recordFound := false
	if err == nil {
		recorded, recordFound, err = kube.RecordedPools(ctx, target)
	}
	if err == nil {
		holds, err = kube.PlanHoldObjects(ctx, target)
	}
	if err != nil {
		spinner.Fail("The cluster could not be read")
		warnings.flush()
		return disconnectRefused(target, err, "Nothing was changed.")
	}
	spinner.Success("Read what Zoorik holds on this cluster")
	warnings.flush()
	coral := len(plan.Pools) > 0
	pools := plan.PoolNames()
	names := strings.Join(pools, " and ")
	lost := coral && !recordFound
	if recorded != nil {
		out.Paragraph("", disconnectSteps)
		if identity.Cloud == kube.CloudAzure {
			out.Paragraph("", disconnectStepsAKS)
		}
	}
	changes := planCloud(ctx, out, target, identity, identifyErr, occupant, recorded, lost)
	deletes := coral && !lost && plan.Undeletable() == ""
	leaving := plan.Untold() == "" && (len(changes.endHolds) > 0 || len(changes.putBack) > 0 ||
		len(plan.PutBack) > 0 || deletes)
	printDisconnectPlan(out, plan, holds, changes, leaving, deletes, lost)
	tells := !plan.Empty()
	if !tells && changes.clean() && holds.Empty() {
		out.Blank()
		nothingLeft(out, target)
		return nil
	}
	if deletes && changes.blocked != "" {
		out.Blank()
		out.Warn("The node pools cannot be put back: " + changes.blocked)
		out.Paragraph("    ", "Zoorik's node pools keep running your apps until they are. Fix that, then run this "+
			"command again. Nothing was changed.")
		return &unfinished{code: refusal.CodeApply}
	}
	if options.DryRun {
		out.Blank()
		out.Info("Dry run: nothing was changed.")
		return nil
	}
	if len(changes.pending) > 0 {
		out.Blank()
		if err := askCloudUndo(ctx, s, target, &changes, options.Yes); err != nil {
			return err
		}
	}
	if !tells && !changes.agreed && holds.Empty() && len(changes.endHolds) == 0 {
		out.Blank()
		printCloudLeft(out, changes, false)
		return &unfinished{code: changes.code()}
	}

	out.Section("Disconnect")
	report := func(item kube.ReleaseItem) {
		out.Halt()
		if item.Left {
			out.Warn(item.Describe())
			return
		}
		out.Success(item.Describe())
	}
	stopped := func(err error) error {
		out.Halt()
		warnings.flush()
		return disconnectRefused(target, err, "Every step already done stays done, and running the same "+
			"command again resumes where this one stopped.")
	}
	apply := func(plan cloud.Plan, steps []cloud.Step) error {
		if err := applySteps(ctx, out, plan, steps); err != nil {
			if ctx.Err() != nil {
				return stopped(ctx.Err())
			}
			warnings.flush()
			return err
		}
		return nil
	}
	zoorik := zoorikAt(plan)
	if err := plan.WakeCluster(ctx, target, time.Now(), report); err != nil {
		return stopped(err)
	}
	unchanged := "Nothing was changed."
	if len(plan.Wake) > 0 {
		unchanged = "The cluster is awake and stays awake; nothing else was changed."
	}
	if leaving {
		if answer := plan.Leaving(ctx); !answer.Told {
			return notTold(out, zoorik, answer, unchanged)
		}
		out.Success(zoorik + ": told that this cluster is leaving; it stops changing its machines")
	}
	if len(changes.endHolds) > 0 {
		if err := apply(changes.ending, changes.endHolds); err != nil {
			return err
		}
	}
	if len(changes.putBack) > 0 {
		if err := apply(changes.PutBack, changes.putBack); err != nil {
			return err
		}
	}
	if err := plan.HandBackAutoscaler(ctx, target, report); err != nil {
		return stopped(err)
	}
	if deletes {
		notReady, err := changes.AwaitReady(ctx, waiter(out))
		out.Halt()
		if err != nil {
			return stopped(err)
		}
		if len(notReady) > 0 {
			out.Blank()
			printStopped(out, notReady, fmt.Sprintf("Nothing has moved for %d minutes, and Zoorik's node pools "+
				"keep running your apps.", int(kube.ProgressStall.Minutes())))
			return &unfinished{code: refusal.CodeApply}
		}
		if answer := plan.DeletePools(ctx); !answer.Told {
			return notTold(out, zoorik, answer, "Your node pools are back, and Zoorik's keep running.")
		}
		out.Success(zoorik + ": asked to delete its node pools, " + names)
		stuck, err := plan.AwaitPoolsGone(ctx, target, waiter(out))
		out.Halt()
		if err != nil {
			return stopped(err)
		}
		if len(stuck) > 0 {
			out.Blank()
			printStopped(out, stuck, "")
			return &unfinished{code: refusal.CodeApply}
		}
		out.Success("Zoorik's node pools are deleted, with their machines: " + names)
	}

	var answer api.DisconnectAnswer
	if tells {
		answer = plan.TellZoorik(ctx)
		reportAnswer(out, zoorik, answer)
	}
	if err := plan.StopAgent(ctx, target, report); err != nil {
		return stopped(err)
	}
	if err := plan.RemoveActors(ctx, target, report); err != nil {
		return stopped(err)
	}
	if err := plan.Refresh(ctx, target, func(item kube.ReleaseItem) {
		out.Info("Found after the agent stopped: " + item.Describe())
	}); err != nil {
		return stopped(err)
	}
	if err := plan.HandBack(ctx, target, report); err != nil {
		return stopped(err)
	}
	if err := plan.DeleteDefinitions(ctx, target, report); err != nil {
		return stopped(err)
	}
	if err := holds.Delete(ctx, target, report); err != nil {
		return stopped(err)
	}
	if changes.agreed {
		if err := applySteps(ctx, out, changes.Undo, changes.pending); err != nil {
			if ctx.Err() != nil {
				return stopped(ctx.Err())
			}
			out.Warn("Undoing the cloud changes stopped: " + causeOf(err))
			changes.left = stillPending(ctx, changes.pending)
		}
	}
	keep := answer.Unreachable || !changes.done()
	if !keep {
		uninstall := func(name, namespace string) error {
			return cloud.UninstallHelmRelease(target, name, namespace)
		}
		if err := plan.UninstallHelm(report, uninstall); err != nil {
			return stopped(err)
		}
		if err := plan.DeleteNamespace(ctx, target, report); err != nil {
			return stopped(err)
		}
	} else {
		if err := kube.DeleteGateRecord(ctx, target); err != nil {
			return stopped(err)
		}
		// Once the pools are back, the next connect records them as they are then.
		if changes.blocked == "" && (deletes || !coral) {
			if err := kube.DeleteConnectRecord(ctx, target); err != nil {
				return stopped(err)
			}
		}
	}
	warnings.flush()

	out.Blank()
	var code refusal.Code
	if !changes.done() {
		printCloudLeft(out, changes, keep && plan.HasNamespace())
		code = changes.code()
	}
	if coral && !deletes {
		out.Warn("Zoorik's node pools stay, with their machines: " + names + ".")
		out.Paragraph("    ", "Once your apps run on your own node pools, delete them, then the node class zoorik: `"+
			target.Kubectl("delete nodepool "+strings.Join(pools, " "))+"`.")
		if lost {
			code = cmp.Or(code, refusal.CodeApply)
		}
	}
	finished := changes.done()
	switch {
	case !tells:
		if finished {
			nothingLeft(out, target)
		}
	case answer.Told && finished:
		out.Success("Zoorik is disconnected from " + target.ContextName + ".")
		out.Paragraph("    ", "The cluster has left the Zoorik console.")
	case answer.Told:
		out.Success("The cluster has left the Zoorik console.")
	case answer.Unreachable:
		out.Warn(zoorik + " could not be reached: " + answer.Reason + ".")
		stays := "The zoorik-agent namespace stays, holding the key Zoorik needs."
		if finished {
			stays = "Everything else is removed; the zoorik-agent namespace stays, holding the key Zoorik needs."
		}
		out.Paragraph("    ", stays+" Run this command again to take the cluster off the console.")
		code = cmp.Or(code, refusal.CodeControlPlane)
	default:
		out.Warn("Zoorik was not told: " + answer.Reason + ".")
		removed := ""
		if finished {
			removed = "Everything else is removed. "
		}
		out.Paragraph("    ", removed+"The cluster stays on the Zoorik console: connect it again, then run this "+
			"command, to take it off.")
		code = cmp.Or(code, refusal.CodeControlPlane)
	}
	if code == 0 {
		return nil
	}
	return &unfinished{code: code}
}

func planCloud(ctx context.Context, out *ui.Printer, target *kube.Target, identity kube.Identity,
	identifyErr error, occupant kube.Occupant, recorded map[string]string, lost bool) cloudChanges {
	held := identifyErr == nil && identity.Cloud == kube.CloudLocal
	if held {
		identity.Cloud = heldCloudOf(occupant)
		if identity.Cloud == kube.CloudLocal {
			return cloudChanges{}
		}
	}
	var changes cloudChanges
	unreadable := func(what string) {
		changes.unread = what
		if recorded != nil {
			changes.blocked = what
		}
	}
	out.Section("Cloud Changes")
	if identifyErr != nil {
		out.Warn("The cloud changes zoorikctl made were not looked for: " + text.OneLine(identifyErr.Error()))
		unreadable(whatOf(identifyErr))
		return changes
	}
	if held {
		out.Dim("No node names a cloud now; the agent's configuration names " + providerName(identity.Cloud) +
			", so the cloud changes zoorikctl made there are looked for")
	}
	runner := &cloud.Runner{OnRun: func(command cloud.Command) { out.Log("  $ " + command.String()) }}
	input := cloud.Input{Target: target, Kept: keptResourceOf(occupant, identity), Region: identity.Region,
		Occupant: occupant.CloudIdentityClientID}
	var created string
	spinner := out.Spin("Looking for the cloud changes zoorikctl made for this cluster...")
	switch identity.Cloud {
	case kube.CloudAzure:
		changes.Disconnect = cloud.PlanDisconnectAKS(ctx, runner, input, recorded, lost)
		created = "the \"Zoorik Node Manager v1\", \"Zoorik Node Removal v2\" or \"Zoorik Node Removal v1\" role " +
			"assignments on the cluster, the \"Zoorik Machine Offer Reader v2\", \"Zoorik Spot Quota Reader v1\" or " +
			"\"Zoorik Spot Capacity Reader v1\" assignments on its subscription, the resource group " +
			"zoorik-hold-<cluster> with the capacity reservation groups zoorik-hold-zonal and zoorik-hold-regional, " +
			"the \"Zoorik Machine Holder v1\" and \"Contributor\" assignments on it, the \"AcrPull\" and \"AcrPush\" " +
			"assignments described \"Zoorik Guard for <cluster id>\" on container registries and the managed " +
			"identity zoorik-agent-<cluster> in its resource group"
	case kube.CloudAWS:
		changes.Disconnect = cloud.PlanDisconnectEKS(ctx, runner, input, recorded, lost)
		created = "the inline policies ZoorikNodeRemoval-<cluster>-<hash> and ZoorikGuardRegistry-<cluster>-<hash> " +
			"on the agent's role and the IAM role zoorik-agent-<cluster>; the agent made the capacity reservations " +
			"tagged zoorik.com/cluster=<cluster>"
	}
	spinner.Stop()
	if changes.Undo.Cluster != "" {
		out.Field("Cloud cluster", changes.Undo.Cluster)
	}
	for _, line := range changes.Undo.Found {
		out.Dim(line)
	}
	signedIn := changes.PutBack.Cloud != ""
	if blockers := changes.Undo.Blockers; len(blockers) > 0 {
		out.Warn("Not looked for: " + blockers[0].What)
		out.Detail(blockers[0].Remedy)
		out.Detail("If zoorikctl granted its cloud permission here, it created " + created + "; remove it by hand.")
		changes.unread = blockers[0].What
		if !signedIn {
			unreadable(blockers[0].What)
		}
	}
	if blockers := changes.PutBack.Blockers; len(blockers) > 0 {
		out.Warn("The node pools cannot be put back: " + blockers[0].What)
		out.Detail(blockers[0].Remedy)
		changes.blocked = blockers[0].What
	}
	checked := func(plan *cloud.Plan, why *string) []cloud.Step {
		if *why != "" {
			return nil
		}
		if err := checkSteps(ctx, out, plan); err != nil {
			out.Warn("The cloud changes zoorikctl made could not be checked: " + whatOf(err))
			*why = whatOf(err)
			return nil
		}
		return plan.Pending()
	}
	changes.ending = cloud.Plan{Cloud: changes.Undo.Cloud, Provisioner: changes.Undo.Provisioner,
		Credential: changes.Undo.Credential, Cluster: changes.Undo.Cluster, Steps: changes.Undo.EndHolds}
	unended := ""
	changes.endHolds = checked(&changes.ending, &unended)
	changes.unread = cmp.Or(changes.unread, unended)
	changes.putBack = checked(&changes.PutBack, &changes.blocked)
	changes.pending = checked(&changes.Undo, &changes.unread)
	return changes
}

func printDisconnectPlan(out *ui.Printer, plan *kube.ReleasePlan, holds *kube.HoldObjects, changes cloudChanges,
	leaving, deletes, lost bool) {
	if len(plan.Wake) > 0 {
		out.Section("First: Wake the Cluster")
		for _, item := range plan.Wake {
			out.Item(item.Describe())
		}
	}
	if leaving || lost || len(changes.ending.Steps) > 0 || len(changes.PutBack.Steps) > 0 ||
		len(changes.PutBack.Notes) > 0 || len(plan.PutBack) > 0 {
		if len(changes.Undo.EndHolds) > 0 {
			out.Section("Step 1: End the Holds and Put the Node Pools Back")
		} else {
			out.Section("Step 1: Put the Node Pools Back")
		}
		if leaving {
			out.Item(zoorikAt(plan) + ": told that this cluster is leaving, so it stops changing its machines")
		}
		if lost {
			gone := "The connect record is gone, so zoorikctl cannot put the node pools back. Set their machine " +
				"counts yourself"
			if len(changes.Unrecorded) == 0 {
				out.Warn(gone + ".")
			} else {
				out.Warn(gone + "; they are now:")
			}
			for _, line := range changes.Unrecorded {
				out.Item(line)
			}
		}
		printSetupPlan(out, changes.ending)
		printSetupPlan(out, changes.PutBack)
		for _, item := range plan.PutBack {
			out.Item(item.Describe())
		}
	}
	if len(plan.Pools) > 0 {
		out.Section("Step 2: Zoorik Removes Its Node Pools")
		switch {
		case deletes:
			for _, item := range plan.Pools {
				out.Item(item.Describe())
			}
		case lost:
			out.Warn("They stay: without the connect record, the node pools cannot be put back first.")
		default:
			out.Warn("They stay: Zoorik cannot be asked to delete them, because " + plan.Undeletable() + ".")
		}
	}
	if len(plan.Items) == 0 && len(holds.Items) == 0 && changes.Undo.Cloud == "" {
		return
	}
	out.Section("Step 3: Remove the Lock, the Gate, the Agent and Zoorik's Cloud Access")
	for _, item := range plan.Items {
		out.Item(item.Describe())
	}
	for _, item := range holds.Items {
		if item.Left {
			out.Warn(item.Describe())
			continue
		}
		out.Item(item.Describe())
	}
	if len(plan.Items) > 0 {
		out.Blank()
		out.Paragraph("", "Running pods keep the resources they have now; each takes its template's values at its "+
			"next restart. Nothing that is not Zoorik's own is deleted.")
	}
	switch {
	case changes.unread != "", changes.Undo.Cloud == "":
	case len(changes.pending) == 0:
		printNotes(out, changes.Undo.Notes)
		out.Success("No cloud change zoorikctl made for this cluster is left")
	default:
		printSetupPlan(out, changes.Undo)
	}
}

func askCloudUndo(ctx context.Context, s *session, target *kube.Target, changes *cloudChanges, yes bool) error {
	question := "Remove Zoorik's access to " + text.OrText(changes.Undo.Cluster, target.ContextName) +
		" in the cloud, with " + changes.Undo.Credential + "? [Y/n]"
	err := askCloudChanges(ctx, s, changes.Undo, len(changes.pending), yes, disconnectCanceled, true, question)
	switch {
	case err == nil:
		changes.agreed = true
		return nil
	case ctx.Err() != nil || !notAgreed(err):
		return err
	}
	changes.left = changes.pending
	changes.unasked = !s.streams.Interactive
	if changes.unasked {
		s.out.Warn("Nobody is at a terminal to agree, and --yes was not given: Zoorik's cloud access stays; the " +
			"disconnect goes on.")
		return nil
	}
	s.out.Warn("Zoorik's cloud access stays; the disconnect goes on.")
	return nil
}

func stillPending(ctx context.Context, steps []cloud.Step) []cloud.Step {
	var left []cloud.Step
	for _, step := range steps {
		if done, err := step.Check(ctx); err != nil || !done {
			left = append(left, step)
		}
	}
	return left
}

func waiter(out *ui.Printer) func(string) {
	var spinner *ui.Spinner
	return func(label string) {
		if spinner == nil {
			spinner = out.Spin(label)
			return
		}
		spinner.Tick(label)
	}
}

func zoorikAt(plan *kube.ReleasePlan) string {
	if plan.ControlPlaneURL == "" {
		return "Zoorik"
	}
	return "Zoorik at " + plan.ControlPlaneURL
}

func notTold(out *ui.Printer, zoorik string, answer api.DisconnectAnswer, state string) error {
	next := " Run this command again once Zoorik answers."
	if answer.Unreachable {
		out.Warn(zoorik + " could not be reached: " + answer.Reason + ".")
	} else {
		out.Warn(zoorik + " refused: " + answer.Reason + ".")
		next = " Connect the cluster again, then run this command."
	}
	out.Paragraph("    ", state+next)
	return &unfinished{code: refusal.CodeControlPlane}
}

func reportAnswer(out *ui.Printer, zoorik string, answer api.DisconnectAnswer) {
	switch {
	case answer.Told:
		out.Success(zoorik + ": told; the cluster has left its console")
	case answer.Unreachable:
		out.Warn(zoorik + ": could not be reached: " + answer.Reason)
	default:
		out.Warn(zoorik + ": not told: " + answer.Reason)
	}
}

func printStopped(out *ui.Printer, lines []string, why string) {
	if len(lines) == 1 {
		out.Warn("The disconnect stopped: " + strings.TrimSuffix(lines[0], ".") + ".")
	} else {
		out.Warn("The disconnect stopped:")
		for _, line := range lines {
			out.Item(strings.TrimSuffix(line, "."))
		}
	}
	out.Paragraph("    ", strings.TrimSpace(why+" Fix that, then run this command again."))
}

func printCloudLeft(out *ui.Printer, changes cloudChanges, namespace bool) {
	if changes.blocked != "" || changes.unread != "" {
		finish := "Fix that, then run this command again to finish."
		if namespace {
			finish = "Fix that, then run this command again to finish; the zoorik-agent namespace stays until then."
		}
		if changes.blocked != "" {
			out.Warn("The node pools could not be put back: " + changes.blocked)
		}
		if changes.unread != "" && changes.unread != changes.blocked {
			out.Warn("The cloud could not be read: " + changes.unread)
		}
		out.Paragraph("    ", finish)
		return
	}
	out.Warn("Still to do in the cloud:")
	printSteps(out, changes.left)
	out.Blank()
	finish := "Run this command again and answer yes to finish."
	if changes.unasked {
		finish = "Run this command again with --yes to finish."
	}
	if namespace {
		finish = "The zoorik-agent namespace stays until then. " + finish
	}
	out.Paragraph("    ", finish)
}

func nothingLeft(out *ui.Printer, target *kube.Target) {
	out.Success("Nothing of Zoorik's is left in " + target.ContextName + ".")
	out.Paragraph("    ", "If the cluster still shows on the Zoorik console, connect it again, then run this command.")
}

func disconnectRefused(target *kube.Target, err error, state string) error {
	code := refusal.CodeApply
	what := "The disconnect stopped: " + text.OneLine(err.Error())
	if apierrors.IsForbidden(err) {
		code = refusal.CodePermission
		what = "Your credentials may not make this change: " + text.OneLine(err.Error())
	}
	return refusal.Wrap(code, err, what, state+" `"+target.Kubectl("auth can-i --list")+"` shows what "+
		"your credentials may do.")
}
