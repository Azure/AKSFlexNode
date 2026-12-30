# flexacllab

Run the commands below from the AKSFlexNode repository root on Linux amd64.
The lab builds the current checkout by default. Workers use nspawn isolation
whether the agent itself runs in a container (default) or as a native binary.

```sh
make flexacllab
export PATH="$PWD/hack/bin:$PATH"
flexacllab check --environment local
flexacllab up --image /absolute/path/to/acl.qcow2 --log-file
flexacllab status
flexacllab inspect all
flexacllab test smoke
kubectl --kubeconfig="$(flexacllab kubeconfig)" get nodes
flexacllab ssh local
flexacllab logs local
flexacllab stop local
flexacllab start local
flexacllab down
```

`test smoke` verifies registration, Node readiness and the running artifact,
then schedules a BusyBox pod on each worker and checks its output through
`kubectl logs`. Use `test smoke azure` or `test smoke local` to select one
worker in a hybrid lab. It leaves failed probes for inspection. `inspect` reads host,
agent, kubelet, certificate and Trident facts where available. It does not
configure updates. See the [container design](../../docs/design/acl-agent-container.md)
and the [native harness](../acl/README.md) for the temporary binary install.

## Lifecycle tests

Use a disposable **local kind lab with a containerized source build**. The suite
checks the VM UUID, kind container ID and cluster CA before changing the worker.
It replaces Nodes, reboots the guest and resets the agent. It refuses Azure,
hybrid and native labs. The `machines` group uses temporary stand-ins for
Arc's discovery file and challenge directory. No Azure subscription is needed.

```sh
flexacllab up --environment local --image ./acl.qcow2
flexacllab test lifecycle container cluster
flexacllab test lifecycle --log-file
flexacllab down
```

With no group names, run all groups. Selected groups run once in the order
below. The first failure stops the suite and preserves the environment. Use
`status`, `logs local`, `inspect local` and `ssh local` to diagnose it. Run
`up` again after correcting a failed join, or `down` to start over. If an
upgrade was interrupted after switching the running image, restore the
desired build with `upgrade local --source DIR` before rerunning the suite.

| Group | What it checks |
| --- | --- |
| `container` | Agent scope, SELinux enforcing and `spc_t`, host paths and tools, bpffs unmount, nspawn hooks and absence of a native install |
| `cluster` | Active worker, bootstrap input cleanup, applied controller goal, workload and logs |
| `repave` | Changed Machine goal, Node replacement, alternate slot and old slot cleanup |
| `nodereboot` | `NodeReboot` MachineOperation, new nspawn leader and lifecycle jobs |
| `machines` | Worker survival through agent restarts, synthetic read-only Arc mounts, forced stop, host reboot and stable Node identity |
| `upgrade` | OCI candidate activation, worker binary sync, failed activation and recovery, invalid request rejection and return to the original image |
| `agentreset` | `AgentReset` MachineOperation, cleanup and rejoin with an explicit image |
| `reset` | Reset unit, retained installer and cached-image rejoin with the registry offline |
| `deletion` | Missing Machine plus deletion taint, permanent bootstrap failure and recovery with fresh inputs |

`upgrade` and `reset` use the lab registry and require a source or Git build.
`machines` and `upgrade` respect the agent unit's five-start limit and may
wait for previous starts to age out. The forced-stop test temporarily runs a
nonresponsive workload in the agent scope via a `/run` systemd drop-in.
For `kubectl` operations use the lab kubeconfig. To inspect the live agent,
run `sudo ctr -n aks-flex task exec --exec-id debug --tty aks-flex-node /bin/bash`
from `flexacllab ssh local`.

## ACL A/B servicing

Use a fresh **local kind** lab with an A/B-capable ACL KVM disk, Trident
0.31 or later, and the matching KVM COSI for a different build. Install
OpenSSL on the workstation. This test drains and reboots the guest. Keep
other update controllers out of this lab. Use the exact `IMAGE_VERSION`
including any SKU suffix, not `VERSION_ID`. For example, with matching
November builds:

