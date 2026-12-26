package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/cloud"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/ui"
)

type Streams struct {
	In          io.Reader
	Out         io.Writer
	Err         io.Writer
	Interactive bool
}

type session struct {
	streams Streams
	out     *ui.Printer
	errs    *ui.Printer
}

func Main(ctx context.Context, args []string, streams Streams) int {
	log := openRunLog(args)
	out := ui.New(streams.Out).Tee(log.writer())
	defer out.Close()
	errs := ui.New(streams.Err).Tee(log.writer())
	defer errs.Close()

	err := run(ctx, args, &session{streams: streams, out: out, errs: errs})
	out.Halt()
	if err == nil {
		log.discard()
		return 0
	}

	var incomplete *unfinished
	if errors.As(err, &incomplete) {
		log.discard()
		return int(incomplete.code)
	}

	var stopped *declined
	if errors.As(err, &stopped) {
		stopped.print(errs)
		log.discard()
		return int(refusal.CodeNotConfirmed)
	}

	code := refusal.ExitCode(err)
	report(errs, err)
	if code == int(refusal.CodeUsage) {
		log.discard()
		return code
	}
	if path := log.keep(err, code); path != "" {
		errs.Blank()
		errs.Paragraph("", "You can find logs to share with Zoorik support at "+path)
	}
	return code
}

func run(ctx context.Context, args []string, s *session) error {
	if len(args) == 0 {
		printUsage(s.streams.Out)
		return nil
	}

	switch args[0] {
	case "cluster":
		return runCluster(ctx, args[1:], s)
	case "vm":
		return runVM(ctx, args[1:], s)
	case "upgrade":
		return runUpgrade(ctx, args[1:], s)
	case "version", "--version", "-v":
		return runVersion(s.streams)
	case "help", "--help", "-h":
		printUsage(s.streams.Out)
		return nil
	default:
		printUsage(s.streams.Err)
		return usageError("zoorikctl", fmt.Sprintf("%q is not a zoorikctl command.", args[0]))
	}
}

func runCluster(ctx context.Context, args []string, s *session) error {
	if len(args) == 0 {
		printUsage(s.streams.Err)
		return usageError("zoorikctl", "`zoorikctl cluster` needs a verb: `prepare`, `connect`, "+
			"`grant-node-manager` or `disconnect`.")
	}
	switch args[0] {
	case "connect":
		return runConnect(ctx, args[1:], s)
	case "disconnect":
		return runDisconnect(ctx, args[1:], s)
	case "prepare":
		return runPrepare(ctx, args[1:], s)
	case "grant-node-manager":
		return runGrant(ctx, args[1:], s)
	default:
		printUsage(s.streams.Err)
		return usageError("zoorikctl", fmt.Sprintf("`zoorikctl cluster %s` is not a command. The verbs are "+
			"`prepare`, `connect`, `grant-node-manager` and `disconnect`.", args[0]))
	}
}

type commonOptions struct {
	KubeContext string
	Kubeconfig  string
	DryRun      bool
	Yes         bool
}

func commonFlags(set *flag.FlagSet, common *commonOptions) {
	targetFlags(set, common)
	set.BoolVar(&common.DryRun, "dry-run", false, "print the plan and exit")
	set.BoolVar(&common.Yes, "yes", false, "make the planned changes without asking")
	set.BoolVar(&common.Yes, "y", false, "the same as --yes")
}

func targetFlags(set *flag.FlagSet, common *commonOptions) {
	set.StringVar(&common.KubeContext, "kube-context", "", "the kubeconfig context to act on")
	set.StringVar(&common.KubeContext, "context", "", "the same as --kube-context")
	set.StringVar(&common.Kubeconfig, "kubeconfig", "", "kubeconfig file to read")
}

func parseCommon(set *flag.FlagSet, args []string, out, errOut io.Writer, common *commonOptions) (bool, error) {
	set.SetOutput(errOut)
	set.Usage = func() {}
	if err := set.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(out)
			return false, nil
		}
		printUsage(errOut)
		return false, usageError(set.Name(), "That is not a flag zoorikctl understands.")
	}
	if set.NArg() > 0 {
		return false, usageError(set.Name(), fmt.Sprintf("`%s` takes no positional arguments, and was given %q.",
			set.Name(), set.Arg(0)))
	}
	common.KubeContext = strings.TrimSpace(common.KubeContext)
	return true, nil
}

