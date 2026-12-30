# Changelog

All notable user-facing changes to AKS Flex Node are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Added

- Exercise a two-worker rolling ACL update with the independent Centerpivot controller and a local Nebraska server using `flexacllab test centerpivot`.
- Test Azure Container Linux servicing with `flexacllab up --acl-updates` and `flexacllab test acl-update`, including a real KVM COSI, failed stage, writer handoff and rollback.
- Opt in to annotation-driven Azure Container Linux A/B updates with `agent.enableACLUpdates` on nspawn workers using kubelet TLS bootstrap. The Flex daemon configures the host's Trident ACL agent, follows the active worker across repaves, and defers conflicting MachineOperations.

### Changed

- Update Unbounded to `v0.32.0`. ACL nspawn workers get a read-only host machine ID mount on their next start. The shared LocalDNS CoreDNS default moves from `1.12.3` to `1.14.7`.

### Fixed

- Fix Azure Arc managed identity discovery during bootstrap and ARM Machine registration for the containerized agent on Azure Container Linux.

## [0.6.0] - 2026-12-18

### Added

- Enable Gantry artifact streaming on running Flex workers without restarting the worker container, rebooting the host, or resetting the node. When Gantry requests NBD devices on a worker, the host agent prepares and persists the NBD kernel module (`nbds_max=1024`), adds narrowly scoped live device permissions and bind mounts into running `nspawn` workers, verifies device access and worker identity, and refreshes persistent worker configuration. Supports `nspawn` and `none` isolation modes as well as containerized host agents, leaves non-streaming workers unchanged, and preserves device access for running streamed workloads ([#514](https://github.com/Azure/AKSFlexNode/pull/514)).

## [0.5.0] - 2026-12-10

### Added

- Support untyped, Kubernetes-version-dependent `node.kubelet.experimentalSettings` fields, including image-pull concurrency settings, while retaining precedence for existing typed settings ([#483](https://github.com/Azure/AKSFlexNode/issues/483)).
- Add `node.kubelet.configDir` to load kubelet configuration drop-ins from an absolute path inside the worker. Kubelet applies these files after the generated configuration, so they can override its values ([#484](https://github.com/Azure/AKSFlexNode/pull/484)).
- Support Unbounded managed ACR authentication on Flex workers. The agent runs Unbounded's registry-auth reconciler, which configures the stock ACR kubelet credential provider when the Unbounded operator publishes a managed policy, restarts the kubelet at the node's turn in a fleet-wide restart window, and reports the result in labels on the node. Registry-auth passes never overlap repaves or machine operations, and a worker start or restart triggers one at once, so the provider is back within seconds of a repave or NodeReboot. It needs no Unbounded Machine; Unbounded grants the `aks-flex-node-daemons` group read access to the published policy, and clusters without Unbounded are unaffected ([#493](https://github.com/Azure/AKSFlexNode/pull/493)).

### Changed

- Update the embedded Unbounded SDK to `v0.29.0`, using the released managed ACR registry-auth controller. HostSoftReboot operations must name an explicit `machineRef`; selector-only parents are not executed by the agent. Accepted operations report `Pending` while waiting to start ([#493](https://github.com/Azure/AKSFlexNode/pull/493)).
- Enable kubelet serving certificate rotation by default. Kubelet requests a cluster-signed serving certificate; the cluster must approve and sign the request. Existing nodes pick up the default when the agent regenerates their kubelet configuration, not on an agent-only upgrade ([#485](https://github.com/Azure/AKSFlexNode/pull/485)).

## [0.4.0] - 2026-11-20

### Added

- Add worker isolation modes: `none` runs kubelet and containerd on the host; experimental `container` runs them in an OCI worker and requires `bootstrap.experimental.containerIsolation: true`. Both require a host-installed agent, and changing modes requires reset/bootstrap ([#454](https://github.com/Azure/AKSFlexNode/pull/454), [#455](https://github.com/Azure/AKSFlexNode/pull/455)).
- Disconnect tolerance: when AKS enables it for a node, the agent downloads and runs OpenYurt YurtHub in the worker and routes kubelet through it, so workloads keep running while the node is disconnected from the API server. Enabling it requires outbound HTTPS to `packages.microsoft.com`; joining does not. State is reported as a `DisconnectTolerance` Node condition on every node; with paired agent and kubelet kubeconfigs, grant the agent principal `patch` on its own `nodes/status` ([#390](https://github.com/Azure/AKSFlexNode/pull/390), [#391](https://github.com/Azure/AKSFlexNode/pull/391), [#392](https://github.com/Azure/AKSFlexNode/pull/392)).
- `agent.machineClient.apiVersion` overrides the ARM Machine API version ([#390](https://github.com/Azure/AKSFlexNode/pull/390)).
- Add agent-managed `HostSoftReboot` MachineOperations. The agent records the host boot ID before requesting a systemd reboot and reports completion after startup confirms a changed boot ID ([#465](https://github.com/Azure/AKSFlexNode/pull/465)).

### Changed

- Update the embedded Unbounded SDK to `v0.27.0` ([#479](https://github.com/Azure/AKSFlexNode/pull/479)).
- Refresh supplemental networking, offline-artifact, and NVIDIA GPU labs for AKS Flex Node `v0.3.0` and Unbounded `v0.21.0`, with recorded validation scopes. Correct offline agent staging, ARM egress, Gantry's loopback port conflict, and WireGuard host-port syntax.

### Fixed

- Create missing bootstrap host-root directories with traversable permissions under a private umask, without changing existing directories or credential-file permissions.
- Start enabled nspawn workers after reboot by making the daemon unit pull in `machines.target`.
- Handle a missing `machines.target` during preflight: warn for native online bootstrap, but fail for offline or containerized bootstrap; masked targets are always fatal.
- Stop and mask conflicting host kubelet and containerd services during nspawn bootstrap. Containerized agents preserve host containerd because it runs the agent ([#478](https://github.com/Azure/AKSFlexNode/pull/478)).

## [0.3.0] - 2026-11-04

### Added

- Support separate embedded kubeconfigs for host-agent and kubelet Kubernetes authentication ([#312](https://github.com/Azure/AKSFlexNode/pull/312)).

- Support for Azure Container Linux (experimental) and other hosts with a read-only `/usr`, and a Butane config, `scripts/aks-flex-node-bootstrap.bu`, that bootstraps a host provisioned by Ignition ([#323](https://github.com/Azure/AKSFlexNode/pull/323)).
- Experimental: run the agent on Azure Container Linux as privileged containers of its image, with nothing of the agent installed on the host. It needs Azure Container Linux 3.0.20261026 or later. Releases publish the image, `ghcr.io/azure/aks-flex-node-agent`, for `linux/amd64` and `linux/arm64`, and a Butane config, `scripts/aks-flex-node-agent-container.bu`, installs it. There, an `AgentUpgrade` names an image, as an `oci://` `downloadURL` with its digest as `sha256`. Paired agent and kubelet kubeconfigs, and Arc's identity, work there as on a host. `bootstrap.sh --installed-agent PATH`, or `AKS_FLEX_NODE_INSTALLED_AGENT`, runs an agent that's already installed rather than downloading one ([#370](https://github.com/Azure/AKSFlexNode/pull/370)).

### Changed

- Update Unbounded to v0.21.0, refreshing default worker rootfs images to v20261031 and exposing the host udev database read-only to NVIDIA workers.
- **Breaking change:** The agent's binaries and helpers move to `/opt/unbounded/agent`, and `aks-flex-node` is no longer on the default `PATH`; run `/opt/unbounded/agent/bin/aks-flex-node`. Hosts installed by an earlier release move there on their own after AgentUpgrades. `/opt` must allow running programs. `bootstrap.sh --install-dir` and `AKS_FLEX_NODE_INSTALL_DIR` are deprecated and ignored ([#323](https://github.com/Azure/AKSFlexNode/pull/323)).
- **Breaking change:** `AgentUpgrade` MachineOperations now require `parameters.sha256`, the SHA-256 of the compressed release archive. Requests with missing, blank, or malformed digests fail with `InvalidParameters`; mismatched digests fail before extraction or candidate execution. Update upgrade controllers and scripts to supply the digest for each target version and architecture from the release's `checksums.txt` before deploying agents with this requirement.

### Fixed

- An `AgentUpgrade`'s restart of the agent no longer comes up to a minute late ([#370](https://github.com/Azure/AKSFlexNode/pull/370)).
- Uninstall the agent service only after disabling it, removing its unit files, and reloading systemd, preventing self-uninstall from leaving stale systemd state ([#371](https://github.com/Azure/AKSFlexNode/pull/371)).
- Re-running `bootstrap.sh` on a host that was reset now installs the downloaded agent instead of leaving the service on the previous binary. Like `install.sh`, it removes the binary layout reset keeps, and refuses while the agent service is installed or active ([#376](https://github.com/Azure/AKSFlexNode/pull/376)).
- Reset now removes LocalDNS state and the nspawn lifecycle helper ([#323](https://github.com/Azure/AKSFlexNode/pull/323)).

## [0.2.0] - 2026-09-21

### Added

- Added scheduled cleanup for stale end-to-end test resources ([#310](https://github.com/Azure/AKSFlexNode/pull/310)).

### Changed

- Install and upgrade the `aks-flex-node` executable using atomic binary replacement ([#308](https://github.com/Azure/AKSFlexNode/pull/308)).
- Reorganized and expanded the design, configuration, getting-started, and operations documentation ([#322](https://github.com/Azure/AKSFlexNode/pull/322)).

### Fixed

- Made release publishing safe to rerun for an existing tag ([#304](https://github.com/Azure/AKSFlexNode/pull/304)).

[Unreleased]: https://github.com/Azure/AKSFlexNode/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/Azure/AKSFlexNode/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/Azure/AKSFlexNode/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/Azure/AKSFlexNode/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Azure/AKSFlexNode/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Azure/AKSFlexNode/compare/v0.1.11...v0.2.0