```sh
flexacllab --state-dir .flexacllab-ab up --acl-updates --image ./acl-20261128.1.qcow2
flexacllab --state-dir .flexacllab-ab test acl-update
flexacllab --state-dir .flexacllab-ab test acl-update \
  --cosi ./acl-20261129.1.cosi --target-version 3.20261129.1 --handoff --rollback --log-file
flexacllab --state-dir .flexacllab-ab down
```

`--acl-updates` sets the [production host opt-in](../../docs/usage/azure-container-linux.md#os-updates)
at bootstrap and on lifecycle rejoin. It never enrolls the Machine in a
rollout. The opted-in `repave` group uses a temporary `/run` drop-in to
fail Trident's restart. It then restarts the Flex agent with Trident stopped
and systemd still pointing to the old worker despite the correct Flex drop-in.
It checks that both faults retain the stopped worker's PKI, removes the
override, and verifies automatic rebinding and cleanup despite an unanswered
request. The other lifecycle tests
defer and resume `NodeReboot` around an unanswered request,
and exercise deletion with a stale request. For an upgrade
from an older agent, opt in as described in the host guide and run
`test lifecycle nodereboot` to pick up the host machine-ID mount.

Without a COSI, `test acl-update` checks effective Trident settings, the
read-only PKI and machine-ID mounts, Kubernetes access and a workload's
logs. With a COSI it serves a pinned Omaha response and the image via a
temporary loopback HTTPS server. Only the disposable VM trusts its test
certificate. The server checks the running version, `com.azure.acl.updates.aks`
and `pin-<targetVersion>`. The harness uses the `acl.azure.com` request and
status format, verifies stage before drain, and waits for the matching
post-reboot commit. It checks that Trident switched A/B volumes, reports
`provisioned` and has no last error. It also checks the boot ID, `IMAGE_VERSION`,
`/usr` verity hash, Node UID, nspawn slot, agent artifact and Ready state before uncordon,
then runs a new workload and reads its logs.

- `--handoff` first requests a stage on an empty track and requires a real
  `OperationFailed` response without a download or reboot. The first test
  writer retracts its request. The lab revokes and verifies loss of its Node
  patch permission before granting a second identity access for a new update.
- `--rollback` requests a second drain and reboot back to the original image
  and verifies its commit and identity in the same way.

These are host protocol tests. The test writers stand in for Centerpivot
and AKS-RP; they do not install either controller or validate a production
Nebraska catalog. For a deployment, configure Centerpivot with
`--trident-prefix acl.azure.com`, its rollout ConfigMap and Machine enrollment.
Finish outstanding operations and remove the old writer's access before
enabling its replacement.

Failures leave the VM, Node and outstanding request available for inspection.
The temporary server stops when the command exits. A failed drain or commit
can leave the Node cordoned. Diagnose before retrying; use `down` and a fresh
lab if the servicing outcome is unknown. If interrupted during a reboot,
verify cleanup of the lab's `facl-*.crt` under `/etc/pki/ca-trust/source/anchors`
and `facl-*.pem` under `/etc/pki/tls/certs` or discard the guest.

## Centerpivot rollout

Use a separate disposable local lab with two containerized workers. Each has
its own QEMU disk, UEFI variables, UUID, bridge address and SSH forwarding
port. Both join one kind control plane. Allow eight vCPUs and 8 GiB for the
guests in addition to kind and the builds. Use a trusted Unbounded checkout
with the [independent Centerpivot installer](https://github.com/Azure/unbounded/stack/1357).
The lab builds that checkout's controller and uses its renderer and Machine CRD.

```sh
make flexacllab
export PATH="$PWD/hack/bin:$PATH"
podman build -t localhost/acl-e2e-nebraska:412ae9fceb21 -f hack/flexacllab/Containerfile.nebraska hack/flexacllab
flexacllab --state-dir .flexacllab-fleet up --workers 2 --acl-updates --image ./acl-20261128.1.qcow2
flexacllab --state-dir .flexacllab-fleet test smoke all
flexacllab --state-dir .flexacllab-fleet test centerpivot \
  --centerpivot-source ../unbounded --cosi ./acl-20261129.1.cosi \
  --target-version 3.20261129.1 --log-file
flexacllab --state-dir .flexacllab-fleet down
```

This scenario uses real Centerpivot, node-info, Nebraska, PostgreSQL and
Trident. It creates Machine inventory for the local controller's goals in
place of AKS-RP publication. Nebraska allocates a test application ID. The
admin endpoint is loopback-only. Guests and Centerpivot share one HTTPS
endpoint on the lab bridge (`192.168.118.1`) for Omaha and COSI downloads.
Leave `192.168.118.0/24` free on the workstation. No production catalog or
AKS subscription is needed.

The installer uses `acl.azure.com`. The lab verifies admission with server
dry runs, enrolls both Machines in a paused policy, and places one workload
replica on each worker with a PodDisruptionBudget of one available replica.
It then allows one unavailable worker. Only Centerpivot writes update
requests. After the first stage request the lab pauses admission. The
active worker must finish while the other stays idle through a full policy
check interval. The lab resumes the rollout, observes requests, commits, Machine progress and workload
availability, pauses the policy, and checks both boots, identities, cleanup,
workload logs and Nebraska completion.

Run this once per fresh lab. On failure, inspect `local` and `peer` with
`inspect`, `ssh` and `logs` and use the lab kubeconfig for controller logs
and Machine status. The test stops the temporary server when it exits.
After inspection, use `down` to discard the cluster and both workers.

## Prerequisites

* Go as specified in `go.mod`, Git, OpenSSH, tar, Podman and kubectl (1.31+).
  Source builds need access to the registries in `Dockerfile.aks-flex-node-agent`.
  Butane is run from `quay.io/coreos/butane:v0.29.0`.
* Local and hybrid: access to `/dev/kvm`, `qemu-system-x86_64` with user
  networking, `qemu-img` and OVMF. Allow four vCPUs
  and 4 GiB of memory for the VM. Use an unbooted ACL KVM qcow2; keep its
  backing file in place until `down`. The writable disk is a separate overlay.
* Local kind: kind CLI, rootful Podman and noninteractive `sudo` for kind,
  Podman, `ip`, `nsenter`, `iptables` and kubeconfig ownership. A second NIC
  on a private bridge connects the VM and control plane at `192.168.118.10`
  and `.2`. The lab permits forwarding within this bridge only. QEMU user
  networking carries SSH and Internet traffic. For `kubectl logs`, the lab
  checks the local worker's signed serving CSR against its node identity,
  DNS name, bridge IP and usages before approving it in kind. The lab waits
  for a successful kubelet health check through the API server before reporting
  the worker ready.
* Supplying `--image` to local mode skips Azure entirely. Omitting it on `up`
  uses Azure CLI to export a shared gallery disk in a new, billable resource
  group and caches the converted qcow2 under `images/`. Local mode deletes
  the export group after conversion. `check` without an image in local mode
  checks workstation prerequisites only.

## AKS and hybrid

Use Azure CLI 2.90+ with `aks-preview` 22.0.0b8 or newer. Sign in and select
the intended subscription first. Register `AKSFlexNodePreview` and
`PutMachinePreview`, then register `Microsoft.ContainerService`. You need
access to the ACL gallery, AKS admin credentials, resource creation and pool
role assignment permissions. The Azure worker accepts SSH from `CorpNetPublic`.
Hybrid also needs `ip`, `rpm2cpio`, permission to onboard machines to Arc and the
`Microsoft.HybridCompute`, `Microsoft.GuestConfiguration` and
`Microsoft.HybridConnectivity` providers registered.

```sh
flexacllab check --environment azure
flexacllab up --environment azure --state-dir .flexacllab-azure
flexacllab --state-dir .flexacllab-azure inspect azure
flexacllab --state-dir .flexacllab-azure down

flexacllab check --environment hybrid
flexacllab up --environment hybrid
flexacllab test smoke
flexacllab down
```

Each AKS lab creates a dedicated resource group, VNet, AKS cluster with one
system node, Unbounded networking, a FlexNodes pool and an ACL VM with a
system-assigned managed identity. Hybrid adds a public WireGuard gateway pool
and a local ACL VM with an Arc identity in the same FlexNodes pool. Both use
AKS-RP bootstrap data. Registration checks the ARM Machine state, the Node
name, and the resource ID and pool on its projected Machine. These resources
incur charges until deleted. Keep the group dedicated to the lab: `down`
deletes the entire group after checking its saved subscription and owner tag.

On first `up`, hybrid mode reserves 80 bytes for WireGuard on the workstation's
outbound IPv4 interface and caps the tunnel MTU at 1280. Both gateway resources
reuse the saved value. If your VPN or route changes, run `up --tunnel-mtu 0`
to redetect it, or specify a value such as `--tunnel-mtu 1200` for a 1280-byte
path. An oversized tunnel can let a node join but cause `kubectl logs` to time out.

The default `westus2` development gallery build is `3.20261217.13`, using
`acl-1es-eval-mshv` on Azure and `acl-1es-eval-kvm` locally. Override with
`--gallery`, `--acl-version` and `--location` on first use. Supply a numeric
gallery version. Both `3.20261027.1` and `3.20261217.13` KVM builds selected
Azure metadata even with ACLSEED attached. The lab passes an Ignition URL to systemd-stub via
SMBIOS on first boot. Only the public SSH key, network settings and production
Butane installation files are provisioned at boot. Bootstrap credentials are
delivered separately over SSH.

The following combinations passed Node readiness, a scheduled workload and
log retrieval during lab validation:

| Gallery platform and version | Observed `VERSION_ID` | Agent | SELinux |
| --- | --- | --- | --- |
| KVM `3.20261027.1` | `3.0.20261026` | Source container and native binary | Enforcing |
| KVM `3.20261217.13` | `3.0.20261215` | Published `v0.5.0` container | Enforcing |
| KVM `3.20261217.13` | `3.0.20261215` | Source container, Azure Arc identity | Enforcing |
| Azure MSHV `3.20261217.13` | `3.0.20261215` | Source container, VM managed identity | Disabled by image |

The gallery version and `VERSION_ID` are different identifiers. `inspect`
also shows `IMAGE_VERSION` when the image provides it.

## Developing the agent

```sh
flexacllab up --source .
flexacllab upgrade all --source .
flexacllab upgrade local --ref main
flexacllab upgrade all --version v0.5.0

flexacllab --state-dir .flexacllab-native up --agent-mode native --image ./acl.qcow2
flexacllab --state-dir .flexacllab-native upgrade local --binary ./aks-flex-node-linux-amd64
```

Choose one of `--source DIR`, `--ref BRANCH|TAG|FULL_SHA`, `--version TAG`
(requires GitHub CLI), or `--binary FILE` (native only). A container release
must publish a pinned image in its release notes. Source images are pushed to a
loopback-only registry. Its layers are copied over SSH to a temporary guest
registry on `127.0.0.1:5099` during bootstrap or upgrade. Before copying, the
lab prunes untagged registry history. It clears the temporary guest registry
after use. This also works on ACL builds with SSH forwarding disabled.
Container upgrades use an `AgentUpgrade` MachineOperation and the manifest
digest. Native upgrades use the candidate binary's preflight and activation.
An identical running artifact skips activation.

## State and troubleshooting

Use the same `--state-dir` on each invocation. Keep it outside `cmd/`, `pkg/`
and `scripts/` in the selected agent source: these directories are included
in image builds. The default `.flexacllab/`
is private. `state.json` records identity and configuration; the owner-specific
subdirectory contains the lab kubeconfig, SSH key and disposable files. Keep
the directory in place. Repeating `up` reuses the saved environment. Use a
different directory to change the topology, image or installation mode.

`flexacllab kubeconfig` prints only the absolute path. To scope subsequent
commands in your current shell, run `export KUBECONFIG="$(flexacllab kubeconfig)"`.
The lab passes its own path to kind, kubectl and `az aks get-credentials`.

`-v` shows command names, durations and exit codes. `--log-file` or
`FLEXACLLAB_LOG_FILE=true` writes this trace even without `-v`. `NO_COLOR`
and `--no-color` disable terminal effects. The trace omits command payloads,
arguments and subprocess output. `logs TARGET` shows service transitions,
task names and systemd status;
for detailed diagnostics use `ssh TARGET` and inspect the bootstrap and agent
units on the host. Keep console logs and state private. Failures retain the
environment. `down` preserves logs and cached ACL images and can be repeated.
