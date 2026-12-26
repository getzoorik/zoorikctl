<p align="center">
  <img alt="Zoorik. Unified Kubernetes Infrastructure Optimization." src=".github/brand/zoorik-banner-2560x640.jpg" width="100%">
</p>

# zoorikctl

`zoorikctl` connects a Kubernetes cluster to [Zoorik Coral](https://zoorik.com/coral), Zoorik's
Kubernetes optimization. It reads the cluster, installs the Zoorik agent, lets Zoorik run the cluster's
machines if you agree, and takes its install out again on disconnect. It also connects a Linux VM on
Azure or AWS to Zoorik Amoeba, Zoorik's block storage optimization. It is open source, so you can read
exactly what it does before you run it.

## Install

| | |
|---|---|
| macOS | `brew tap getzoorik/tap && brew trust getzoorik/tap && brew install zoorikctl` or `curl -fsSL https://get.zoorik.com/macos \| sh` |
| Linux | `curl -fsSL https://get.zoorik.com/linux \| sh` |
| Windows | `scoop bucket add getzoorik https://github.com/getzoorik/scoop-bucket && scoop install zoorikctl` or `irm https://get.zoorik.com/windows.ps1 \| iex` |

`zoorikctl upgrade` upgrades it to the latest release the way it was installed.

Binaries for macOS, Linux and Windows on amd64 and arm64 are on the
[Releases](https://github.com/getzoorik/zoorikctl/releases) page.

Every installer checks the archive against the release's `checksums.txt` before it writes anything.
When `cosign` is installed, it also checks that `checksums.txt` was signed by Zoorik's release
workflow. To check a release by hand:

```sh
cosign verify-blob checksums.txt \
  --signature checksums.txt.sig \
  --certificate checksums.txt.pem \
  --certificate-identity-regexp '^https://github.com/getzoorik/(coral/\.github/workflows/zoorikctl-release|zoorikctl/\.github/workflows/release)\.yaml@refs/heads/main$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

This command matches every release from v0.4.2 on. Up to v0.4.4, releases were built outside this
repository; from the next release on, they are built here by
[`release.yaml`](.github/workflows/release.yaml).

## Use it

The Connect dialog in the Zoorik console prints the command to run, with a one-time connect token:

```sh
zoorikctl cluster connect --connect-token=<token> --api-region=us
```

To connect a VM, run the two lines from the console's Connect a VM dialog on the VM itself:

```sh
curl -fsSL https://get.zoorik.com/linux | sudo sh
zoorikctl vm connect --connect-token="<token>" --api-region="us"
```

| Command | What it does |
|---|---|
| `zoorikctl cluster prepare` | Reads the cluster, says what adds its nodes, and reports whether each node pool is ready for live migration. It changes nothing. |
| `zoorikctl cluster connect` | Installs the Zoorik agent with the install the connect token was opened for, and lets Zoorik run the cluster's machines when the token has Node optimization on. |
| `zoorikctl cluster grant-node-manager` | Grants the cloud permission to read the pools and the machine offers, and remove machines, for a cluster that is already connected. |
| `zoorikctl cluster disconnect` | Puts your node pools back, has Zoorik remove its own, undoes what Zoorik changed and removes the install. |
| `zoorikctl vm connect` | Connects the Linux VM it runs on to Zoorik Amoeba: installs the Amoeba agent and, if you agree, gives Zoorik access to the VM's data disks. |
| `zoorikctl upgrade` | Upgrades zoorikctl to the latest release the way it was installed: with Homebrew or Krew, by printing the command for Scoop, or by downloading the release, checking it and replacing the binary in place. |
| `zoorikctl version` | Prints the version. |

Every cluster command acts on your kubeconfig's current context, or on `--kube-context` (or `--context`, as
in kubectl), and prints that context first. `--dry-run` prints the full plan, with every command it would run, and changes nothing.
Every change is printed before it is made, and nothing in your cloud account changes until you say yes
(or pass `--yes`), except that `connect` sets up the machines when the connect token has Node
optimization on and Guard's cloud access when it has Guard on, and `disconnect` puts your node
pools back as connect found them, without asking. Run `zoorikctl --help` for every flag and exit code.

## What it changes

### In the cluster

`connect` applies the install it downloads from Zoorik, as rendered:

- the namespace `zoorik-agent`, with the agent, a pod webhook that sizes pods as they are created, and
  the copy-first gate, which lets a pod leave a machine only once its app's new copy is Ready. Both
  fail open, so neither blocks a pod while it cannot answer;
- the admission policy `coral-pool-lock`, which lets only the agent change Zoorik's own node pools;
- the `Recommendation` and `ActionRequest` resource definitions, and the roles the agent needs, all
  labelled `app.kubernetes.io/part-of=zoorik-agent`;
- two admission policies, `zoorik-agent-release` and `zoorik-agent-release-images`, that bound how the
  agent updates itself. It never widens its own permissions;
- only when the connect token was opened with live migration: the DaemonSet
  `zoorik-lm-daemon` in the namespace `zoorik-lm`, with the RuntimeClass
  `zoorik-runc`. It is privileged. On each Linux node (not Fargate, EKS Auto Mode or virtual
  nodes) it places a static CRIU at `/usr/local/bin/criu` and
  Zoorik's runc wrapper at `/usr/local/bin/zoorik-runc`, records the node's runc at
  `/etc/zoorik/runc-real`, rewrites `/etc/containerd/config.toml` with a second runtime,
  `zoorik-runc` (the file's comments are not kept), restarts containerd to load it, and removes
  `/etc/criu/runc.conf` where it holds only `tcp-established` or `tcp-close`. It installs no packages;
- only when the connect token has Threats on: the DaemonSet `zoorik-threat-sensor` in the namespace
  `zoorik-threat-sensor`, one pod on each Linux machine, which shows an attack while it happens
  inside a pod. It runs the open-source Tetragon engine with the machine's network, its process list
  read-only and five Linux capabilities, `SYS_ADMIN` among them, and sends the agent only what
  matches a rule, with secret values in commands blanked. A later connect with Threats off removes it.
- only when the connect token has Containment on: the rights to change a pod's labels to cut it off,
  to create and delete the network policies `zoorik-contained-*` and to read a pod's logs for its
  snapshot, and the ConfigMap `zoorik-agent-guard-containments`, where the agent keeps each
  containment it runs.

On an agent installed from the `coral-agent` chart (with Helm, Terraform, the AKS app or the EKS
add-on), `connect` applies only the node-manager grant, which the chart does not ship, changes and
deletes none of the objects the chart owns, and Guard and Threats are as the chart installs them. When
the agent's service account names another identity, or the agent another cluster resource, than the ones
`connect` finds, it prints what to set, the way the route takes it: `serviceAccount.azureClientId`
and `clusterResourceId` as chart values, the managed identity in the AKS app's form, or the EKS
add-on's service account role. On EKS, when EKS Pod Identity hands the agent its role and the
service account still names an IRSA role, it says to take the `eks.amazonaws.com/role-arn`
annotation out (on the EKS add-on, to clear the add-on's role).

`zoorikctl` itself asks Zoorik only for the install, and sends nothing about your cluster. The agent
it installs reports to Zoorik once it runs. On EKS, `connect` also pulls the Karpenter Helm chart from
`public.ecr.aws` when it installs Karpenter.

### On a VM

`vm connect` registers the VM with the identity document its cloud signs for it, and with its name,
size, region and OS. It writes the agent's key and settings to `/etc/amoeba-agent.env`, readable by
root only, and runs the agent's install script from Zoorik as root. The script installs Java 17 if it
is missing, the agent as the systemd service `amoeba-agent`, and the timer `amoeba-agent-watchdog`,
which restarts the agent when it stops reporting. If a new version does not start, it rolls back to
the previous one, and the agent upgrades itself the same way. `sudo` is used for nothing else.

### In your cloud account

Cloud changes run through your own `az` or `aws` sign-in. `zoorikctl` never stores a cloud credential.

- **The machines** (`connect`, when the connect token has Node optimization on). Zoorik sets up its
  own node pool, `zoorik`, and empties every other pool onto it, one machine at a time, each app's new
  copy first; the AKS system pool keeps one machine and no pool is deleted. On AKS, `connect` turns the
  cluster autoscaler off on each pool (the pool keeps its machines) and turns on Node Auto
  Provisioning without its built-in pools. On EKS, it installs Karpenter where neither Karpenter nor
  EKS Auto Mode runs, with its controller on Fargate signed in through IRSA; stops the cluster
  autoscaler with an admission policy that refuses it coming back; and sets each node group's minimum
  to 0, except the group that runs Karpenter. Once `zoorik` is Ready and the agent has checked the
  apps, it switches off the built-in pools, unless an app is pinned to one or can't move off its
  machines without stopping. It writes how every pool was to the ConfigMap `zoorik-connect-record`,
  which `disconnect` uses to put them back. Where Node Auto Provisioning cannot run (for example
  kubenet or Calico on AKS), `connect` says why and changes nothing.
- **The cloud permission** (`connect` with Node optimization on, or `grant-node-manager`): read the pools and the
  machine offers, and remove machines. On AKS: it turns on workload identity and the OIDC issuer if
  they are off, and creates a managed identity `zoorik-agent-<cluster>` with the custom role
  "Zoorik Node Manager v1" on this cluster only and the read-only role
  "Zoorik Machine Offer Reader v2" on the subscription (the machine sizes on offer, the compute
  quotas and their use, spot placement scores, and whether Azure Policy allows a size). A re-connect
  removes the older "Zoorik Spot Quota Reader v1" and "Zoorik Spot Capacity Reader v1". On EKS: an
  IAM role `zoorik-agent-<cluster>` whose policy may describe Auto Scaling groups, instances and
  their volumes, the instance types on offer and the zones, read spot placement scores and every
  vCPU class's on-demand and spot quota, check its own grant and Karpenter's role (the controller's
  role, or the cluster role on EKS Auto Mode), and terminate an instance only in this cluster's
  groups, bound with EKS Pod Identity. On EKS, `connect` and `grant-node-manager` write Karpenter's
  role to `zoorik-connect-record` as `provisionerRole`; the agent checks the customer's rules against it.
- **Guard's access** (`connect`, when the connect token has Guard on), with the same identity or role:
  read this cluster only, and pull from the registries your pods' images come from. On AKS: the custom
  role "Zoorik Cluster Reader v1" on the cluster, `AcrPull` on each such registry and, with `--guard`,
  `AcrPush` on `--guard-registry`, each described `Zoorik Guard for <cluster id>`. On EKS: the inline
  policy `ZoorikGuardRegistry-<cluster>-<hash>`, which may describe the cluster, read those ECR
  repositories and, with `--guard`, push under `guard/` in `--guard-registry`. Before it changes
  anything, `connect` checks that the cluster's nodes pull from `--guard-registry`, and stops when
  they don't: on AKS the kubelet identity, or a group it is in, holds a role on it that may pull
  (`az aks update --attach-acr` gives one), or the registry allows anonymous pull; on EKS it is an
  ECR registry of the cluster's account that the pods already pull from. When that can't be read,
  `connect` goes ahead, gives Guard no push access and removes none, and says why. From an identity
  or role it made, on an agent it installed, once it has restarted the agent and the agent runs, a
  later `connect` with a checked `--guard-registry` removes Guard's push to every other registry,
  and on AKS one with Guard off removes it from all of them; any other `connect` leaves it. What the
  cloud refuses to remove stays: on AKS `connect` prints the command for your cloud admin, and on
  EKS the next `connect` tries again.
- **Guard's snapshot storage** (`connect`, when the connect token has Containment on), in your own
  account, kept 30 days, which the same identity or role may only add to: Guard can't read, replace or
  delete a snapshot, and nothing of it reaches Zoorik. On AKS: the storage account
  `zoorikguard<hash>` (or `--snapshot-storage`) in the cluster's resource group, its container
  `snapshots` with an unlocked 30-day time-based retention policy that lets append blobs grow and
  keeps each 30 days after its last append (a policy already there keeps its period), the
  lifecycle rule `zoorik-snapshots`, and the custom role "Zoorik Guard snapshot writer", which may only
  add a blob, on that container, described `Zoorik Guard for <cluster id>`. On EKS: the bucket
  `zoorik-guard-snapshots-<hash>` (or `--snapshot-storage`) with all four public access blocks on, its
  lifecycle rule `zoorik-snapshots`, the bucket policy statement `ZoorikSnapshotsCreateOnly`, which
  refuses anyone a write under `snapshots/` without `If-None-Match`, and the inline policy
  `zoorik-guard-snapshots-<cluster>`, which may only add a file under `snapshots/` where none of that
  name is, in a bucket of the cluster's account. So the storage itself refuses to replace a snapshot,
  whoever holds the credential; on AKS the add right can still grow a snapshot's file, which then stays
  30 days after that append. A storage account or bucket you name must already keep its blobs
  private. A later connect with Containment off, and disconnect, remove that access; the
  storage and its snapshots stay and delete themselves after 30 days, or once a longer retention
  policy on the storage ends. Containment stays on while Guard is containing a pod, and without a
  storage the setup carries no containment rights. A snapshot folder without `snapshot.json` is
  incomplete.
- An identity or role tagged `zoorik-created-by=terraform` is the Terraform module's: `connect` changes
  none of its rights and names each one it lacks, with the module input that adds it where there is
  one: `app_registries` or `guard_registry` for Guard's registries, `karpenter_role_arns` for a
  Karpenter role the module does not check.
- **A VM's data disks** (`vm connect`, if you agree). On Azure: Zoorik's app joins your Microsoft Entra
  directory, the first time only, with the custom role `Zoorik Amoeba VM Disks v1 <subscription>` on
  the VM's resource group (and on the disk encryption sets its data disks use in other groups) and the
  read-only role `Zoorik Amoeba Catalog Reader v1 <subscription>` on the subscription. The tag
  `zoorik-amoeba-org` on the resource group binds the group to your organisation. On AWS: the IAM role
  `ZoorikAmoeba-<instance-id>`, which Zoorik may assume only with your organisation's ExternalId and
  which may change only the volumes and snapshots tagged `zoorik-amoeba-vm=<instance-id>`, and that
  tag on the instance's data volumes. If `az` or `aws` is missing or not signed in, or you say no, the
  VM still connects, and `vm connect` prints the same changes as commands to run in Azure Cloud Shell
  or AWS CloudShell.

### On disconnect

`disconnect` needs only your credentials. It reads everything first, prints its three steps, and
asks one question only when `zoorikctl` left Zoorik's access in the cloud.

1. **It puts your node pools back.** It tells Zoorik that the cluster is leaving, so Zoorik stops
   changing its machines; if Zoorik cannot be reached, it stops there and changes nothing. Then,
   with your `az` or `aws` sign-in and without asking, it puts each pool back as
   `zoorik-connect-record` holds it, turns the built-in pools back on if they were on, and scales a
   cluster autoscaler that `connect` stopped back to what it was. On AKS each pool gets its machine
   count back with its autoscaler off, because AKS refuses the cluster autoscaler while Node Auto
   Provisioning is on; Node Auto Provisioning adds machines in its place. It waits until those
   machines are Ready.
2. **Zoorik removes its pools.** Zoorik deletes `zoorik`, `zoorik-system` and their node class, and
   each app moves to your pools, its new copy first. `disconnect` waits until their machines are
   gone; a pod that cannot leave holds its machine, and the run names it.
3. **It removes the rest.** It tells Zoorik that the cluster leaves the console, stops the agent, and
   removes the lock, the copy-first gate, the webhook, roles and policies. It hands back what Zoorik
   changed on your autoscalers, workloads and nodes, each field only if it is still as Zoorik left
   it. On a yes, it removes the access `zoorikctl` granted in the cloud. Last, it deletes the
   resource definitions, the Helm release and the namespace. Node Auto Provisioning and Karpenter
   stay installed. Where the live-migration daemon ran, the `zoorik-runc` runtime in containerd's
   configuration and the daemon's files on the nodes stay, and so does the RuntimeClass `zoorik-runc`
   unless a Helm uninstall deletes it. Pods a live move restored run on that runtime until they are
   replaced, so remove those only after those pods are gone.

If the connect record is gone, `disconnect` cannot put the pools back: it names each pool with its
machine count, leaves the counts to you, and leaves `zoorik` and `zoorik-system` for you to delete
once your apps run on your own pools. It leaves them too where the agent cannot delete them, for
example after a connect with Node optimization off. A disconnect that stops part-way picks up where
it left off when you run it again.

## Build from source

You need Go (the version in [`go.mod`](go.mod)).

```sh
git clone https://github.com/getzoorik/zoorikctl.git
cd zoorikctl
go build -o bin/zoorikctl ./cmd/zoorikctl
./bin/zoorikctl version
```

To stamp a version, add `-ldflags "-X github.com/getzoorik/zoorikctl/internal/api.version=v0.0.0-dev"`.

## Contributing

Issues and pull requests are welcome. Our [contributing guide](https://github.com/getzoorik/.github/blob/main/CONTRIBUTING.md)
says how. Before you open a pull request, run the checks CI runs:

```sh
go mod tidy && git diff --exit-code go.mod go.sum
test -z "$(gofmt -l .)"
go vet ./...
go test ./...
for t in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
  GOOS=${t%/*} GOARCH=${t#*/} CGO_ENABLED=0 go build -trimpath -o /dev/null ./cmd/zoorikctl
done
```

The repository is laid out like this:

- `cmd/zoorikctl` and `internal/`: the CLI;
- `install/`: the installers. Change them here;
- `macos`, `linux` and `windows.ps1`: the copies get.zoorik.com serves, with `CNAME` and `.nojekyll`.
  Each release copies `install/` over them, so please do not edit them by hand;
- `packaging/`: the Homebrew formula and Scoop manifest each release renders into
  [getzoorik/homebrew-tap](https://github.com/getzoorik/homebrew-tap) and
  [getzoorik/scoop-bucket](https://github.com/getzoorik/scoop-bucket);
- `.krew.yaml`: the [Krew](https://krew.sigs.k8s.io) plugin manifest for `kubectl zoorik`, rendered
  for each release into [kubernetes-sigs/krew-index](https://github.com/kubernetes-sigs/krew-index).

## Security

Please report a vulnerability privately: use **Report a vulnerability** on this repository's
**Security** tab, or write to [founders@zoorik.com](mailto:founders@zoorik.com). Please do not open a
public issue. Our [security policy](https://github.com/getzoorik/.github/blob/main/SECURITY.md) has the
details.

## License

Apache-2.0, see [LICENSE](LICENSE). Copyright 2026 Zoorik Private Limited.

---

<p align="center"><sub><a href="https://zoorik.com">zoorik.com</a> · <a href="https://zoorik.com/docs">Docs</a> · <a href="https://zoorik.com/security">Security</a> · <a href="https://github.com/getzoorik">Zoorik on GitHub</a></sub></p>
<p align="center"><sub>The Zoorik, Coral and Amoeba names and logos belong to Zoorik Private Limited.</sub></p>
