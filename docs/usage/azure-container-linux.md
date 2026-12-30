# Azure Container Linux

> [!WARNING]
> **Experimental.** Azure Container Linux support is experimental, whether the agent runs in containers, as this page describes, or [on the host](#the-agent-on-the-host). Don't use it for production nodes. Its settings, units, and `AgentUpgrade` parameters may change between releases without a migration path.
>
> - The agent in containers needs Azure Container Linux 3.0.20261026 or later, which isn't yet in the image AKS uses.
> - It has run only on local VMs, not on Azure VMs, so bootstrap with a managed identity or a service principal is untested ([#399](https://github.com/Azure/AKSFlexNode/issues/399)).
> - Not supported yet: offline install, GPU hosts ([#416](https://github.com/Azure/AKSFlexNode/issues/416)), and pulling the agent's image from a registry that needs credentials.

Azure Container Linux mounts `/usr` read-only and is provisioned only by Ignition. The agent can run on it in two ways:

- **In containers**, as this page describes. The agent runs as privileged containerd containers of an image that each release publishes. The host gets only systemd units and settings files, and no agent binaries.
- **On the host**, under `/opt/unbounded/agent`, as [Hosts provisioned by Ignition](getting-started.md#hosts-provisioned-by-ignition) describes. See [The agent on the host](#the-agent-on-the-host) for what differs there.

In containers, the agent keeps its configuration, its commands, the `aks-flex-node-agent.service` unit, MachineOperations, repave, and reset. This page covers what differs. For how it works, see the [design](../design/acl-agent-container.md).

For development and smoke tests on a disposable kind or AKS cluster, see [flexacllab](../../hack/flexacllab/README.md).

## Requirements

- **Azure Container Linux 3.0.20261026 or later.** Its SELinux policy lets the agent's containers reach the host's systemd, and it labels containerd's files, so the containers run in the domain that policy applies to. The agent doesn't run correctly on earlier builds.
- **A release that publishes the agent's image.** Its release notes have an Azure Container Linux section, which gives the image, `ghcr.io/azure/aks-flex-node-agent`, pinned by digest, for `linux/amd64` and `linux/arm64`.
- **Access to `ghcr.io`.** The host pulls the image at every bootstrap, so a host that can't reach it can't join for the first time.

## Install and join

[`scripts/aks-flex-node-agent-container.bu`](../../scripts/aks-flex-node-agent-container.bu) is a [Butane](https://coreos.github.io/butane/) config that installs the agent, from two files in the same directory:

- `agent-container.env`, the install's settings: `AKS_FLEX_NODE_IMAGE`, the image pinned by digest, as the release notes give it.
- `bootstrap.env`, bootstrap's settings: one `AKS_FLEX_NODE_*` variable per line, as `bootstrap.sh --help` lists them.

In your Bash environment, with `AKS_RESOURCE_ID` and `FLEX_POOL_NAME` set as in [Getting started](getting-started.md):

```bash
export AKS_FLEX_NODE_VERSION="<release>"
# The image pinned by digest, from the release notes.
export AKS_FLEX_NODE_IMAGE="ghcr.io/azure/aks-flex-node-agent:${AKS_FLEX_NODE_VERSION}@sha256:<digest>"

mkdir -m 0700 node-ignition && cd node-ignition

curl -fsSLO "https://raw.githubusercontent.com/Azure/AKSFlexNode/${AKS_FLEX_NODE_VERSION}/scripts/aks-flex-node-agent-container.bu"

echo "AKS_FLEX_NODE_IMAGE=${AKS_FLEX_NODE_IMAGE}" > agent-container.env

cat > bootstrap.env <<SETTINGS
AKS_FLEX_NODE_AUTH=msi
AKS_FLEX_NODE_MSI_CLIENT_ID=<user-assigned-managed-identity-client-id>
AKS_FLEX_NODE_FETCH_BOOTSTRAP_DATA=true
AKS_FLEX_NODE_CLUSTER_RESOURCE_ID=${AKS_RESOURCE_ID}
AKS_FLEX_NODE_AGENT_POOL_NAME=${FLEX_POOL_NAME}
SETTINGS

butane --strict --files-dir . aks-flex-node-agent-container.bu > node.ign
```

Without Butane installed, run its container image instead:

```bash
podman run --rm -i -v "$PWD:/files:ro,z" quay.io/coreos/butane:release \
  --strict --files-dir /files < aks-flex-node-agent-container.bu > node.ign
```

Use `node.ign` as the host's Ignition config; on Azure, that's the VM's custom data. It carries bootstrap's settings, so keep it as private as they are.

`bootstrap.env` is read one `VARIABLE=value` per line:

- Values are taken exactly as written, quotes included, and never expanded, so don't quote them.
- Don't set the agent's version, URL, or digest, `AKS_FLEX_NODE_CONFIG_PATH`, or `AKS_FLEX_NODE_INSTALL_DIR`: the image is the agent, and sets the rest. They're ignored, with a warning.
- For a base config, uncomment its entry in the template, put `base-config.json` next to it, and set `AKS_FLEX_NODE_BASE_CONFIG_FILE=/etc/aks-flex-node/base-config.json`.
- For a service principal, uncomment the credential entries in the template, put the secret or certificate file next to it, and set `AKS_FLEX_NODE_SP_CLIENT_SECRET_FILE` or `AKS_FLEX_NODE_SP_CLIENT_CERTIFICATE_FILE` to its path under `/etc/aks-flex-node/credentials/`. Don't put the secret itself in `bootstrap.env`.
- For [paired kubeconfigs](configuration.md#embedded-agent-and-kubelet-kubeconfigs), uncomment their entries in the template, put `agent.kubeconfig` and `kubelet.kubeconfig` next to it, and set `AKS_FLEX_NODE_AGENT_KUBECONFIG=/etc/aks-flex-node/agent.kubeconfig` and `AKS_FLEX_NODE_KUBELET_KUBECONFIG=/etc/aks-flex-node/kubelet.kubeconfig`. Write them as for any host: where the agent kubeconfig's exec command names `/opt/unbounded/agent/bin/aks-flex-node`, the agent runs its image's binary, since nothing of the agent is on the host.
- Once bootstrap succeeds, the bootstrap unit removes `bootstrap.env`, `base-config.json`, and the kubeconfig files, which can carry a bootstrap token or credentials: the agent's config has what it needs. A service principal's credential file stays, because the agent reads it.

With Arc, the agent's containers reach Arc's identity endpoint over the host's network, and read its challenge files in `/var/opt/azcmagent/tokens`, which they mount read-only. Arc's `azcmagent` runs from the host. As on any host, the kubelet in the machine doesn't reach those files.

On first boot, Ignition writes the settings and enables `aks-flex-node-bootstrap.service`. Once the network is online, the unit pulls the image and runs `bootstrap.sh` in a container of it. Bootstrap installs and starts `aks-flex-node-agent.service`, which runs the agent's daemon in a container of the image. Once the agent's unit is installed, later boots skip the bootstrap unit. Follow its progress on the host with `journalctl -u aks-flex-node-bootstrap.service`.

If bootstrap fails, the unit tries again, waiting from 10 seconds up to 5 minutes between attempts. It stops, and stays failed, when `bootstrap.sh` exits with status 78, because retrying can't help:

- **A setting can't work.** Fix `/etc/aks-flex-node/bootstrap.env`, then run `sudo systemctl start aks-flex-node-bootstrap.service`.
- **`start` failed after changing the host.** [Reset the node](#reset-and-rejoining) first.

Once the node has joined, `kubectl get nodes` in your Bash environment lists it as `Ready`.

## Upgrading the agent

An [AgentUpgrade](operations.md#managed-agent-upgrade) names an image instead of a release archive. Copy both parameters from the release notes:

| Parameter | Value |
|---|---|
| `downloadURL` | `oci://`, then the image's fully qualified repository, with or without a tag, and without a digest. For example, `oci://ghcr.io/azure/aks-flex-node-agent:<release>`. |
| `sha256` | The image's digest: 64 hexadecimal characters, with or without `sha256:` |

```yaml
apiVersion: unbounded-cloud.io/v1alpha3
kind: MachineOperation
metadata:
  name: upgrade-agent-worker-01
spec:
  machineRef: worker-01
  operationKind: AgentUpgrade
  parameters:
    downloadURL: oci://ghcr.io/azure/aks-flex-node-agent:<release>
    sha256: <digest>
```

The operation fails with `InvalidParameters`, before anything is pulled, if `sha256` is missing or malformed, if the URL has a digest, or if it isn't an `oci://` URL. Follow it until it's `Complete` or `Failed`:

```bash
kubectl get machineoperation upgrade-agent-worker-01 -w
```

The agent pulls the image, which containerd verifies against the digest, and checks that its agent runs. Then it switches to the image and restarts on it. If the new agent can't keep running, the recovery unit restores the last-good image, and the operation ends `Failed`. At its next start, the agent removes the images upgrades pulled that it won't run again.

## Reset and rejoining

`AgentReset`, the deletion signal, and `aks-flex-node reset` reset the node as on other hosts. On the host, run the reset with `systemctl start aks-flex-node-reset.service`, which runs `aks-flex-node reset` in a container of the image. Afterwards nothing of the agent runs. The install stays: its settings, its bootstrap and reset units, and its image.

To join again, write new inputs to `/etc/aks-flex-node/bootstrap.env`, mode `0600`, and any file they name, and run `systemctl start aks-flex-node-bootstrap.service`. To join with another image than the install's, name it as `AKS_FLEX_NODE_IMAGE` in `/etc/aks-flex-node/agent-image.env`; reset removes it.

To remove the agent, reprovision the host without its Ignition config.

## Checking the agent

On the host:

- `systemctl status aks-flex-node-agent.service`, and `journalctl -u aks-flex-node-agent.service` for the agent's log.
- `sudo ctr --namespace aks-flex task ls` lists the agent's running containers. The daemon's is `aks-flex-node`.
- To run the agent's commands, run them in its container:

  ```bash
  sudo ctr --namespace aks-flex task exec --exec-id version aks-flex-node aks-flex-node version
  ```

## OS updates

An ACL host can opt into in-place A/B updates through the image's
`trident-acl-agent.service`. This is experimental and off by default. It
requires nspawn isolation, kubelet TLS bootstrap, a working Trident A/B
installation and an `IMAGE_VERSION` matching the package published for the
host's exact SKU. Use Trident 0.31 or later for failed-boot detection.

**Before enabling it**, restrict changes to the Node's `acl.azure.com/update-request`
annotation to a single trusted orchestrator, including validation of the
permitted update servers and applications. A request can replace the host OS.
Configure the orchestrator and admission policy with the same `acl.azure.com`
prefix. Enrollment in a rollout is separate from host opt-in.

Set `agent.enableACLUpdates` to `true` in the host configuration. For example,
the following `bootstrap.env` setting merges the opt-in with AKS bootstrap data:

```text
AKS_FLEX_NODE_CONFIG_OVERRIDES={"agent":{"enableACLUpdates":true}}
```

On an existing host, change `/etc/aks-flex-node/config.json` and restart
`aks-flex-node-agent.service`. The same setting applies to container and
native agent installs. After the worker joins, the daemon uses the applied
slot's API CA and binds its kubelet PKI directory read-only into the Trident
service. The service follows certificate rotation and gets the Node name from
the certificate. The generated `/etc/aks-flex-node/trident-acl-agent/kubeconfig`
references that certificate; it contains no embedded worker key or bootstrap
token. The `zz-aks-flex-node.conf` drop-in selects annotation mode and requires
`IMAGE_VERSION` rather than falling back to `0.0.0`. Check the effective
settings with `systemctl cat trident-acl-agent` and verify the service is active
before enrollment. A worker created before this support obtains the read-only
`/run/unbounded/host/machine-id` mount on its next nspawn start.

During repave, the new worker can serve while Trident switches to its PKI.
If the switch fails, `aclHandoffPending` in `daemon-state.json` stays true.
The daemon retries automatically, including after restart and when the new
Node already has a request. It retains the stopped worker until it verifies
systemd's loaded PKI binding and, for a running Trident process, its live
mount. If Trident is stopped, the daemon reloads systemd and verifies the
binding for the next start. An outstanding SDK reload or an unverifiable
binding keeps the handoff pending. Once verified, the daemon retires the
old slot and clears the flag. Another
repave waits for cleanup. If the flag persists, inspect the Flex daemon and
Trident service journals. Confirmed ARM Machine deletion still resets both slots.

The orchestrator selects the image, stages it, cordons or taints and drains
the Node before finalizing, and owns the decision to return it to service or
request rollback. `acl.azure.com/update-status` success for finalize or rollback
only arms the reboot. Wait for matching `acl.azure.com/update-commit-status`,
the expected booted version and a Ready Node. Neither the Flex agent nor the
host selects a rollout or initiates a fallback update.

Pause new requests and finish any outstanding operation before disabling the
setting, resetting locally, deleting the Node for a repave, downgrading the
agent or transferring ownership. Restart the Flex agent after changing the
setting. If a stale request prevents cleanup, first verify the host is idle
and no commit is pending, then have the writer remove its request annotation.
Disable and reset remove the Flex-managed files and disable Trident
only if Flex enabled it. Older Flex releases do not perform this cleanup.
To transfer control, stop the previous writer and switch cluster policy and
permissions together. No host change or Node replacement is needed.

## The agent on the host

Installing the agent on the host, as [Hosts provisioned by Ignition](getting-started.md#hosts-provisioned-by-ignition) describes, also works on Azure Container Linux, and on other hosts whose `/usr` is read-only. Agent upgrades work there as they do on other hosts, with every file under `/opt/unbounded/agent`. An AgentUpgrade or a direct activation stages the candidate in the blue/green slot under `/opt/unbounded/agent/lib/aks-flex-node` that isn't in use, switches `aks-flex-node-current` to it, synchronizes the active nspawn machine's binary, and restores last-good the same way when the candidate can't keep running. No earlier release could install on these hosts, so the [move from `/usr/local`](migration.md) never runs there, and nothing is written under `/usr/local`.

- **Minimum version.** The first release that installs under `/opt/unbounded/agent` is the oldest that runs on these hosts. An AgentUpgrade to an earlier release is accepted, but that release looks for its files under `/usr/local`, and its daemon can't start. As for any upgrade whose daemon can't start, systemd runs the recovery unit as soon as the daemon fails, which restores the last-good binary, and the operation ends `Failed`. For a daemon that exits at once, that took about 10 seconds; the kubelet keeps running. Don't target an earlier release.
- **Start limit.** Azure Container Linux's SELinux policy denies `systemctl reset-failed` to host processes, which the recovery script and the daemon run before they restart the agent. So the recovery unit reports `failed` even when the rollback worked, and the agent unit's start limit, 5 starts in 5 minutes, is never cleared: further restarts leave the agent stopped until you start it or reboot the host. Space out AgentUpgrades on these hosts ([#385](https://github.com/Azure/AKSFlexNode/issues/385)). The agent in containers isn't affected.
- **Reprovisioning.** A host provisioned or reimaged from its Ignition config installs the version the config pins, which may be older than the rest of the pool. Upgrade it once it joins; see [Agent version](getting-started.md#agent-version).
- **Rejoining after a reset.** Reset removes the first-boot unit, so the host doesn't join again on its own. Reimage it, or create it again, from its Ignition config; see [Rejoining after a reset](getting-started.md#rejoining-after-a-reset).
