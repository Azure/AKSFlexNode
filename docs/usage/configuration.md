# Configuration

AKS Flex Node reads a JSON config file passed with `--config`.

```bash
aks-flex-node start --config /etc/aks-flex-node/config.json
```

Run the binary from where the install script put it, which the script prints. Once `start` has run, it is `/opt/unbounded/agent/bin/aks-flex-node`, which is not on the default `PATH`; see [Where the agent is installed](operations.md#where-the-agent-is-installed).

Before starting bootstrap, validate the same config with the non-mutating preflight command:

```bash
aks-flex-node preflight --config /etc/aks-flex-node/config.json
```

## Top-Level Sections

| Name | Type | Description |
|------|------|-------------|
| `azure` | object | Azure subscription, target AKS cluster, and authentication settings. |
| `agent` | object | Local agent logging and runtime behavior. |
| `components` | object | Kubernetes, container runtime, and sandbox image settings. |
| `bootstrap` | object | Bootstrap settings such as the rootfs OCI image. |
| `hostRouting` | object | Optional host IPv4 routes and route-overlap checks applied before the nspawn worker starts. |
| `networking` | object | Cluster networking settings and optional CNI plugin version override. |
| `node` | object | Kubelet, labels, taints, and node registration settings. |
| `npd` | object | Optional node-problem-detector version override. |

## Azure

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.subscriptionId` | string | Optional Azure subscription that owns the target AKS cluster. Defaults from `azure.targetCluster.resourceId` when omitted. | `44654aed-2753-4b88-9142-af7132933b6b` |
| `azure.tenantId` | string | Optional Microsoft Entra tenant ID used by authentication modes that require it. | `70a036f6-8e4d-4615-bad6-149c02e7720d` |
| `azure.cloud` | string | Optional Azure cloud environment label used as a fallback when `azure.resourceManagerEndpoint` is omitted. | `AzurePublicCloud` |
| `azure.resourceManagerEndpoint` | string | Optional Azure Resource Manager endpoint emitted by RP bootstrap data. When omitted, it is derived from `azure.cloud` and defaults to public Azure. | `https://management.azure.com` |
| `azure.targetCluster` | object | Target AKS cluster metadata. | `{}` |
| `azure.targetAgentPoolName` | string | Optional target AKS agent pool for FlexNode machine registration (`TargetAgentPoolName` in the agent config). Defaults to `aksflexnodes`. | `flexnode-edge` |

## Target Cluster

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.targetCluster.resourceId` | string | Full ARM resource ID of the AKS cluster. | `/subscriptions/<sub>/resourceGroups/<rg>/providers/Microsoft.ContainerService/managedClusters/<name>` |
| `azure.targetCluster.location` | string | Azure region of the AKS cluster. | `canadacentral` |

## Authentication

At least one join or Azure authentication method must be configured. `azure.bootstrapToken` can be combined with one Azure authentication method (`azure.arc`, `azure.managedIdentity`, or `azure.servicePrincipal`) so kubelet bootstrap and ARM Machine registration can use different credentials. Only one Azure authentication method can be enabled at a time. As an alternative to Kubernetes bootstrap credentials, `agent.kubeconfigData` and `node.kubelet.kubeconfigData` can provide a paired host-agent and kubelet identity.

For all three Azure identity modes, assign **Azure Kubernetes Service Flex Node
Agent Role** at
`${azure.targetCluster.resourceId}/agentPools/${azure.targetAgentPoolName}`.
See
[role assignment and migration](getting-started.md#assign-the-host-identitys-pool-scoped-role).
Use `scripts/bootstrap.sh --fetch-bootstrap-data` with the selected auth mode to
populate the Kubernetes bootstrap token, API server endpoint, and CA. Retain
those settings: the role authorizes ARM operations; Kubernetes access uses
separate token/CSR credentials.

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.bootstrapToken` | object | Kubernetes bootstrap token authentication. | `{ "token": "abcdef.0123456789abcdef" }` |
| `azure.managedIdentity` | object | Azure managed identity authentication for Azure VMs. | `{}` |
| `azure.arc` | object | Selects the system-assigned identity of an externally managed Azure Arc-enabled server. | `{ "enabled": true }` |
| `azure.servicePrincipal` | object | Service principal authentication using static app credentials. | `{ "clientId": "<client-id>" }` |

## Bootstrap Token

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.bootstrapToken.token` | string | Kubernetes bootstrap token in `<token-id>.<token-secret>` format. | `abcdef.0123456789abcdef` |

## Managed Identity

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.managedIdentity.clientId` | string | Optional client ID for user-assigned managed identity. Omit for system-assigned identity or single-identity hosts. | `00000000-0000-0000-0000-000000000000` |

## Azure Arc

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.arc.enabled` | boolean | Uses the connected host's Arc system-assigned identity for ARM authentication. The Arc agent lifecycle remains externally managed. | `true` |

Earlier configs can contain `azure.arc.machineName`, `azure.arc.resourceGroup`, `azure.arc.location`, or `azure.arc.tags`. The loader accepts these fields for compatibility, but AKS Flex Node doesn't use them. Don't add them to new configs.

## Service Principal

> [!WARNING]
> Don't place a service principal secret directly in the JSON config. Store the secret or certificate in a root-owned file with mode `0600`, and configure `clientSecretFile`.

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `azure.servicePrincipal.tenantId` | string | Microsoft Entra tenant ID for the service principal. | `70a036f6-8e4d-4615-bad6-149c02e7720d` |
| `azure.servicePrincipal.clientId` | string | Application client ID. | `00000000-0000-0000-0000-000000000000` |
| `azure.servicePrincipal.clientSecret` | string | Legacy inline application client secret. Mutually exclusive with `clientSecretFile`. Avoid this field because the secret becomes part of the config; use `clientSecretFile` instead. | `<client-secret>` |
| `azure.servicePrincipal.clientSecretFile` | string | Path to a protected regular file (no group/other access; for example, mode `0600`) containing either the application client secret or a PEM or unencrypted PFX certificate and private key. PFX certificate files must use a `.pfx` suffix. Certificate auth sends the leaf thumbprint in `x5t` and the public chain in `x5c` for Subject Name/Issuer compatibility. | `/run/credentials/aks-flex-node-sp` |

## Agent

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `agent.logLevel` | string | Agent log verbosity. | `info` |
| `agent.logDir` | string | Host directory for agent logs. | `/var/log/aks-flex-node` |
| `agent.kubeconfigData` | string | Optional complete embedded kubeconfig used by all host-side Kubernetes clients. Must be configured with `node.kubelet.kubeconfigData`. | `<kubeconfig YAML>` |
| `agent.nodeName` | string | Optional Kubernetes node name override. Defaults to the host hostname. | `edge-node-01` |
| `agent.machineClient.mode` | string | Machine source. Use `arm` for direct ARM reads or `in-cluster` for the in-cluster read-only endpoint via Kubernetes service proxy. | `arm` |
| `agent.machineClient.endpointUrl` | string | Backend endpoint. Optional in `arm` mode for dev-test ARM proxy use; required in `in-cluster` mode and must be an absolute Kubernetes API service-proxy path with no scheme or host. | `/api/v1/namespaces/kube-system/services/http:aks-flex-controller:80/proxy` |
| `agent.machineReconcileInterval` | duration string | Daemon interval for re-reading machine state. Uses Go duration syntax. | `10m` |
| `agent.requireMachineRegistration` | boolean | Fails bootstrap when the AKS machine resource cannot be read or created. When false, registration is best-effort. | `true` with Arc, service principal, or managed identity; otherwise `false` |
| `agent.machineOperationMode` | string | MachineOperation handling mode. | `auto` |

## Components

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `components.kubernetes` | string | Kubernetes version for kubelet and related binaries. For AKS joins, use the target cluster version. | `1.34.3` |
| `components.containerd` | string | Optional containerd version override. | `2.0.4` |
| `components.runc` | string | Optional runc version override. | `1.1.12` |
| `components.sandboxImage` | string | Optional CRI sandbox/pause image used by containerd. When omitted, the shared agent default is used. | `mcr.microsoft.com/oss/kubernetes/pause:3.9` |
| `components.gantry.disabled` | boolean | Optional breakglass setting that disables the Gantry containerd registry routing managed by the shared agent. Gantry is enabled by default when this setting or the `gantry` object is omitted. | `false` |

## Bootstrap

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `bootstrap.isolation` | string | Worker runtime: `nspawn` (default), `none` (host-native kubelet/containerd), or experimental `container` (OCI worker). Changing modes requires reset. | `none` |
| `bootstrap.experimental.containerIsolation` | boolean | Required explicit opt-in when `bootstrap.isolation` is `container`. Defaults to `false`. | `true` |
| `bootstrap.experimental.gpuInstanceType` | boolean | Enable [automatic GPU instance-type labeling](#gpu-instance-type) on this host at registration. Defaults to `false`. | `true` |
| `bootstrap.ociImage` | string | Optional nspawn rootfs OCI image used during bootstrap. When omitted, the shared agent default image selection is used. | `ghcr.io/example/aks-flex-node-rootfs:ubuntu-24.04` |
| `bootstrap.offlineArtifacts.source` | string | Optional complete offline binary artifact bundle source. Supports absolute paths, `file://`, and unauthenticated `oci://` artifact references. The value is rendered as a strict Go template with `.KubernetesVersion` and `.KubernetesVersionNoV`. Preflight treats missing host packages as fatal when this is set. | `/opt/aks-flex-node/artifacts/{{ .KubernetesVersion }}` |
| `bootstrap.additionalHostDevices` | array of strings | Optional extra host device nodes under `/dev` to expose to the nspawn machine in addition to devices discovered automatically by the shared agent. Entries must be clean absolute `/dev/...` paths. | `["/dev/uinput"]` |
| `bootstrap.additionalHostMounts` | array of objects | Optional non-device host paths to bind mount into the nspawn machine. `source` is required, `target` defaults to `source`, and `readOnly` defaults to `false`. Source and target must be clean absolute paths without whitespace, control characters, or `:`. Prefer read-only mounts unless write access is required. | `[{"source":"/opt/config","target":"/etc/config","readOnly":true}]` |
| `bootstrap.additionalRequiredServices` | array of strings | Optional host systemd service units that the nspawn machine requires and starts after. Use this when a host service must finish configuring or renaming devices before nspawn starts. | `["ib_rdma_configure.service"]` |

### Worker isolation and agent deployment

Worker isolation and the agent's own deployment are independent settings.

| Worker isolation | Host-installed agent | Containerized agent |
|------------------|----------------------|---------------------|
| `nspawn` | Supported | Existing support retained |
| `none` | Supported on a host without unmanaged kubelet/containerd | Not yet supported |
| `container` (OCI worker) | Experimental | Not yet supported |

Nspawn and none support disconnect tolerance with YurtHub and its kubelet client-certificate prerequisites. Exec-credential-only joins do not acquire that certificate. None soft restart preserves credentials and Hub state; repave restores direct API routing and clears Hub identity before replacing kubelet identity.

The containerized agent depends on host containerd. None's ownership checks reject that containerd, and an OCI worker would conflict with its socket at `/run/containerd`. Agent-container mounts and lifecycle helpers also need changes before either combination can work. Bootstrap refuses these combinations before host mutation.

**TODO:** Add containerized-agent support for none and OCI workers, resolving launcher ownership, socket/service separation, host mounts and lifecycle helpers while reusing the existing agent image-upgrade implementation.

## Host routing

Use `hostRouting` when a provider-installed route would otherwise shadow an AKS node, pod, service, or API server CIDR. The agent configures host routes before it starts the nspawn worker. These settings support IPv4 only.

> [!WARNING]
> An incorrect static route can interrupt host or cluster connectivity. Confirm the destination, gateway, and interface with your network administrator. Test route lookup before and after bootstrap with `ip -4 route get <address-in-cidr>`.

| Name | Type | Description | Default |
|------|------|-------------|---------|
| `hostRouting.staticRoutes.enabled` | boolean | Explicitly enables route installation. Set this to `true` when `routes` isn't empty. | `false` |
| `hostRouting.staticRoutes.routes` | array of objects | IPv4 routes installed with idempotent `ip -4 route replace` operations. | `[]` |
| `hostRouting.staticRoutes.routes[].destination` | string | Required IPv4 destination in CIDR notation. | None |
| `hostRouting.staticRoutes.routes[].gateway` | string | Optional IPv4 next hop. When omitted, the agent resolves the default gateway on the selected interface at boot. | Default IPv4 gateway |
| `hostRouting.staticRoutes.routes[].dev` | string | Optional outbound interface. When omitted, the agent resolves the interface from the default IPv4 route at boot. | Default IPv4 route interface |
| `hostRouting.staticRoutes.routes[].metric` | integer | Optional route metric. A value of `0` lets the kernel use its default. | `0` |
| `hostRouting.routeOverlap.expectedCidrs` | array of strings | IPv4 CIDRs that must resolve through the default outbound interface after static routes are applied. | `[]` |
| `hostRouting.routeOverlap.mode` | string | `WARN` logs overlap and allows startup. `STRICT` prevents the nspawn worker from starting when overlap remains. Values are case-insensitive. | `WARN` |

The agent installs `static-routes.service` when one or more static routes are configured. It installs `check-route-overlap.service` when host-routing setup is enabled. Both units run after `network-online.target` and before `systemd-nspawn@.service`; when static routes are present, the overlap check runs after the static-route unit.

This example installs more-specific routes for the pod and service CIDRs through the host's default IPv4 gateway and blocks worker startup if either CIDR still resolves through another interface:

```json
{
  "hostRouting": {
    "staticRoutes": {
      "enabled": true,
      "routes": [
        { "destination": "10.93.0.0/16" },
        { "destination": "10.94.0.0/16", "metric": 50 }
      ]
    },
    "routeOverlap": {
      "expectedCidrs": ["10.93.0.0/16", "10.94.0.0/16"],
      "mode": "STRICT"
    }
  }
}
```

When `routes` contains entries and `enabled` is `false`, `start` fails instead of installing the routes. Use `WARN` while evaluating an address plan and `STRICT` when an overlap must prevent the worker from starting.

## Networking

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `networking.dnsServiceIP` | string | Cluster DNS service IP. | `10.0.0.10` |
| `networking.cniVersion` | string | Optional CNI plugin version override. | `v1.6.2` |
| `networking.localDNS` | object | Optional AKS LocalDNS profile using the same `mode`, `vnetDNSOverrides`, and `kubeDNSOverrides` shape accepted by `az aks nodepool --localdns-config`. | `{ "mode": "Required" }` |

### AKS LocalDNS

AKS Flex Node accepts the official AKS LocalDNS JSON profile under
`networking.localDNS`. See [Configure LocalDNS in
AKS](https://learn.microsoft.com/azure/aks/localdns-custom) for the supported
fields and values. `Required` enables LocalDNS, `Disabled` disables it through
repave, and `Preferred` validates the profile without enabling the service.

```json
{
  "networking": {
    "dnsServiceIP": "10.0.0.10",
    "localDNS": {
      "mode": "Required",
      "vnetDNSOverrides": {
        ".": {
          "queryLogging": "Error",
          "protocol": "PreferUDP",
          "forwardDestination": "VnetDNS",
          "forwardPolicy": "Sequential",
          "maxConcurrent": 1000,
          "cacheDurationInSeconds": 3600,
          "serveStaleDurationInSeconds": 3600,
          "serveStale": "Immediate"
        }
      },
      "kubeDNSOverrides": {
        ".": {
          "queryLogging": "Error",
          "protocol": "ForceTCP",
          "forwardDestination": "ClusterCoreDNS",
          "forwardPolicy": "Sequential",
          "maxConcurrent": 1000,
          "cacheDurationInSeconds": 3600,
          "serveStaleDurationInSeconds": 3600,
          "serveStale": "Immediate"
        }
      }
    }
  }
}
```

## Node

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `node.maxPods` | integer | Maximum pods registered for the node. | `110` |
| `node.labels` | object | Labels applied during node registration. | `{ "workload": "edge" }` |
| `node.taints` | string array | Taints applied during node registration. | `["dedicated=edge:NoSchedule"]` |
| `node.kubelet` | object | Kubelet-specific settings. | `{}` |

### GPU instance type

By default, the agent preserves `node.kubernetes.io/instance-type` in `node.labels` on new hosts and repaves. To opt in on a host with NVIDIA GPUs, merge this setting into its agent configuration:

```json
{
  "bootstrap": {
    "experimental": {
      "gpuInstanceType": true
    }
  }
}
```

The host-installed agent checks the NVIDIA inventory with `nvidia-smi` on bootstrap and repave. It supplies the result to kubelet at registration, not as a custom AKS Machine label.

- On an Azure GPU VM, the agent uses the exact `vmSize` from [Azure Instance Metadata Service](https://learn.microsoft.com/azure/virtual-machines/instance-metadata-service), for example `Standard_NC24ads_A100_v4`. The request goes directly to `169.254.169.254` with a two-second timeout. If it fails, the agent doesn't substitute a `flex-*` value.
- On other hosts, the agent supports 1, 2, 4, or 8 identical whole A10 (24 GB), A100 (80 GB), or H100 (80 GB) GPUs. For example, eight supported H100s yield `flex-h100-80gb-8x`.

Detection requires matching device counts, model names and memory sizes, with MIG disabled or not applicable on full A10s. A containerized **agent** skips detection because it may see only some GPUs. An isolated **worker** can still use detection with a host-installed agent. If detection fails or is skipped, the agent omits the label rather than falling back to a manual value. Existing driver and readiness checks still apply.

**Migrating a host:** Check workloads that select the old value before opting in. Remove `node.kubernetes.io/instance-type` from `node.labels` in the host's `--config` file and any template that generates it. With detection enabled, a new or changed manual value fails validation. An unchanged entry, or one an older `nspawn` worker can't verify, won't block an upgrade. The agent warns on a conflict and uses the detected value at registration. After registering without the manual entry, you can't add it back while detection is enabled.

The agent reads the setting at startup. Changing it doesn't force a worker restart or update a live Node. Worker restarts reuse the applied detection result; repaves probe again. The agent doesn't revert label edits made with `kubectl`.

## Kubelet

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `node.kubelet.experimentalSettings` | object | Optional untyped additional `KubeletConfiguration` fields. Keys and types depend on the configured Kubernetes version. Existing typed Flex settings take precedence. | `{ "serializeImagePulls": false, "maxParallelImagePulls": 4 }` |
| `node.kubelet.configDir` | string | Optional clean absolute path inside the worker to kubelet configuration drop-ins. Sets `--config-dir`. | `/etc/kubernetes/kubelet.conf.d` |
| `node.kubelet.verbosity` | integer | Kubelet log verbosity. | `2` |
| `node.kubelet.imageGCHighThreshold` | integer | Image garbage collection high threshold percentage. | `85` |
| `node.kubelet.imageGCLowThreshold` | integer | Image garbage collection low threshold percentage. | `80` |
| `node.kubelet.kubeconfigData` | string | Optional complete embedded kubeconfig installed verbatim as `/var/lib/kubelet/kubeconfig` inside nspawn. Must be configured with `agent.kubeconfigData`. | `<kubeconfig YAML>` |
| `node.kubelet.clusterFQDN` | string | Kubernetes API server FQDN. Required for bootstrap token mode. | `example.hcp.canadacentral.azmk8s.io` |
| `node.kubelet.caCertData` | string | Base64-encoded cluster CA data. Required for bootstrap token mode. | `<base64-ca-data>` |
| `node.kubelet.nodeIP` | string | Optional node IP override for kubelet `--node-ip`. | `10.0.0.4` |
| `node.kubelet.serverTLSBootstrap` | boolean | Enable kubelet serving certificate rotation. Defaults to `true`; set to `false` to opt out. | `false` |
| `node.kubelet.systemReserved` | object | Optional system daemon resource reservation. Defaults to zero CPU and memory. | `{ "cpu": "50m", "memory": "100Mi" }` |
| `node.kubelet.kubeReserved` | object | Optional Kubernetes daemon resource reservation. By default, CPU follows the AKS core-based reservation tiers and memory is the lesser of `20 Mi` per maximum pod plus `50 Mi`, or 25% of host memory. | `{ "cpu": "200m", "memory": "650Mi" }` |
| `node.kubelet.imageCredentialProvider.configPath` | string | Optional absolute path inside the nspawn machine to a kubelet exec image credential provider configuration file or supported configuration directory. Must be set with `binDir`. | `/etc/kubernetes/credential-provider.yaml` |
| `node.kubelet.imageCredentialProvider.binDir` | string | Optional absolute path inside the nspawn machine containing exec image credential provider binaries. Must be set with `configPath`. | `/usr/local/lib/kubelet-credential-providers` |

Provider paths must be clean absolute machine paths without whitespace or systemd argument characters. Include the provider files in the OCI rootfs or expose them with read-only `bootstrap.additionalHostMounts`.

The image credential provider executes a plugin to obtain short-lived pull credentials; it does not place registry passwords or tokens in the FlexNode configuration. Do not store static registry credentials in this file or provider configuration.

### Experimental Kubelet Settings

`node.kubelet.experimentalSettings` passes additional fields to the SDK's kubelet configuration overlay in all worker modes. Flex does not validate the Kubernetes-version-specific schema or guarantee that a field is supported by every Kubernetes version. Choose keys and value types from the target version's `KubeletConfiguration` API.

Within the generated configuration, precedence is SDK baseline defaults, then experimental settings, then existing typed Flex settings (including their defaults), then SDK-owned settings. Nested fields merge without discarding unrelated siblings: extra `logging.format` can coexist with typed `verbosity`, which controls `logging.verbosity`. Attempts to supply SDK-owned fields such as authentication, `authorization.mode`, `clusterDNS`, or `containerRuntimeEndpoint` are rejected during configuration validation.

For Kubernetes 1.34, enable up to four concurrent image pulls with:

```json
{
  "node": {
    "kubelet": {
      "experimentalSettings": {
        "serializeImagePulls": false,
        "maxParallelImagePulls": 4
      }
    }
  }
}
```

`maxParallelImagePulls` must be positive; values greater than one require `serializeImagePulls: false`.

### Kubelet Configuration Drop-ins

Set `node.kubelet.configDir` to a directory that exists inside the worker. In `none` mode, this is a host path. In `nspawn`, expose the directory inside the guest, for example as a read-only [host bind mount](#additional-host-mounts). If the setting is omitted, the agent does not pass `--config-dir`.

```json
{
  "node": {
    "kubelet": {
      "configDir": "/etc/kubernetes/kubelet.conf.d"
    }
  }
}
```

Place `90-image-gc.conf` in that directory:

```yaml
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
imageGCHighThresholdPercent: 90
```

Kubelet loads `.conf` drop-ins at startup after reading the generated configuration. This file sets the effective image GC high threshold to `90`, overriding the generated value without changing the generated YAML.

### Kubelet Serving Certificates

The agent enables kubelet serving certificate rotation by default. Kubelet requests a signed TLS certificate for its HTTPS endpoint using the `kubernetes.io/kubelet-serving` signer. The cluster must approve and sign these requests, including renewals. Until the first certificate is issued, the node can be `Ready` while `kubectl logs`, `kubectl exec`, and `kubectl port-forward` fail. Check `kubectl get csr` for a pending serving request from `system:node:<node-name>`.

Existing nodes pick up the default when the agent regenerates their kubelet configuration and kubelet starts with it, such as during a repave. An agent-only upgrade does not change the running kubelet configuration. Serving certificate rotation does not change how kubelet authenticates to the API server.

### Embedded Agent And Kubelet Kubeconfigs

Use paired embedded kubeconfigs to configure host-agent and kubelet Kubernetes credentials separately. The authenticated identities can be the same or separate, but the kubelet must use the node's **system-assigned managed identity (SAMI)**. For an Arc-connected node, this is its Arc SAMI. The host agent can use that same SAMI or a separate identity with the required agent permissions. The two fields are optional, but they must be configured together; separate kubeconfigs do not by themselves provide identity or permission isolation.

In this mode:

- `agent.kubeconfigData` is authoritative for the host daemon manager, node watches, direct Kubernetes operations, and the in-cluster Machine endpoint.
- `node.kubelet.kubeconfigData` is written byte-for-byte to `/var/lib/kubelet/kubeconfig`; kubelet and Node Problem Detector use it.
- The active contexts must use the same API server and CA. A trailing server `/` and equivalent CA bundles with different PEM formatting or certificate order are accepted. `node.kubelet.clusterFQDN`, `node.kubelet.caCertData`, and `azure.bootstrapToken` are not required.
- If the kubelet uses impersonation, its `as` user must be `system:node:<agent.nodeName>`, using the resolved host name when `agent.nodeName` is omitted. Mismatched node names, API servers, and CAs are permanent configuration errors (exit status 78).
- Kubelet client certificate bootstrap and the daemon client-certificate provider are bypassed; the kubeconfig exec credentials remain authoritative. Any previously issued daemon client certificate and private key are removed when the daemon enters this mode.
- Arc can remain enabled for ARM authentication and makes the agent service depend on `himdsd.service`.

The kubeconfigs must be self-contained: use embedded CA, client certificate, and client key data rather than file references. Both active clusters must include matching CA data; unused clusters need not embed a CA. Token-file references are rejected. Exec commands must be absolute and available in the host for the agent kubeconfig or inside nspawn for the kubelet kubeconfig. The agent exec command must not use `/usr/local/bin/aks-flex-node`: host startup retires that seed binary. Use `/opt/unbounded/agent/bin/aks-flex-node` instead; the kubelet can still use `/usr/local/bin/aks-flex-node` inside nspawn. Host preflight checks the active agent exec command without running it and does not try to execute or locate the kubelet's container-only plugin.

The kubelet's `clientCAFile` also uses this CA to authenticate incoming API-server connections. This assumes the API endpoint's trust CA is the AKS cluster CA. An API proxy signed by a different CA can make `kubectl logs` and `kubectl exec` fail even if kubelet can connect to the proxy; that topology requires separate trust configuration and is not supported by these paired kubeconfig settings alone.

Entering paired mode removes `/etc/aks-flex-node/daemon-credentials`, including the daemon's previously issued client certificate and private key. Before switching back to bootstrap-token mode, obtain a **fresh bootstrap token**, remove both embedded kubeconfig fields, and supply the normal bootstrap API server and CA settings. Do not expect the retired daemon credentials to be restored.

The bootstrap script safely reads protected source files and embeds their exact content into the root-owned `0600` JSON config:

```bash
sudo ./scripts/bootstrap.sh \
  --auth arc \
  --agent-kubeconfig /run/aks-flex-node/agent.kubeconfig \
  --kubelet-kubeconfig /run/aks-flex-node/kubelet.kubeconfig
```

The source files must be absolute, non-symlink regular files with no group or other access. Equivalent environment variables are `AKS_FLEX_NODE_AGENT_KUBECONFIG` and `AKS_FLEX_NODE_KUBELET_KUBECONFIG`. On a fresh host, paired bootstrap also stages the agent at `/opt/unbounded/agent/bin/aks-flex-node` before preflight so the host exec command shown below already exists. When the agent runs in containers on Azure Container Linux, which is experimental, nothing is staged on the host: the agent's clients run the image's agent where the agent kubeconfig names `/opt/unbounded/agent/bin/aks-flex-node`; see [Azure Container Linux](azure-container-linux.md#install-and-join).

Each kubeconfig has a separately configured user entry. The agent kubeconfig does not
need impersonation when the authenticated Arc principal is bound directly to
the agent's Kubernetes permissions. The following excerpts use the same Arc
SAMI for both clients, with node-specific impersonation only in the kubelet
kubeconfig. For separate identities, configure the agent's own credential
and bind its principal to the agent roles; keep the node impersonation role
bound to the kubelet's SAMI.

These HIMDS excerpts describe credentials, not a complete nspawn authentication
setup: the kubelet also needs access to the HIMDS endpoint and challenge files
inside nspawn. The host agent's `himdsd.service` dependency does not provide
that container access. Arc-TPM paired-mode E2E validation is deferred until
the required feature is registered in the E2E subscription.

```yaml
# agent.kubeconfigData user excerpt
users:
- name: arc-himds
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /opt/unbounded/agent/bin/aks-flex-node
      args: ["token", "kubelogin", "--server-id", "6dae42f8-4368-4678-94ff-3960e28e3630"]
      interactiveMode: Never
      env:
      - name: AAD_LOGIN_METHOD
        value: msi
      - name: IMDS_ENDPOINT
        value: http://localhost:40342
      - name: IDENTITY_ENDPOINT
        value: http://localhost:40342/metadata/identity/oauth2/token
```

```yaml
# node.kubelet.kubeconfigData user excerpt
users:
- name: arc-himds-node
  user:
    as: system:node:<node-name>
    as-groups:
    - system:nodes
    exec:
      apiVersion: client.authentication.k8s.io/v1
      command: /usr/local/bin/aks-flex-node
      args: ["token", "kubelogin", "--server-id", "6dae42f8-4368-4678-94ff-3960e28e3630"]
      interactiveMode: Never
      env:
      - name: AAD_LOGIN_METHOD
        value: msi
      - name: IMDS_ENDPOINT
        value: http://localhost:40342
      - name: IDENTITY_ENDPOINT
        value: http://localhost:40342/metadata/identity/oauth2/token
```

Do not place long-lived tokens in either kubeconfig; use renewable exec
credentials.

Use Kubernetes RBAC to grant the Arc principal the agent's permissions directly
and constrain its kubelet impersonation targets. AKS clusters using Azure RBAC
for Kubernetes authorization evaluate Microsoft Entra principals through the
Azure authorizer instead, so this pattern requires
`aadProfile.enableAzureRbac=false`.

The following per-node example grants the agent principal direct read/watch
access to its own Node, and patch access to its status for the agent's
`DisconnectTolerance` condition, and lets the kubelet SAMI impersonate only the matching
`system:node:<node-name>` user and `system:nodes` group. When both placeholders
identify the same principal, the host agent's credential can also impersonate
the node: the Node-only direct permissions are not an isolation boundary.
This Node-only role requires `agent.machineOperationMode: disable`.
To use the default `auto` mode when the MachineOperation CRD is installed,
also grant the principal `get`, `list`, and `watch` on
`unbounded-cloud.io/machineoperations`, and `get`, `patch`, and `update` on
`unbounded-cloud.io/machineoperations/status`, as shown in
[`hack/controller-deployment/rbac.yaml`](../../hack/controller-deployment/rbac.yaml).
Set `<agent-principal-username>` and `<kubelet-sami-principal-username>` to the
underlying authenticated usernames, not the impersonated `system:node:<node-name>`
user. `auth whoami` honors kubeconfig impersonation and can fail before the
impersonation role is bound. Discover each principal with impersonation removed
from a protected temporary copy, leaving the source kubeconfigs unchanged.
For an Arc SAMI, the username is normally its principal object ID.

Run the following for each source kubeconfig, setting `<credential-context>` to
its active context. This uses the host's persistent agent binary for the kubelet
excerpt's exec command; stage that binary first and ensure the host can access
the same HIMDS endpoint and challenge files. Other credential plugins must
likewise be available where discovery runs.

```bash
(
  set -euo pipefail
  umask 077
  principal_dir=$(mktemp -d)
  principal_kubeconfig="$principal_dir/kubeconfig"
  trap 'rm -f -- "$principal_kubeconfig"; rmdir -- "$principal_dir"' EXIT
  kubectl --kubeconfig <source-kubeconfig> \
    --context <credential-context> --namespace kube-system \
    config view --raw --minify --flatten -o json |
    jq '.users[].user |= (
      del(.as, ."as-uid", ."as-groups", ."as-user-extra") |
      if .exec.command == "/usr/local/bin/aks-flex-node" then
        .exec.command = "/opt/unbounded/agent/bin/aks-flex-node"
      else . end
    )' > "$principal_kubeconfig"
  kubectl --kubeconfig "$principal_kubeconfig" \
    --context <credential-context> --namespace kube-system auth whoami
)
```

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: <node-name>-agent-node-reader
rules:
- apiGroups: [""]
  resources: ["nodes"]
  resourceNames: ["<node-name>"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["nodes/status"]
  resourceNames: ["<node-name>"]
  verbs: ["patch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: <node-name>-agent-node-reader
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: <node-name>-agent-node-reader
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: "<agent-principal-username>"
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: <node-name>-impersonator
rules:
- apiGroups: [""]
  resources: ["users"]
  resourceNames: ["system:node:<node-name>"]
  verbs: ["impersonate"]
- apiGroups: [""]
  resources: ["groups"]
  resourceNames: ["system:nodes"]
  verbs: ["impersonate"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: <node-name>-impersonator
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: <node-name>-impersonator
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: "<kubelet-sami-principal-username>"
```

When `agent.machineClient.mode` is `in-cluster`, also grant the **agent**
principal `get`, `update`, and `patch` on `services/proxy`, restricted to
`http:aks-flex-controller:80` in `kube-system`. The controller deployment
manifest linked above defines the `aks-flex-controller-service-proxy-reader`
Role; bind it to the agent identity:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: <node-name>-agent-service-proxy
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: aks-flex-controller-service-proxy-reader
subjects:
- apiGroup: rbac.authorization.k8s.io
  kind: User
  name: "<agent-principal-username>"
```

Kubernetes users and groups are identity strings, so the Node object does not
need to exist before impersonation succeeds. The Node authorizer recognizes
`system:node:<node-name>` in `system:nodes` and permits kubelet to create and
maintain its matching Node. The NodeRestriction admission plugin prevents that
identity from creating or modifying a different Node. The host agent does not
create the Node.

## Component Versions

| Name | Type | Description | Sample Value |
|------|------|-------------|--------------|
| `npd.version` | string | Optional node-problem-detector version override. NPD is temporarily disabled when `bootstrap.offlineArtifacts.source` is configured; preflight reports this as a warning until NPD is included in upstream Unbounded bootstrap artifacts. | `v1.35.1` |

## Legacy Config Compatibility

AKS Flex Node temporarily accepts the pre-RP config shape used by earlier builds. At load time, these legacy fields are adapted into the RP-shaped runtime config.

| Legacy Field | Runtime Config Field |
|--------------|----------------------|
| `kubernetes.version` | `components.kubernetes` |
| `containerd.version` | `components.containerd` |
| `runc.version` | `components.runc` |
| `cni.version` | `networking.cniVersion` |
| `node.kubelet.dnsServiceIP` | `networking.dnsServiceIP` |
| `node.kubelet.serverURL` | `node.kubelet.clusterFQDN` |

## Sample Configurations

### Bootstrap Token

Use this for the quickstart path where the host joins with Kubernetes TLS bootstrapping.

```json
{
  "azure": {
    "subscriptionId": "<subscription-id>",
    "tenantId": "<tenant-id>",
    "resourceManagerEndpoint": "https://management.azure.com",
    "targetAgentPoolName": "<agent-pool-name>",
    "bootstrapToken": {
      "token": "<token-id>.<token-secret>"
    },
    "arc": { "enabled": false },
    "targetCluster": {
      "resourceId": "<aks-resource-id>",
      "location": "<aks-location>"
    }
  },
  "node": {
    "kubelet": {
      "clusterFQDN": "<aks-api-server-fqdn>",
      "caCertData": "<base64-ca-data>"
    }
  },
  "networking": {
    "dnsServiceIP": "<cluster-dns-service-ip>"
  },
  "agent": {
    "logLevel": "info",
    "logDir": "/var/log/aks-flex-node"
  },
  "components": { "kubernetes": "<aks-kubernetes-version>" }
}
```

### Managed Identity

Use this for an Azure VM with a managed identity assigned.

```json
{
  "azure": {
    "subscriptionId": "<subscription-id>",
    "tenantId": "<tenant-id>",
    "resourceManagerEndpoint": "https://management.azure.com",
    "targetAgentPoolName": "<agent-pool-name>",
    "managedIdentity": {},
    "arc": { "enabled": false },
    "targetCluster": {
      "resourceId": "<aks-resource-id>",
      "location": "<aks-location>"
    }
  },
  "agent": {
    "logLevel": "info",
    "logDir": "/var/log/aks-flex-node"
  },
  "components": { "kubernetes": "<aks-kubernetes-version>" }
}
```

### Azure Arc

Use this when the host is already connected as an Arc-enabled server. Flex Node verifies the connection and consumes its system-assigned identity; it does not install, connect, disconnect, or remove the Arc agent.

```json
{
  "azure": {
    "subscriptionId": "<subscription-id>",
    "resourceManagerEndpoint": "https://management.azure.com",
    "targetAgentPoolName": "<agent-pool-name>",
    "arc": { "enabled": true },
    "bootstrapToken": { "token": "<fetched-bootstrap-token>" },
    "targetCluster": {
      "resourceId": "<aks-resource-id>",
      "location": "<aks-location>"
    }
  },
  "agent": {
    "logLevel": "info",
    "logDir": "/var/log/aks-flex-node"
  },
  "node": {
    "kubelet": {
      "clusterFQDN": "<fetched-api-server-fqdn>",
      "caCertData": "<fetched-base64-ca>"
    }
  },
  "components": { "kubernetes": "<aks-kubernetes-version>" }
}
```

The bootstrap token, API server FQDN, and CA are returned by `listBootstrapData`; use `scripts/bootstrap.sh --auth arc --fetch-bootstrap-data` rather than writing them manually.

### Service Principal

Use this when the host should authenticate with static service principal credentials.

```json
{
  "azure": {
    "subscriptionId": "<subscription-id>",
    "tenantId": "<tenant-id>",
    "resourceManagerEndpoint": "https://management.azure.com",
    "targetAgentPoolName": "<agent-pool-name>",
    "servicePrincipal": {
      "tenantId": "<tenant-id>",
      "clientId": "<client-id>",
      "clientSecretFile": "/run/credentials/aks-flex-node-sp"
    },
    "arc": { "enabled": false },
    "targetCluster": {
      "resourceId": "<aks-resource-id>",
      "location": "<aks-location>"
    }
  },
  "agent": {
    "logLevel": "info",
    "logDir": "/var/log/aks-flex-node"
  },
  "components": { "kubernetes": "<aks-kubernetes-version>" }
}
```

### Component Version Overrides

Add these sections when you need to pin runtime component versions explicitly.

```json
{
  "components": {
    "kubernetes": "1.34.3",
    "containerd": "2.0.4",
    "runc": "1.1.12",
    "sandboxImage": "mcr.microsoft.com/oss/kubernetes/pause:3.9"
  },
  "networking": {
    "cniVersion": "v1.6.2"
  },
  "npd": {
    "version": "v1.35.1"
  }
}
```

### Bootstrap Image And Offline Artifact Overrides

Add this section when you need to pin the nspawn rootfs image or use a complete offline binary artifact bundle. `offlineArtifacts.source` follows the Unbounded offline artifact bundle layout and includes `manifest.json` plus Kubernetes, containerd, runc, CNI, crictl, and optional sandbox image archive artifacts.

```json
{
  "bootstrap": {
    "ociImage": "ghcr.io/example/aks-flex-node-rootfs:ubuntu-24.04",
    "offlineArtifacts": {
      "source": "/opt/aks-flex-node/artifacts/{{ .KubernetesVersion }}"
    }
  }
}
```

### Additional Host Mounts

Use `bootstrap.additionalHostMounts` to expose host files or directories inside the nspawn worker. This is separate from `additionalHostDevices`, which is only for device nodes under `/dev`. The source is not required to exist during configuration validation, but it must exist when systemd-nspawn starts the machine. When `target` is omitted, the source path is also used inside the worker.

```json
{
  "bootstrap": {
    "additionalHostMounts": [
      {
        "source": "/opt/config",
        "target": "/etc/config",
        "readOnly": true
      },
      {
        "source": "/var/lib/shared-data"
      }
    ]
  }
}
```

Read-only entries render as systemd-nspawn `BindReadOnly=` directives; writable entries render as `Bind=` directives.

### Image Pull Credential Provider

Kubelet exec image credential providers can obtain short-lived registry credentials without storing tokens in the FlexNode config. The provider configuration and executable must exist inside the nspawn machine, either in the OCI rootfs or through host mounts:

```json
{
  "bootstrap": {
    "additionalHostMounts": [
      {
        "source": "/opt/aks-flex-node/credential-provider/config.yaml",
        "target": "/etc/kubernetes/credential-provider.yaml",
        "readOnly": true
      },
      {
        "source": "/opt/aks-flex-node/credential-provider/bin",
        "target": "/usr/local/lib/kubelet-credential-providers",
        "readOnly": true
      }
    ]
  },
  "node": {
    "kubelet": {
      "imageCredentialProvider": {
        "configPath": "/etc/kubernetes/credential-provider.yaml",
        "binDir": "/usr/local/lib/kubelet-credential-providers"
      }
    }
  }
}
```

Provider binaries must be executable before the machine starts. Mount provider assets read-only unless the provider explicitly requires writable state.
