# Operations

This guide covers host inspection, current lifecycle operations, reset, and troubleshooting for AKS Flex Node.

> [!NOTE]
> The agent implements direct Azure Machine create and read operations, but direct ARM status updates are currently skipped. Unbounded `MachineOperation` handling is available only when the corresponding Kubernetes custom resource is installed and `agent.machineOperationMode` isn't `disable`.

## Current lifecycle capabilities

| Operation | Interface | Current behavior |
| --- | --- | --- |
| Kubernetes settings repave | Azure Machine goal plus Kubernetes Node deletion | Provisions the alternate nspawn side and applies the changed settings version. Automatic nspawn rollback isn't implemented. |
| Node restart | Unbounded `NodeReboot` MachineOperation | Restarts the nspawn or OCI worker, or the native kubelet and containerd services; the host OS boot ID stays unchanged. |
| Host OS reboot | Unbounded `HostSoftReboot` MachineOperation | Requests a systemd reboot of the host OS; the restarted agent reports the result using the recorded host boot ID. |
| Agent upgrade | Unbounded `AgentUpgrade` MachineOperation or direct candidate activation | Uses blue-green host binaries and restores the last-known-good binary when activation fails. |
| Agent reset | Unbounded `AgentReset` MachineOperation | Removes local node runtime, marks the operation complete, and stops the daemon. |
| Local reset | `/opt/unbounded/agent/bin/aks-flex-node reset` or the uninstall script | Removes agent-managed host runtime. Cluster-side Node and Azure Machine cleanup are separate operations. |

AKS or the operator owns workload disruption decisions. Cordon and drain the Kubernetes Node before a disruptive operation when the surrounding control-plane workflow hasn't already done so.

## Enabling Gantry artifact streaming on an existing worker

With a compatible Gantry configurator, enabling artifact streaming does not
require restarting the nspawn worker, bare-metal host, or VM. Selecting the
snapshotter still requires a containerd service restart, managed by Gantry.

The configurator publishes the minimum NBD device count as a decimal integer
between 1 and 1024 in
`/var/lib/gantry/snapshotter-config/host-preparation-request` inside the worker.
The host agent checks the applied worker's request every ten seconds after
startup completes, serialized with worker lifecycle operations. Without a
request it makes no streaming-related host changes.

For nspawn workers, the agent loads NBD if necessary, adds individual live
`DeviceAllow` grants without clearing existing permissions, and uses
`machinectl bind` to expose missing devices. It verifies device access and
worker identity before recording success, and regenerates the normal nspawn
configuration for subsequent starts without restarting the current worker.
Containerized agents execute these commands against the physical host.

With `bootstrap.isolation: none`, device preparation happens directly on the
host, without nspawn operations. Gantry must select the agent-owned
`unbounded-containerd.service` and `/etc/unbounded/containerd/config.toml`,
not the distribution's containerd service or configuration.

The agent persists its NBD module loading and options for future host boots.
If an already-loaded module has insufficient capacity, a device destination
conflicts, or configuration owned by another writer conflicts, it logs an
explicit error and retries. It never unloads NBD or restarts a worker to
resolve these errors. Removing the request does not revoke devices that
running streamed workloads may still need.

This requires both the host-agent support and a configurator that publishes
the request. Older agents cannot live-bind the missing devices, and older
configurators do not request preparation. Experimental OCI isolation is not
supported by this preparation loop.

## Where the agent is installed

When the agent runs in containers on Azure Container Linux, which is experimental, none of it is installed on the host, and this section doesn't apply; see [Azure Container Linux](azure-container-linux.md). Everywhere else, the agent keeps its binaries and helpers under `/opt/unbounded/agent`: the `aks-flex-node` link in `/opt/unbounded/agent/bin`, along with the nspawn lifecycle helper, the blue/green binaries and recovery script in `/opt/unbounded/agent/lib/aks-flex-node`, and the LocalDNS helper in `/opt/unbounded/agent/libexec`. The config, state, logs, and systemd units stay under `/etc`, `/var`, and `/etc/systemd/system`.

`/opt/unbounded/agent/bin` is not on the default `PATH`, so run the host commands in this guide as `/opt/unbounded/agent/bin/aks-flex-node`. Earlier releases left `aks-flex-node` in `/usr/local/bin`, which is on the default `PATH`, so scripts and runbooks that run it by name need updating. To run it by name, add `/opt/unbounded/agent/bin` to `PATH`, or, where `/usr/local` is writable, link it from `/usr/local/sbin`:

```bash
sudo ln -sfn /opt/unbounded/agent/bin/aks-flex-node /usr/local/sbin/aks-flex-node
```