func usageError(command, message string) error {
	return refusal.New(refusal.CodeUsage, message, "Run `"+command+" --help`.")
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `zoorikctl — connect your Kubernetes clusters (Coral) and VMs (Amoeba) to Zoorik, report on a cluster, let Zoorik run its machines, or disconnect it.

USAGE
  zoorikctl cluster prepare [--kube-context=<context>]
  zoorikctl cluster connect --connect-token=<connect-token> --api-region=<region>
                            [--kube-context=<context>] [--dry-run]
                            [--cluster-name=<name>] [--cluster-resource-id=<arm-id|eks-arn>]
                            [--cloud-identity-client-id=<client-id|role-arn>]
                            [--webhook-host-network]
                            [--guard --guard-registry=<registry>]
                            [--snapshot-storage=<account|bucket>]
                            [--audit-workspace=<workspace-id>]
  zoorikctl cluster disconnect [--kube-context=<context>] [--yes] [--dry-run]
  zoorikctl cluster grant-node-manager [--kube-context=<context>] [--cluster-resource-id=<arm-id|eks-arn>]
                                       [--dry-run] [--yes]
  zoorikctl vm connect [--connect-token=<connect-token>] [--api-region=<region> | --api-url=<url>]
                       [--yes] [--dry-run]
  zoorikctl upgrade
  zoorikctl version

  Every cluster command acts on your kubeconfig's current context, as kubectl and helm do, or on the one
  --kube-context (or --context) names, and prints that context, its cluster, API server and
  kubeconfig first. Installed as a kubectl plugin, each command also runs as kubectl zoorik, for
  example kubectl zoorik cluster connect.

PREPARE
  Reads the cluster and changes nothing. It says what provisions the cluster's nodes (node auto
  provisioning, Karpenter, EKS Auto Mode or a cluster autoscaler) and lists each NodePool and node
  class, then reports every node pool's readiness for live migration. connect sets up the machines.

  The readiness report lists, per node pool, the OS image, kernel, container runtime, kubelet, CPU
  series and architecture, and whether live migration can run there: Linux on amd64 or arm64 with
  containerd, whatever the OS image, kernel or containerd release. Windows and Fargate nodes are
  named as unsupported, and nodes on containerd 2.4 or later as live-migration sources only. Once
  the live-migration daemon runs, each node's own proof (the coral.zoorik.com/live-migration node
  annotation) decides, including whether the node is a source only: the CRIU placed at
  /usr/local/bin/criu hashes to the digest the daemon's image carries, and a short-lived Zoorik
  canary process was checkpointed from one pod and restored into a second through Zoorik's
  zoorik-runc runtime there on the node's current CRIU, runc wrapper, containerd and OS image. Where
  the cluster has no node provisioner, pools that are not ready are yours to move by hand; Zoorik
  never changes them.

  --kube-context     The kubeconfig context to report on. Without it, the current context.
  --kubeconfig       Use this kubeconfig file instead of the default resolution.

CONNECT
  Fetches the install this connect token was opened for, shows what it will create and where, asks
  the cluster which cloud it runs on and which cluster it is, and applies it. A cluster whose nodes
  carry azure:// or aws:// provider ids is connected as an Azure or AWS cluster; any other, including
  one with no node yet, as a local cluster, which gets no cloud prices. The control plane learns
  which cluster this is when the agent reports. After applying, it deletes each ClusterRole,
  ClusterRoleBinding, Role and RoleBinding labelled app.kubernetes.io/part-of=zoorik-agent that the
  install no longer contains, such as a grant an earlier release installed, then each such
  ValidatingAdmissionPolicy and binding, then each such Service, ConfigMap, DaemonSet and
  CustomResourceDefinition the install no longer contains, and prints each one. It never deletes
  an object the agent's chart owns.
  Afterwards the agent follows each Zoorik release on its own: it moves its own images and
  applies its CRDs and roles, bounded by the admission policies zoorik-agent-release and
  zoorik-agent-release-images. It never widens a permission; a release that needs one waits for
  the next connect.

  The install carries the agent, the workload autoscaler's Recommendation resources, a pod
  webhook that sizes pods as they are created, and the lock on Zoorik's node pools and the
  copy-first gate, which act only where Zoorik runs the machines; everything it changes on your own
  objects is released on disconnect. The webhook and the gate fail open, so neither blocks a pod
  while it cannot answer.
  The connect token decides the organisation and whether live migration is installed; the install
  grants the agent what both engines need to act, and the console's policies, modes and engine
  switches decide what it actually does. Every object is applied as rendered.
  On an agent the coral-agent chart installed (with Helm, Terraform, the AKS app or the EKS add-on:
  the agent container's CORAL_AGENT_INSTALLED_BY names the route, or Helm's metadata is on its
  objects), connect applies only the node-manager grant, which the chart does not ship, and changes
  and deletes no object the chart owns: one with Helm's metadata, or one zoorikctl never applied.
  Guard and Threats are as the chart installs them, whatever the connect token says, and --guard is
  set aside when the chart has Guard off. --cluster-resource-id, --cloud-identity-client-id and
  --webhook-host-network are the chart's own values there. When the agent's service account names
  another identity, or the agent another cluster resource, than the ones connect finds, connect
  prints what to set, the way the route takes it: serviceAccount.azureClientId=<client id> and
  clusterResourceId=<id> as chart values (on Terraform, in the module's chart install), the managed
  identity in the AKS app's form, or the EKS add-on's service account role; on EKS, when EKS Pod
  Identity hands the agent its role and the service account still names an IRSA role, the
  eks.amazonaws.com/role-arn annotation to take out (on the EKS add-on, the role to clear). The
  agent restarts once when it takes the change.
  Before applying, it reads the cluster and adapts the install: it refuses Kubernetes older than
  1.30 and a cluster whose nodes are all neither amd64 nor arm64; on OpenShift it leaves the pods'
  user and group to OpenShift; and it sizes the agent's and the webhook's memory by the cluster's pod
  count. A cluster with no node yet is installed as rendered, and the agent starts on the first node
  that joins. After applying, it waits up to 3 minutes for the agent to start, reporting an image
  that cannot be pulled or a container that keeps restarting, then waits for the webhook and probes
  it through the API server.

  --connect-token    The connect token (zoorik_v1_...) from the Connect dialog. Required.
  --api-region       Which control plane to ask. Default "us".
  --api-url          A control plane address, instead of --api-region. For development.

  --kube-context     The kubeconfig context to install into. Without it, the current context.
  --kubeconfig       Use this kubeconfig file instead of the default resolution.
  --cluster-name     The name the console shows for this cluster. Defaults to the kubeconfig's
                     cluster entry. An AKS cluster whose node resource group is the managed
                     MC_<resource-group>_<name>_<region> one is shown under its AKS name instead.
  --cluster-resource-id
                     The cluster's own id at its cloud: an AKS managed cluster's ARM id,
                     /subscriptions/<subscription>/resourceGroups/<resource-group>/providers/
                     Microsoft.ContainerService/managedClusters/<name>, or an EKS cluster's ARN,
                     arn:aws:eks:<region>:<account>:cluster/<name>. The console shows the
                     cluster's project (resource group) and cloud name from it; an AKS cluster
                     with a custom node resource group needs it for that. Checked against the
                     nodes before anything is applied. A later run keeps it, after checking it
                     against the nodes again.
  --cloud-identity-client-id
                     The identity the agent removes drained machines with: an Azure user-assigned
                     managed identity's client id (a GUID), or an IAM role ARN for IRSA. It is
                     written to the agent's service account's azure.workload.identity/client-id
                     or eks.amazonaws.com/role-arn annotation. A later run keeps it.

  Machines. The connect token carries the Connect dialog's Node optimization switch. On AKS or EKS
  with Node optimization on, connect reads the cluster with your own az or aws sign-in before it
  installs, prints one plan with every command, and makes the changes. Zoorik sets up its own node
  pool, zoorik, and decides its machine types, spot and when idle machines go; node auto
  provisioning, Karpenter or EKS Auto Mode starts, replaces and removes its machines. Zoorik then
  empties every other pool onto zoorik, one machine at a time, each app's new copy first. The AKS
  system pool keeps one machine. No pool is deleted, and disconnect puts every pool back. With Node
  optimization on, connect:
    1. grants one cloud permission: read the pools and the machine offers, and remove machines.
       AKS   turns on workload identity and the OIDC issuer if they are off; creates the managed
             identity zoorik-agent-<cluster> with the federated credential zoorik-agent for
             zoorik-agent/zoorik-agent; defines the role "Zoorik Node Manager v1" (read the cluster,
             its agent pools and machines and its own permissions there; delete machines) and assigns
             it on this cluster only; defines the read-only role "Zoorik Machine Offer Reader v2"
             (read the machine sizes on offer, the compute quotas and their use and spot placement
             scores, and ask Azure Policy whether a size is allowed) and assigns it on the
             subscription, the only scope Azure offers it at. It removes the identity's
             "Zoorik Node Removal v1" and "v2" assignments on the cluster, and its
             "Zoorik Spot Quota Reader v1" and "Zoorik Spot Capacity Reader v1" assignments with
             those roles' definitions.
       EKS   creates the IAM role zoorik-agent-<cluster> (zoorik-agent-<cluster>-<region> when
             another cluster holds that name) whose inline policy ZoorikNodeRemoval-<cluster>-<hash>
             may describe Auto Scaling groups, instances and their volumes, the instance types on
             offer and the zones; read spot placement scores and every vCPU class's on-demand and
             spot quota; check its own grant and Karpenter's role (the controller's role, or the
             cluster role on EKS Auto Mode) with a policy simulation; and terminate an instance only
             in a group tagged for this cluster, bound with EKS Pod Identity.
    2. installs the agent, and writes the ConfigMap zoorik-connect-record in zoorik-agent: whether
       Node optimization is on, any blocker, how every pool is, for disconnect, and on EKS
       Karpenter's role as provisionerRole. A later connect keeps the pool values written with Node
       optimization on, and a later connect with it on adds the pools made since.
    3. AKS   turns the cluster autoscaler off on each autoscaled pool (the pool keeps its machines),
             then turns node auto provisioning on without its built-in pools
             (--node-provisioning-default-pools None).
       EKS   installs Karpenter `+cloud.DefaultKarpenterVersion+` where neither Karpenter nor EKS Auto Mode runs: its
             controller runs on Fargate (the profile karpenter) and signs in through IRSA. It stops
             the cluster autoscaler (the ValidatingAdmissionPolicy zoorik-no-cluster-autoscaler, 0
             replicas, the old count in coral.zoorik.com/replicas-before-karpenter) and sets each
             node group's and Auto Scaling group's minimum to 0. The node group that runs Karpenter
             keeps its minimum.
    4. waits until NodePool zoorik (and zoorik-system on AKS) is Ready, the copy-first gate holds
       and the agent has checked the apps, then switches off the built-in pools:
       --node-provisioning-default-pools None on AKS, an empty compute config on EKS Auto Mode. A
       built-in pool stays on while an app is pinned to it, or can't move off its machines without
       stopping (one copy that Zoorik can't add a second to); on AKS both stay on, as AKS switches
       them off only together. Once there is no such app, the next connect switches it off.
  With Node optimization off, connect installs the agent without the node-manager grant and changes
  nothing in the cloud; it only reads it to find the cluster your sign-in matches. On AKS, kubenet,
  another network plugin, Calico, a service principal, Windows pools, IPv6-only, a Basic Load
  Balancer in a custom VNet or a dynamic pod subnet stops node auto provisioning: connect prints it
  and its fix, changes nothing, and the cluster autoscaler stays. Each step is checked first, so
  running connect again changes nothing that is in place and carries on where a run stopped.
  --cloud-identity-client-id leaves out the cloud permission. A local cluster has no machine setup.
  An identity or role tagged zoorik-created-by=terraform is the Terraform module's: connect adds,
  changes and removes none of its rights or its pod identity association, and names each it lacks;
  on EKS a Karpenter role the module does not check with the module input karpenter_role_arns.

  Live migration. A connect token opened with live migration adds the live-migration daemon:
  DaemonSet zoorik-lm-daemon in the namespace zoorik-lm, a privileged pod on
  each Linux node (not on Fargate, EKS Auto Mode or virtual nodes). It places a static CRIU Zoorik
  builds from pinned upstream source at /usr/local/bin/criu and Zoorik's runc wrapper at
  /usr/local/bin/zoorik-runc, adds a second runtime, zoorik-runc, to containerd and restarts
  containerd to load it (no packages are installed), and can checkpoint and restore containers.
  Each node proves itself before it is used: a short-lived canary process in the
  zoorik-lm namespace is checkpointed from one pod and restored into a second, at
  daemon start and again when the node's CRIU, runc wrapper, containerd or OS image changes (a
  failed proof is retried after about 1 to 36 minutes). Connect prints what
  it does before anything is applied. A later connect whose token was opened without it removes the
  daemon, its grants and its namespace; RuntimeClass zoorik-runc, its node annotations and what the
  daemon placed on the nodes stay.

  Guard. Guard finds known flaws in the images your pods run and, when you let it, fixes them: it
  patches a flawed image, pushes the patched copy to a registry you own, and moves one of the app's
  pods onto it first. Only if that pod passes Guard's check do the rest follow; if it fails, Guard
  goes back by itself. Image contents stay with you; Zoorik gets only the image names and what
  Guard finds. The connect token carries the Connect dialog's Guard switch. With Guard on, the
  agent gets the right to run Guard's scan and patch pods in the namespace zoorik-guard, at the
  privileged Pod Security level as the patch pods build images there, to create a pod as a dry
  run, to evict and delete pods, and to list PodMonitors and ServiceMonitors (in
  monitoring.coreos.com, and azmonitoring.coreos.com for Azure managed Prometheus) and Flagger
  canaries. Patch turns on once you pick the registry for patched images in the console. In the
  cloud, the agent's identity may read this cluster and pull images from the registries your
  running pods' images come from: on AKS the custom role "Zoorik Cluster Reader v1" (read the
  cluster, nothing else) on this cluster only and the role AcrPull on each such Azure container
  registry, on EKS an inline policy that may describe this cluster and read those ECR
  repositories.
  --guard            Also let the agent's identity push to --guard-registry: on AKS the role
                     AcrPush on it, on EKS the right to create repositories and push images under
                     guard/ in it. It needs Guard on.
  --guard-registry   The registry picked for patched images in the console, one the cluster
                     already pulls from: an Azure container registry, <name>.azurecr.io[/path],
                     or an ECR registry, <account>.dkr.ecr.<region>.amazonaws.com[/path].
                     Patched images go under <registry>/guard/. On AKS and EKS, before it
                     changes anything, connect checks with your az or aws sign-in that the nodes
                     pull from it, and stops when they do not: on AKS their kubelet identity, or
                     a group it is in, holds a role on it that may pull (az aks update
                     --attach-acr <registry> gives one), or the registry allows anonymous pull;
                     on EKS it is a registry of the cluster's account that its pods already pull
                     from. When that cannot be read, connect goes ahead, gives Guard no push
                     access and removes none, and says why. On any other cluster connect
                     cannot check it, so Guard does not patch.
  With Guard on, connect sets up the cloud access with your own az or aws sign-in, creating the
  agent's identity as for the machines when it is not there yet, prints every command, and makes
  the changes. The AKS assignments carry the description "Zoorik Guard for <cluster id>"; the EKS
  policy is ZoorikGuardRegistry-<cluster>-<hash>. On an identity or role the Terraform module
  made, connect changes none of its rights and names each registry they lack with the module
  input that adds it, app_registries or guard_registry.
  --cloud-identity-client-id leaves out Guard's cloud access: give that identity the access
  yourself. A later connect with Guard off removes Guard's grants and deletes the namespace
  zoorik-guard. Guard's cloud access stays until disconnect, except what a later connect removes:
  its push access, as below, its read of the audit logs (see Threats) and its add-only access to
  the snapshot storage (see Containment). On an identity or role zoorikctl made, for an agent
  zoorikctl installed, once connect has restarted the agent and the agent runs, a connect with a
  checked --guard-registry removes Guard's push to every other registry, and on AKS one with
  Guard off removes it from all of them; any other connect leaves it, as it does not know the
  registry the console names. On AKS connect removes Guard's AcrPush with your az sign-in; on EKS
  it takes that push out of Guard's policy with your aws sign-in, and the policy keeps it until
  then. What connect cannot read stays, and so does what the cloud refuses to remove: on AKS
  connect prints the command that removes it, and on EKS the next connect tries again. Patched
  images are never deleted.

  Threats. Threats shows an attack while it happens inside a pod. With Threats on in the Connect
  dialog, under Guard, connect adds the sensor: DaemonSet zoorik-threat-sensor in the namespace
  zoorik-threat-sensor, one pod on each Linux machine. It runs the open-source Tetragon engine with
  the machine's network, its process list read-only and five Linux capabilities, SYS_ADMIN among
  them, and sends the agent only what matches a rule, with secret values in commands blanked. A
  later connect with Threats off removes the sensor, its rights and its namespace.
  Where the cluster keeps audit logs, connect lets the agent read them, read only, so Guard names
  who changed the cluster. On EKS, when the cluster sends its audit logs to CloudWatch, the agent's
  role gets the inline policy zoorik-guard-audit-<cluster>, which may only filter the events of
  /aws/eks/<name>/cluster. On AKS, connect reads the cluster's diagnostic settings for one that
  sends kube-audit or kube-audit-admin to a Log Analytics workspace, and assigns the built-in role
  "Log Analytics Data Reader" on that workspace to the agent's identity, with the description
  "Zoorik Guard for <cluster id>", and removes Guard's assignment on any other workspace. With no
  audit logs Guard sees only the changes it can watch, and the read is removed. A later connect
  with Threats off, and disconnect, remove that inline policy or role assignment.
  --audit-workspace  The resource id of the Log Analytics workspace to read, when the AKS cluster
                     sends its audit logs to several.

  Containment. With Containment on in the Connect dialog, under Threats, Guard can cut a pod off,
  save its snapshot and stop it. The agent may change a pod's labels to cut it off, write network
  policies named zoorik-contained-*, read a pod's logs for its snapshot, and add files to your own
  snapshot storage, which connect makes with your az or aws sign-in, kept 30 days. On AKS: the
  storage account zoorikguard<hash> in the cluster's resource group (HTTPS only, no public access,
  no shared keys), its container snapshots with an unlocked 30-day retention policy that refuses
  to replace or delete a snapshot but lets its append blobs grow, each kept 30 days after its last
  append (a policy already there keeps its period), the lifecycle rule zoorik-snapshots that
  deletes each snapshot 30 days after it was taken, and the custom role "Zoorik Guard snapshot
  writer", which may only add a blob, assigned to the agent's identity on that container with the
  description "Zoorik Guard for <cluster id>". On EKS: the bucket zoorik-guard-snapshots-<hash>
  with all four public access blocks on, its lifecycle rule zoorik-snapshots (expire after 30
  days, and abort an unfinished upload after 1 day), the bucket policy statement
  ZoorikSnapshotsCreateOnly that refuses anyone a write under snapshots/ without If-None-Match,
  and the inline policy zoorik-guard-snapshots-<cluster> on the agent's role, which may only add
  a file under snapshots/ where none of that name is. Guard can't read, replace or delete a
  snapshot, and nothing of it reaches Zoorik. Containment needs AKS or EKS, and
  an identity or role zoorikctl makes: --cloud-identity-client-id and the Terraform module's
  leave it out. A later connect with Containment off, and disconnect, remove that role assignment
  or inline policy; the storage and its snapshots stay and delete themselves after 30 days, or
  once a longer retention policy on the storage ends.
  --snapshot-storage The storage account (AKS) or S3 bucket (EKS) to keep the snapshots in,
                     made when it is missing; without it connect names one from the cluster.

  --webhook-host-network
                     Run the pod webhook on the nodes' host network, listening on port 10263,
                     for a control plane that cannot reach pod IPs (EKS with an overlay CNI, some
                     hosted control planes). It sets the zoorik-agent namespace's Pod Security
                     level to privileged, so it is never a default: connect suggests it when its
                     probe times out. Not supported on OpenShift.

  --dry-run          Read the cluster and the cloud, print the cloud plan with every command it
                     would run and the exact agent setup that would be applied, and exit. Nothing
                     is changed. The grants a connect would delete are not listed; it prints the
                     commands that list them.

  --verbose, -v      Print everything connect reads and does: the configuration, each Azure or AWS
                     command, the objects it removes and the apps that keep a built-in pool on.
                     Without it, connect prints only what you need to read or act on.

DISCONNECT
  Takes the cluster off Zoorik and hands back what Zoorik changed, with your own credentials. It
  first reads the cluster and the cloud, changing nothing, and prints its three steps. It asks one
  question, only when zoorikctl left Zoorik's access in the cloud: "Remove Zoorik's access to
  <cluster> in the cloud, with <sign-in>? [Y/n]". Enter answers yes. When nothing of Zoorik's is
  left in the cluster or the cloud, it changes nothing. Otherwise, in order, it:
    1. tells Zoorik, with the agent's key, that the cluster is leaving, so Zoorik stops every
       machine change on it. If Zoorik cannot be reached, it stops here and changes nothing. Then,
       without asking, with your own az or aws sign-in, it puts each node pool back as the
       ConfigMap zoorik-agent/zoorik-connect-record holds it. On AKS: each pool's machine count,
       with its cluster autoscaler off, since AKS refuses the autoscaler while Node Auto
       Provisioning is on (while it is off, the autoscaler comes back on with its range from
       connect); and Node Auto Provisioning's built-in pools default and system-surge
       back on, when they were on at connect or connect turned Node Auto Provisioning on. On EKS:
       each node group's and Auto Scaling group's minimum, maximum and desired size (a larger
       desired size now is kept, up to that maximum), and EKS Auto Mode's built-in pools, with the
       node role connect noted. A pool gone since connect, or whose autoscaler is on, is left
       as it is. It deletes the ValidatingAdmissionPolicy zoorik-no-cluster-autoscaler and its
       binding, and scales each cluster autoscaler Deployment connect stopped back to the replicas
       in its coral.zoorik.com/replicas-before-karpenter annotation, if it is still at 0. While
       Zoorik's NodePools exist, it waits until every pool it put back has its machines Ready and
       every built-in NodePool it turned back on is Ready;
    2. asks Zoorik, with the agent's key, to delete its NodePools zoorik and zoorik-system and
       their node class. The agent deletes them, node auto provisioning removes their machines,
       and the copy-first gate starts each app's new copy on your pools first. It waits until both
       NodePools and every NodeClaim of theirs are gone;
    3. tells Zoorik that the cluster leaves the console; Zoorik revokes the cluster's keys. It
       scales the zoorik-agent Deployment to 0 and waits for its pods to stop. It deletes the
       ValidatingWebhookConfiguration zoorik-agent-eviction-gate (the copy-first gate) and the
       zoorik-agent-webhook MutatingWebhookConfiguration, so new pods start at their own sizes,
       and scales its Deployment to 0. It deletes the roles, bindings and admission policies
       labelled app.kubernetes.io/part-of=zoorik-agent, the lock on Zoorik's NodePools and Guard's
       grants among them, and the namespaces zoorik-lm, zoorik-threat-sensor and zoorik-guard.
       It hands back what Zoorik changed on your objects, each field only if it is still as Zoorik
       left it: the
       bounds and metrics of HorizontalPodAutoscalers, the bounds of KEDA ScaledObjects, the
       update mode of VerticalPodAutoscalers, a replica Zoorik added for a rollout or a move, its
       notes on your workloads, and its taints, cordons, pins and notes on your nodes. A
       HorizontalPodAutoscaler Zoorik created is held at its current replicas and deleted. It
       deletes the Recommendation and ActionRequest definitions with their records. On a yes, with
       your own az or aws sign-in, it removes what zoorikctl created for the cloud permission. On
       AKS: the "Zoorik Node Manager v1", "Zoorik Node Removal v2" and "v1" assignments on the
       cluster; the "Zoorik Machine Offer Reader v2", "Zoorik Spot Quota Reader v1" and
       "Zoorik Spot Capacity Reader v1" assignments of the agent's identity on the subscription;
       the federated credential and the managed identity zoorik-agent-<cluster>, only when
       zoorikctl created that identity; the seven roles, unless something else is still assigned
       them or your sign-in may not delete them; and Guard's "AcrPull", "AcrPush", "Zoorik
       Cluster Reader v1" and "Zoorik Guard snapshot writer" assignments described "Zoorik Guard
       for <cluster id>". On EKS: the inline policies ZoorikNodeRemoval-<cluster>-<hash>,
       ZoorikGuardRegistry-<cluster>-<hash> and zoorik-guard-snapshots-<cluster>, and the pod
       identity association and the IAM role
       zoorik-agent-<cluster>, only when zoorikctl created that role.
       An identity or role zoorikctl did not create keeps everything else it holds. Last, it
       uninstalls the agent's Helm release, if it has one, and deletes the zoorik-agent namespace.
  When for 20 minutes the machines of step 1 get no closer to Ready, or in step 2 no NodePool,
  machine or pod leaves Zoorik's pools, the run stops and names what waits and why: for a pod
  that cannot leave, its PodDisruptionBudget, its karpenter.sh/do-not-disrupt annotation or its
  newest warning.
  If the connect record is gone, the node pools cannot be put back: the run names each pool with
  its machine count and leaves the counts to you, and Zoorik's NodePools stay, for you to delete
  once your apps run on your own pools. They stay too when the agent or its key is not on the
  cluster, or the agent no longer has the right to delete them, after a connect with Node
  optimization off.
  The zoorik-agent namespace stays while Zoorik could not be reached or the cloud changes are not
  undone: it holds the key and the settings a rerun needs, and the connect record until the node
  pools are back. Running the same command again resumes where a run stopped.
  These stay: Node Auto Provisioning or Karpenter, workload identity and the OIDC issuer on AKS, the
  Pod Identity Agent on EKS, the sizes and notes Zoorik set on pods that were not restarted (until
  those pods are replaced) and, where the live-migration daemon ran, the runtime and files the
  daemon placed on the nodes and RuntimeClass zoorik-runc (a Helm uninstall deletes it), and the
  images Guard patched, in your registry. Pods a live move restored keep running on that runtime
  until they are replaced, so remove those only after those pods are gone.

  --kube-context     The kubeconfig context to disconnect. Without it, the current context.
  --yes, -y          Answer yes to the cloud question without asking.
  --kubeconfig       Use this kubeconfig file instead of the default resolution.
  --dry-run          Read the cluster and the cloud, print the plan, and exit. Nothing is changed.

  Exit codes: 0 disconnected, or nothing of Zoorik's was left; 4 Zoorik could not be reached or
  was not told; 6 your credentials may not make a change; 8 the run stopped, the cloud could not
  be read, a cloud change failed, or the connect record is gone; 10 the cloud question was
  answered no, or there was no terminal and no --yes.

GRANT-NODE-MANAGER
  Grants connect's cloud permission for a cluster that is already connected, with no connect token:
  read the pools and the machine offers, and remove machines. It reads the cluster and your own az
  or aws sign-in, prints every change, and asks "Let Zoorik read the pools and remove machines in
  <cluster>, with <sign-in>? [Y/n]"; Enter answers yes. It then binds the identity to the installed
  agent (the azure.workload.identity/client-id or eks.amazonaws.com/role-arn annotation of its
  service account; EKS Pod Identity needs neither) and restarts the agent so its credentials are
  injected. On an agent the coral-agent chart installed it changes nothing in the cluster but the
  connect record, and prints the identity and cluster resource to set, as connect does. On EKS it
  writes Karpenter's role to the connect record as provisionerRole. Running it again changes
  nothing. A local cluster has no machine to remove, so nothing is set up there.

  --kube-context     The kubeconfig context. Without it, the current context.
  --kubeconfig       Use this kubeconfig file instead of the default resolution.
  --cluster-resource-id
                     The AKS cluster's ARM id or the EKS cluster's ARN, when neither the nodes nor
                     the installed agent name it. It must be the cluster the context reaches (its
                     API server or its nodes are compared), and the agent's configuration is
                     corrected to it.
  --dry-run          Read the cluster and the cloud, print the plan with every command, and exit.
  --yes, -y          Make the changes without asking. With no terminal they are made only with --yes.

VM CONNECT
  Connects the Linux VM it runs on to Zoorik Amoeba. Run it on the VM itself, as yourself, for
  example over SSH. The console's Connect a VM dialog prints two lines: the zoorikctl install, and
  this command with --connect-token and --api-region. In order it:
    1. checks, changing nothing, that this is an Azure VM or an AWS EC2 instance running Linux with
       systemd and at least one data disk, and on AWS that its EBS volumes are NVMe devices (an
       instance type built on the Nitro System). Anything else stops here, with exit code 11;
    2. fetches the setup the connect token was opened for, without spending the token, and names
       the organisation the VM connects to;
    3. reads, with your own az or aws sign-in, what Zoorik may already do with this VM's data
       disks, prints each missing change with its exact command, and asks "Let Zoorik change this
       VM's data disks, with <sign-in>? [Y/n]"; Enter answers yes;
    4. runs sudo -v, so that a refused sudo stops the run before the connect token is spent;
    5. registers the VM with the identity document its cloud signs for it, which spends the
       connect token. Run again on the same VM, it reconnects the VM with a new agent key;
    6. writes the agent's key and settings to /etc/amoeba-agent.env (mode 0600, owner root), then
       runs the agent's install script as root: Java 17 if it is missing; the agent and its
       systemd service amoeba-agent, which systemd restarts whenever it stops; the timer
       amoeba-agent-watchdog, which restarts the agent when it has not reported for 5 minutes; a
       health check; and a rollback to the previous version if the new one does not start;
    7. makes the changes you agreed to, and checks that each one is in place;
    8. waits up to 3 minutes for the agent's first report and for Zoorik to confirm its access,
       then prints the VM's name and the console link.
  sudo is used only to write that file and run the install script. Started as root with sudo, it
  runs az and aws as the user who ran sudo, so they use that user's sign-in. Afterwards the agent
  upgrades itself to each Zoorik release with the same install script, health check and rollback.
  An image made from a connected VM carries its agent: on a VM created from that image, the agent
  refuses to start until zoorikctl vm connect runs there.

  What Zoorik is granted, and only after you agree:
    Azure  Zoorik's app is added to your Microsoft Entra directory, the first time only. Two custom
           roles are defined in the VM's subscription: "Zoorik Amoeba VM Disks v1 <subscription>"
           (read the resource group and its VMs, attach and detach their data disks, create,
           resize, snapshot and delete disks and snapshots, and read disk encryption sets) and
           "Zoorik Amoeba Catalog Reader v1 <subscription>" (read VM sizes, disk SKUs and region
           names, and query resources, with results limited to what Zoorik may read). The VM's
           resource group is tagged zoorik-amoeba-org=<organisation>, which binds the group to your
           organisation. The disk role is assigned to Zoorik's app on that resource group, and on
           each disk encryption set in another group that the VM's data disks use; the catalog role
           on the subscription. One assignment covers every VM in the group. A data disk in another
           resource group is outside the grant, and Amoeba leaves it alone. Making these changes
           takes Owner on the subscription, or User Access Administrator on it with Tag
           Contributor on the group, and, the first time, an Entra role that may add apps.
    AWS    The IAM role ZoorikAmoeba-<instance-id>, which only Zoorik's AWS account may assume, and
           only with your organisation's id as the ExternalId. Its inline policy
           ZoorikAmoebaVmDisks lets Zoorik list the account's instances, volumes and snapshots
           (IAM cannot narrow EC2's describe calls), attach and detach volumes on this instance,
           and create, change, snapshot and delete only the volumes and snapshots tagged
           zoorik-amoeba-vm=<instance-id>. The instance's data volumes get that tag; the root
           volume never does. A volume attached later is outside the grant until a rerun tags it.
  Each change is checked first, so running it again changes nothing that is in place. If az or aws
  is missing, is not signed in or cannot see the VM's subscription or account, if you answer no,
  or if there is no terminal and no --yes, the VM still connects, and zoorikctl prints the same
  changes as one block of commands to paste into Azure Cloud Shell or AWS CloudShell, or to give
  to someone who may make them. Until they run, the console shows the VM as Waiting for
  permission: its metrics are collected, and no migration starts.

  --connect-token    The connect token (zoorik_v1_...) from the Connect a VM dialog. Required.
  --api-region       Which control plane to ask, as the Connect a VM dialog prints it: "us" is
                     https://app.zoorik.com/amoeba and "lab" is https://lab.zoorik.com/amoeba.
                     Default "us".
  --api-url          Zoorik Amoeba's address, instead of --api-region. For development. The
                     console link printed at the end is the control plane's address followed by
                     /overview.
  --yes, -y          Make the cloud changes without asking. With no terminal and no --yes, the VM
                     connects without them.
  --dry-run          Check the VM, fetch the setup, print the plan and the block of commands, and
                     exit. Nothing is changed, sudo is not used, and the connect token is not spent.

  Exit codes: 0 connected, or connected while the cloud still applies the access; 3 the connect
  token is spent, expired or cut short; 4 the control plane could not be reached, could not prove
  this VM's identity, or is running a migration step on it; 6 sudo was refused, or your sign-in
  may not make a change (the block is printed); 7 the VM or its resource group belongs to another
  organisation; 8 a cloud change failed (the block is printed), or an existing role of Zoorik's
  name allows something else; 9 the install script failed, or the agent's first report was not seen
  within 3 minutes; 10 connected without the cloud changes (the block is printed); 11 the checks of
  step 1.

UPGRADE
  Upgrades zoorikctl to its latest release, the way it was installed, and prints each step. It asks
  GitHub which release is the latest; when this one is, it says so in one line and changes nothing.
  Otherwise, for a zoorikctl installed with:
    Homebrew   it refreshes the getzoorik/tap tap only, then runs brew upgrade
               getzoorik/tap/zoorikctl with the Homebrew zoorikctl is in;
    Krew       it runs kubectl krew upgrade zoorik;
    Scoop      it prints scoop update zoorikctl for you to run, as Scoop does not replace a program
               while it runs;
    anything else, such as the get.zoorik.com installers or a binary downloaded by hand,
               it downloads the release's archive for this machine, checks it against the
               release's checksums.txt and, when cosign is installed, that Zoorik's release
               workflow signed that file, then replaces zoorikctl in its folder once the new one
               runs. When you may not write to that folder, it changes nothing: run it again with
               sudo, or on Windows from an administrator terminal.
  It says zoorikctl is upgraded only once the new one reports the new release; when Homebrew or
  Krew does not offer that release yet, it says so and nothing is changed. What Homebrew, Krew and
  cosign print goes only to the log zoorikctl names when a step fails. A development build has no
  release to upgrade from. cluster connect and cluster disconnect print one line when a newer
  release is out.

  Exit codes: 0 upgraded, or already the latest release; 4 the latest release could not be found
  or downloaded, or Homebrew or Krew does not offer it yet; 6 zoorikctl may not write to its
  folder; 8 the upgrade stopped, or the download did not match its checksum or signature, or does
  not run on this machine; 10 installed with Scoop: run the command it prints; 11 a development
  build.

EXIT CODES
  0 connected   2 usage        3 credential     4 control plane   5 kubeconfig
  6 permission  7 wrong cluster
  8 apply refused, or a cloud plan blocked or stopped
  9 applied but agent did not start
  10 cloud changes not agreed to: the question was declined, or with no terminal --yes was not given
                (7 also refuses Kubernetes older than 1.30, a cluster whose nodes are all neither
                amd64 nor arm64, and a --cluster-resource-id that names another cluster)
  11 not supported: vm connect runs only on an Azure or AWS Linux VM with systemd and a data disk

`)
}