Don't link it from `/usr/local/bin`. An earlier release takes an executable at `/usr/local/bin/aks-flex-node` as its own binary, so an AgentUpgrade refuses to run while one is there; see [Earlier releases](migration.md#earlier-releases).

`/opt/unbounded/agent` is reserved for the agent. The rest of `/opt/unbounded` belongs to the host, for example for staged offline artifacts or OCI layouts: the agent creates `/opt/unbounded` with mode `0755` if it is missing, and otherwise never changes or removes it or anything else in it. Mount a volume at a subdirectory such as `/opt/unbounded/artifacts` rather than over `/opt/unbounded`, so it does not hide the agent.

The filesystem that holds `/opt/unbounded/agent` must allow running programs, so `/opt` must not be mounted `noexec`. `aks-flex-node preflight` fails where it is, and `start` fails before it registers the machine if the agent cannot run from there.

Where `/usr/local/bin` is writable, the install scripts put the binary there, as earlier releases were installed. The agent copies itself to `/opt/unbounded/agent/bin` when it starts, and removes the copy in `/usr/local/bin` once nothing it runs is under `/usr/local`. Where `/usr/local` is read-only, as on Azure Container Linux when the agent is installed on the host, the scripts install under `/opt/unbounded/agent` directly.

Earlier releases installed these files under `/usr/local`. A host one of them installed moves to `/opt/unbounded/agent` when the agent is upgraded; see [Migrating to `/opt/unbounded/agent`](migration.md).

## Preflight

Run preflight before mutating the host. The command validates the config, resolves the nspawn goal state, and checks host prerequisites, API server reachability, rootfs image reachability, and bootstrap artifact sources.

```bash
aks-flex-node preflight --config /etc/aks-flex-node/config.json
```

Preflight exits non-zero when a fatal check fails. Use JSON output for automation:

```bash
aks-flex-node preflight --config /etc/aks-flex-node/config.json --output json
```

Useful options:

```bash
aks-flex-node preflight \
  --config /etc/aks-flex-node/config.json \
  --ignore-preflight-errors=<check-name>[,<check-name>...] \
  --fail-on-warnings
```

When `bootstrap.offlineArtifacts.source` is configured, missing host packages are fatal because offline bootstrap cannot rely on package installation during `start`.

The `machines-target` check warns when `machines.target` is missing during native online bootstrap because bootstrap can install `systemd-container`. A missing target is fatal when offline artifacts are configured or the agent runs in a container, because neither mode can install host packages; provision `systemd-container` on the host first. A masked target, or a failure to inspect the target, is always fatal. A disabled target produces a warning: the installed daemon unit declares `Wants=machines.target`, so workers start at boot even on hosts whose systemd preset disables the target. Persistent linked targets are accepted; runtime-only links produce a warning because they may not survive reboot. Unrecognized unit-file states also produce a warning to verify that the target is available and persistent.

## Start

Start installs host components, starts the nspawn-backed worker, installs the systemd unit, and starts the agent daemon.

```bash
aks-flex-node start --config /etc/aks-flex-node/config.json
```

`bootstrap` is currently an alias for `start`, but new docs should prefer `start`.

## Agent service

Check the long-running agent service:

```bash
systemctl status aks-flex-node-agent
systemctl is-active aks-flex-node-agent
journalctl -u aks-flex-node-agent -f
```


## Managed agent upgrade

When the Unbounded `MachineOperation` API is installed, submit an `AgentUpgrade` with an HTTP or HTTPS release archive and the required SHA-256 of the compressed archive. When the agent runs in containers on Azure Container Linux, which is experimental, it names an image instead; see [Upgrading the agent](azure-container-linux.md#upgrading-the-agent).

```yaml
apiVersion: unbounded-cloud.io/v1alpha3
kind: MachineOperation
metadata:
  name: upgrade-agent-worker-01
spec:
  machineRef: worker-01
  operationKind: AgentUpgrade
  parameters:
    downloadURL: https://example.com/aks-flex-node-linux-amd64.tar.gz
    sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

The archive must contain exactly the architecture-specific release member used by AKS Flex Node (`aks-flex-node-linux-amd64` or `aks-flex-node-linux-arm64`). The `sha256` parameter is required: use 64 hexadecimal characters, optionally prefixed with `sha256:`. Obtain the digest for the target version and architecture from the release's `checksums.txt` at `https://github.com/Azure/AKSFlexNode/releases/download/<version>/checksums.txt`. For templated URLs or multi-version deployments, the request producer must resolve the archive URL and supply its corresponding digest.

Missing, blank, or malformed digests fail with `InvalidParameters` before downloading. A mismatched digest fails with `ExecutionFailed` before extraction or candidate execution, leaving the active and last-good binaries unchanged. Verification is mandatory for both HTTP and HTTPS; prefer HTTPS for production downloads. After digest verification, the daemon executes the candidate's `version` command before switching its blue/green binary links. It also atomically updates the binary in the active nspawn rootfs so kubelet exec authentication uses the same version.

**Breaking change:** URL-only upgrade requests are no longer accepted. Update controllers and scripts to include `sha256` before deploying agents that enforce it. Older target versions remain supported with a matching digest; there is no version-order check. Downgrading or rolling back to an agent that permits omitted digests also restores that older verification policy.

The restarted daemon marks the operation `Complete`. If the candidate cannot remain running, systemd restores the last-known-good host and nspawn binaries and marks the operation `Failed`. URL query strings, which may contain SAS credentials, are omitted from logs and operation status.

MachineOperations are cluster-scoped. The daemon group requires cluster-wide read access to MachineOperations and Nodes, plus MachineOperation status update access, so restrict who can create operations and treat parameter values as sensitive API data. Prefer short-lived, read-only download credentials.

```bash
kubectl get machineoperation upgrade-agent-worker-01 -w
```

A host provisioning system that has already authenticated and staged a candidate can activate it directly without creating an Unbounded `MachineOperation`. Both preflight and activation require valid canonical configuration at `/etc/aks-flex-node/config.json`, even while the service is stopped. After reset, provision that configuration before running either command:

```bash
sudo /var/tmp/aks-flex-node-candidate agent-upgrade --preflight
sudo /var/tmp/aks-flex-node-candidate agent-upgrade
```

The candidate must be staged separately from the installed binary. Direct activation and `MachineOperation` activation share one host lock and refuse to overlap with a pending operation signal. Both paths verify the candidate, switch the same blue/green layout, and restore last-good on activation failure. If `aks-flex-node-agent.service` is active, direct activation restarts it, verifies the running executable, and synchronizes the active nspawn exec-credential binary. If the service is already inactive during reset/rejoin provisioning, activation preserves that stopped state; the subsequent bootstrap starts the service and worker.

### Executable staging and `noexec` mounts

The directly invoked candidate and the installed blue/green binaries must be on filesystems that allow execution, including when the host root is reached through a symlink. A `noexec` destination cannot run the agent; changing `TMPDIR` cannot fix that.

Direct activation verifies a private snapshot of the candidate. The shared Unbounded fix for [#507](https://github.com/Azure/AKSFlexNode/issues/507) places that snapshot beside the blue/green slots, creates missing layout directories only during activation under the host lock, and rejects a `noexec` destination during non-mutating activation preflight. It retains candidate snapshot isolation and removes its private staging directory on success, failed verification, and rollback.

Older Flex releases using an Unbounded dependency without this fix create the executable snapshot in the system temp directory. For those releases, if the system temp filesystem is mounted `noexec`, choose an existing private, writable directory on an executable filesystem and set `TMPDIR` for the activation invocation only. For the standard installed layout, for example:

```bash
sudo install -d -m 0750 /opt/unbounded/agent/lib/aks-flex-node
sudo env TMPDIR=/opt/unbounded/agent/lib/aks-flex-node \
  /var/tmp/aks-flex-node-candidate agent-upgrade
```

The candidate in this example must itself be executable from `/var/tmp`; stage it elsewhere if that filesystem is also `noexec`. Don't change the host's mount options or globally export `TMPDIR` as a workaround.

Managed archive upgrades use a different path: the downloaded compressed archive is data and can reside on a writable `noexec` temp filesystem. Its executable member is staged beside the inactive slot, renamed into that slot, and verified there. That destination-local executable staging is unchanged.

On Azure Container Linux, where support is experimental, see [Azure Container Linux](azure-container-linux.md) for what differs.

## Managed node restart and reset

When the Unbounded MachineOperation API is installed, the daemon handles `NodeReboot`, `HostSoftReboot`, and `AgentReset` operations in addition to `AgentUpgrade`. These operations target the Flex node's machine reference; they don't require a Machina `Machine` custom resource.

A `NodeReboot` restarts the active nspawn or OCI worker, or the native kubelet and containerd services, without rebooting the host OS. A `HostSoftReboot` requests a systemd reboot of the host OS in every supported deployment, including a containerized agent. Before the request, the agent records `InProgress` and the host boot ID in the operation status. After the agent restarts, it reports `Complete` with reason `Succeeded` if the boot ID changed, or `Failed` with reason `RebootNotObserved` if it didn't. A shutdown cancellation alone leaves the operation `InProgress` for the next start. Unfinished provider or BMC out-of-band host operations take priority; they don't wait for `HostSoftReboot`.

An `AgentReset` removes both nspawn sides, host networking artifacts, local daemon state, and agent-managed runtime directories, publishes the MachineOperation result, and stops the daemon service. None of these operations drains workloads; complete cluster-side disruption orchestration before creating the operation.

These operations use a cluster-scoped API. Restrict who can create MachineOperations and monitor the operation status until it reaches `Complete` or `Failed`.

## Nspawn worker

Inspect the local nspawn-backed worker:

```bash
ACTIVE_MACHINE=$(sudo jq -r .activeMachine /etc/aks-flex-node/daemon-state.json)
case "$ACTIVE_MACHINE" in
  kube1|kube2) ;;
  *) echo "Invalid active machine: $ACTIVE_MACHINE" >&2; exit 1 ;;
esac

machinectl list
machinectl status "$ACTIVE_MACHINE"
journalctl -M "$ACTIVE_MACHINE" -u kubelet -f
journalctl -M "$ACTIVE_MACHINE" -u containerd -f
```

The daemon state file contains operational state, not bootstrap credentials, but it is root-owned and protected from modification. Repave flows alternate between `kube1` and `kube2`. The current flow stops the active side before it provisions and starts the alternate side.

## Verify node state

From your workstation:

```bash
kubectl get nodes -o wide
kubectl describe node <node-name>
```

By default, `<node-name>` is the target host hostname unless `agent.nodeName` is set.

## Reset and uninstall

Before local removal, cordon and drain the Kubernetes Node unless the controlling AKS workflow has already done so:

```bash
kubectl cordon <node-name>
kubectl drain <node-name> --ignore-daemonsets --delete-emptydir-data
```

Run the version-matched uninstall script as root on the host:

```bash
# Use the full immutable commit SHA recorded for the installed release.
AKS_FLEX_NODE_COMMIT="<40-character-installed-release-commit-sha>"
if ! [[ "$AKS_FLEX_NODE_COMMIT" =~ ^[0-9a-f]{40}$ ]]; then
  echo "AKS_FLEX_NODE_COMMIT must be a full commit SHA" >&2
  exit 1
fi

UNINSTALL_SCRIPT="$(mktemp)"
trap 'rm -f "$UNINSTALL_SCRIPT"' EXIT
if ! curl -fsSLo "$UNINSTALL_SCRIPT" \
  "https://raw.githubusercontent.com/Azure/AKSFlexNode/${AKS_FLEX_NODE_COMMIT}/scripts/uninstall.sh"; then
  echo "Failed to download the uninstall script" >&2
  exit 1
fi
chmod 0700 "$UNINSTALL_SCRIPT"
sudo "$UNINSTALL_SCRIPT" --force
rm -f "$UNINSTALL_SCRIPT"
trap - EXIT
```

The uninstall script runs the local reset, removes the installed binary and agent-managed directories, and preserves externally managed Azure Arc software. It doesn't remove the Kubernetes Node, Azure Machine, Flex node pool, host VM, Azure identity, or role assignments.

When the agent runs in containers on Azure Container Linux, there's no uninstall script, and `uninstall.sh` doesn't apply. Reset the node with an `AgentReset` MachineOperation or `sudo systemctl start aks-flex-node-reset.service`, and to remove the agent, reprovision the host without its Ignition config; see [Reset and rejoining](azure-container-linux.md#reset-and-rejoining).

After local cleanup, remove or verify removal of the Kubernetes Node and Azure Machine through the controlling AKS workflow. For a standalone evaluation flow, remove the Node explicitly:

```bash
kubectl delete node <node-name>
```

## Troubleshooting checklist

- Check `aks-flex-node-agent` state and restart count with `systemctl show aks-flex-node-agent -p ActiveState -p SubState -p NRestarts`.
- Check agent logs with `journalctl -u aks-flex-node-agent --no-pager -n 200`.
- Check kubelet logs with `journalctl -M <active-machine> -u kubelet --no-pager -n 200`.
- Check container runtime logs with `journalctl -M <active-machine> -u containerd --no-pager -n 200`.
- Determine the active side from `/etc/aks-flex-node/daemon-state.json`; don't assume it is always `kube1` after repave.
- Check Node conditions and events with `kubectl describe node <node-name>`.
- Check the Azure Machine with `az aks machine show` when the preview CLI supports that command.
- Treat repeated HTTP 401 or 403 responses from the Machine API as an Azure identity, role assignment, pool, or resource-name problem even when the Kubernetes Node is `Ready`.
- Don't include tokens, kubeconfig content, private keys, certificates with private keys, or signed URLs in diagnostic output or public issues.
