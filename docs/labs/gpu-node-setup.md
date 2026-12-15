# NVIDIA GPU Flex Node setup

How to add an NVIDIA GPU host to an AKS cluster as an AKS Flex Node.

> [!IMPORTANT]
> This lab covers an additional configuration for evaluation. Review its status, prerequisites, and version scope before use.
>
> **Status:** Validated evaluation scenario
>
> **Last validated:** 2026-11-08 with a non-zonal `Standard_NC24ads_A100_v4` VM in `eastus2`
>
> **Validated versions:** AKS `1.36.2`, AKS Flex Node `v0.3.0`, Unbounded `v0.21.0`, worker rootfs `v20261031`, NVIDIA driver `580.178.04`, and GPU Operator `v26.7.1`
>
> **Validated scope:** Host driver/MIG checks, managed-identity bootstrap, Azure Machine registration, Node readiness, GPU Operator/NFD health, one allocatable A100, a successful `nvidia-smi` Pod, reset, GPU-stack removal, and GPU VM/resource-group removal passed.
>
> **Validation toolchain:** Azure CLI `2.92.0`, `aks-preview` `22.0.0b8`, kubectl `1.36.2`, and Helm `3.19.0`
>
> **Version scope:** This procedure pins AKS Flex Node `v0.3.0` and GPU Operator `v26.7.1`. Validate the host image, driver, kernel, worker rootfs, and cluster GPU stack as one combination.
>
> **Host OS:** Ubuntu 24.04
>
> **Architecture:** amd64

## Overview

AKS Flex Node joins a prepared host to an AKS cluster. For GPU hosts there are two extra responsibilities that AKS Flex Node does **not** take on:

1. The host must already have a working **NVIDIA kernel driver** before bootstrap.
2. After the node joins, you must manually expose GPU devices and features in-cluster by installing the NVIDIA components your workloads need (for example, GPU Operator with Device Plugin and GFD, plus the optional DRA Driver when workloads use DRA).

Plan for both before you start.

### Automatic GPU instance type (development builds only)

This feature isn't part of the pinned `v0.3.0` lab or its validation results. Before kubelet registration, the host-installed agent checks the NVIDIA inventory with `nvidia-smi`. An explicitly configured `node.kubernetes.io/instance-type` takes precedence. Otherwise:

- **Azure GPU VM:** The agent recognizes the [Azure public cloud chassis asset tag](https://learn.microsoft.com/azure/virtual-machines/identify-azure-vm-from-guest) or cloud-init's `azure` cloud ID. It reads `vmSize` from Azure Instance Metadata Service and uses the exact value, for example `Standard_NC24ads_A100_v4`. If the lookup fails, the agent warns and continues without a label. It never substitutes a Flex SKU for a detected Azure VM.
- **Other NVIDIA hosts:** For 1, 2, 4, or 8 identical whole GPUs, the agent generates a GPU-only label such as `flex-a10-24gb-1x` or `flex-h100-80gb-8x`. It recognizes 24 GB A10 GPUs (22,528 to 24,576 MiB reported per GPU) and 80 GB A100 or H100 GPUs (80,896 to 81,920 MiB).

Both paths require matching device counts, identical model names and memory totals, and current and pending MIG modes disabled. Because A10 doesn't support MIG, the agent also accepts matching `N/A` or `[N/A]` modes for `NVIDIA A10`, `NVIDIA A10-24Q`, and `NVIDIA A10-24C` with full-size memory. [Fractional A10 profiles](https://learn.microsoft.com/azure/virtual-machines/sizes/gpu-accelerated/nvadsa10v5-series#accelerators) don't qualify on either path.

The agent warns and skips the label for incomplete or unsupported inventories, failed queries, or containerized agents. A host-installed agent can detect GPUs for an isolated worker. Hosts without NVIDIA GPUs skip detection. Existing driver and readiness checks still apply.

The label stays out of the AKS Machine goal. Repaves probe again. Worker restarts and in-place reapplications reuse the installed label; kubelet registration flags don't update an existing Node. The agent doesn't need GFD to generate the instance type and doesn't set `nvidia.com/*` labels. The steps below use GFD for those separate labels and the device plugin for schedulable GPUs.

**Private or confidential Azure VMs:** The size lookup goes directly to [IMDS](https://learn.microsoft.com/azure/virtual-machines/instance-metadata-service) (`169.254.169.254:80`) with a two-second timeout. It needs neither internet access nor a proxy. If the primary NIC is down, a guest firewall blocks IMDS, or an NSG explicitly denies `AzurePlatformIMDS`, the agent skips the automatic label. Bootstrap still needs the AKS API and, when using Azure VM managed identity, IMDS for authentication.

## Before you begin

- An Azure subscription and AKS cluster with `kubectl` admin access.
- Azure CLI 2.90.0 or later, signed in to the target subscription.
- `kubectl`, Helm, `curl`, and SSH/SCP tooling on your workstation.
- A GPU host with root or sudo access and outbound reach to the AKS API server.
- A GPU host image that already includes the NVIDIA driver.
- A 256 GiB host OS disk for the validated A100 configuration; the default 64 GiB disk reached kubelet disk-pressure thresholds after bootstrap and GPU Operator image pulls.
- Non-overlapping network ranges for the AKS cluster, host network, pods, services, and any connected networks.

## Driver and image contract

AKS Flex Node does **not** install the NVIDIA kernel driver. Pick an image where the driver is already baked in. The benefits:

- No first-boot driver build or DKMS failure.
- Deterministic driver version across nodes.
- Faster `Ready` time; no kernel-headers/reboot dance.
- Works in restricted networks.
- Failures point at the image, not at Flex Node bootstrap.

If the image has no driver, you own driver installation, signing for Secure Boot, and kernel-update rebuilds.

### Image options

1. **Ubuntu HPC marketplace image.** Use an Ubuntu 24.04 SKU and validate the selected image version in the target region and GPU family:
   - `microsoft-dsvm/ubuntu-hpc/2404-v100` — used on `Standard_NC24ads_A100_v4` with image version `24.04.2026092201` and NVIDIA driver `580.178.04`.
   - `microsoft-dsvm/ubuntu-hpc/2404-gb` — Grace/Blackwell variant; validate only with compatible hardware.
2. **Custom prebaked image.** Bake the NVIDIA driver, Fabric Manager (multi-GPU SXM), and any required signed kernel modules. Most portable fallback because you own the contract.
3. **Other GPU marketplace or partner images.** Treat as candidates to validate.

> **Note:** AKS managed GPU node pools are not a host-image option. They install the driver at boot through the AKS managed GPU bootstrap path, so the image itself is not baked with the driver and cannot be reused as-is by AKS Flex Node.

List and pin candidate Ubuntu HPC versions:

```bash
az vm image list-skus --publisher microsoft-dsvm --offer ubuntu-hpc --location <region> --output table
az vm image list --publisher microsoft-dsvm --offer ubuntu-hpc --sku "2404-v100" --location <region> --all --output table
```

## Cluster GPU stack (manual)

After the Flex node is `Ready`, **you must install the cluster GPU stack yourself**. AKS Flex Node does not deploy any of this. Install at least:

- **NVIDIA GPU Operator** — manages cluster GPU components. Set `driver.enabled=false` because the driver comes from the host image.
- **NVIDIA Device Plugin** — exposes GPU resources to Kubernetes.
- **GPU Feature Discovery (GFD)** — labels nodes with GPU product, driver, and count.
- **NVIDIA DRA Driver** — optional, only if your workloads use Dynamic Resource Allocation.

Install GPU Operator with driver and toolkit management disabled. If the cluster already has a GPU stack, review its configuration with its owner instead of installing a second stack or changing a shared release:

```bash
GPU_OPERATOR_VERSION="v26.7.1"
helm repo add nvidia https://helm.ngc.nvidia.com/nvidia && helm repo update
helm install --create-namespace -n gpu-operator gpu-operator nvidia/gpu-operator \
  --version "$GPU_OPERATOR_VERSION" \
  --set driver.enabled=false \
  --set toolkit.enabled=false \
  --set devicePlugin.enabled=true \
  --set gfd.enabled=true \
  --set 'validator.toolkit.env[0].name=NVIDIA_VISIBLE_DEVICES' \
  --set 'validator.toolkit.env[0].value=nvidia.com/gpu=all' || exit 1
```

The CDI-qualified validator value makes GPU Operator validate the runtime integration already supplied by AKS Flex Node instead of attempting legacy toolkit injection. Use your preferred NVIDIA path to install the optional DRA driver only when workloads request DRA `DeviceClass` resources.

Confirm the operator picked up the host driver and is not trying to install one:

```bash
kubectl -n gpu-operator get pods
kubectl get clusterpolicy -o jsonpath='{.items[0].spec.driver.enabled}'  # expect: false
kubectl get clusterpolicy -o jsonpath='{.items[0].spec.toolkit.enabled}' # expect: false
```

If you skip this step, the node will be `Ready` but pods will not get GPUs. Node Feature Discovery can also schedule on CPU nodes; restricted workers need mirrors for every GPU-stack image scheduled there, not just the CUDA workload image.

> **Optional:** NVIDIA DRA driver exposes GPUs through Kubernetes Dynamic Resource Allocation (`DeviceClass` names such as `gpu.nvidia.com`, `mig.nvidia.com`). In DRA clusters, a node can have GPU labels and DRA devices even when legacy `nvidia.com/gpu` capacity is `0`. Install only if your workloads use DRA.

## Provisioning path

Use direct host bootstrap: create the GPU VM or bare metal host yourself, install or select the GPU-capable image, then run AKS Flex Node bootstrap on that host.

## Direct host bootstrap

Use direct host bootstrap when you manage the GPU host lifecycle directly. This path is useful for a single validation VM, a manually provisioned bare metal host, or an environment where another system owns VM creation.

### 1. Provision a GPU-capable host

Create the VM or prepare the bare metal host with:

- Ubuntu 24.04.
- Outbound HTTPS reachability to the AKS API server.
- A GPU-capable image or prebaked custom image with the NVIDIA driver already installed.
- Any host-specific networking required to reach the AKS VNet, overlay, or gateway.

Before running AKS Flex Node, confirm the host driver works:

```bash
nvidia-smi
lsmod | grep nvidia
```

If these fail, fix the image or driver installation first. AKS Flex Node bootstrap should not be the first component to discover a missing or mismatched driver.

On an A100 host, also inspect MIG mode:

```bash
nvidia-smi --query-gpu=mig.mode.current --format=csv,noheader
```

A100 validation with MIG enabled but no GPU instances failed while generating the CDI specification. Disable MIG and reboot before bootstrap when the node should expose the full physical GPU, or create and validate the intended MIG layout before continuing:

```bash
sudo nvidia-smi -mig 0
sudo reboot
```

After reconnecting, confirm that `nvidia-smi` reports MIG mode as `Disabled`.

<a id="2-prepare-aks-bootstrap-credentials"></a>
### 2. Prepare the Azure identity

For an Azure GPU VM, enable a managed identity, assign it Flex Node Agent Role at the target ARM agent-pool scope, and ensure the Flex node pool exists by following the [identity-backed operator workflow](../usage/getting-started.md). For a host outside Azure, use its Azure Arc or service principal path.

Record the cluster resource ID and Flex pool name; you will export them on the GPU host after becoming root.

<a id="3-install-aks-flex-node-on-the-host"></a>
### 3. Bootstrap the host

On the GPU host, download and inspect the versioned bootstrap script instead of piping it to Bash:

```bash
sudo -i

export AKS_RESOURCE_ID="<full-aks-resource-id>"
export FLEX_POOL_NAME="aksflexnodes"
export AKS_FLEX_NODE_VERSION="v0.3.0"

install -d -m 0700 /run/aks-flex-node-bootstrap

curl -fsSLo /run/aks-flex-node-bootstrap/bootstrap.sh \
  "https://raw.githubusercontent.com/Azure/AKSFlexNode/${AKS_FLEX_NODE_VERSION}/scripts/bootstrap.sh"

chmod 0700 /run/aks-flex-node-bootstrap/bootstrap.sh
bash -n /run/aks-flex-node-bootstrap/bootstrap.sh
curl -fsSLo /run/aks-flex-node-bootstrap/checksums.txt \
  "https://github.com/Azure/AKSFlexNode/releases/download/${AKS_FLEX_NODE_VERSION}/checksums.txt"
AGENT_SHA256="$(awk '$2 == "aks-flex-node-linux-amd64.tar.gz" {print $1}' /run/aks-flex-node-bootstrap/checksums.txt)"
[[ "$AGENT_SHA256" =~ ^[0-9a-f]{64}$ ]] || exit 1

bash /run/aks-flex-node-bootstrap/bootstrap.sh \
  --auth msi \
  --fetch-bootstrap-data \
  --cluster-resource-id "$AKS_RESOURCE_ID" \
  --agent-pool-name "$FLEX_POOL_NAME" \
  --agent-version "$AKS_FLEX_NODE_VERSION" \
  --agent-sha256 "$AGENT_SHA256"

rm -f /run/aks-flex-node-bootstrap/bootstrap.sh /run/aks-flex-node-bootstrap/checksums.txt
```

Use `--msi-client-id` for a user-assigned identity. Use the corresponding Arc or service-principal command from the operator guide for a host that doesn't use Azure VM managed identity.

<a id="4-write-the-host-config"></a>
### 4. Confirm the NVIDIA runtime

AKS Flex Node generates the CDI specification and configures the NVIDIA container runtime inside the nspawn worker during bootstrap. Don't run `nvidia-ctk` manually on the host or inside the worker.

Before installing GPU Operator, confirm that the bootstrap output reports successful NVIDIA setup.

<a id="5-bootstrap-and-watch-the-node"></a>
### 5. Watch the node

From your workstation:

```bash
GPU_NODE_NAME="<gpu-flex-node-name>"
kubectl wait --for=create "node/${GPU_NODE_NAME}" --timeout=60s
kubectl wait --for=condition=Ready "node/${GPU_NODE_NAME}" --timeout=60s
kubectl get nodes -o wide
kubectl describe node "$GPU_NODE_NAME"
```

Continue when the node is `Ready`. Then install the cluster GPU stack from the **Cluster GPU stack (manual)** section. The host driver is local to the node; GPU Operator, Device Plugin, GFD, and optional DRA are cluster components.

## Validation

```bash
# Node Ready (then identify your GPU node name)
kubectl get nodes -o wide

# GPU labels (populated by GFD)
kubectl get node <gpu-flex-node-name> --show-labels | tr ',' '\n' | grep nvidia.com/gpu

# Host driver
nvidia-smi
lsmod | grep nvidia
```

Run a legacy GPU workload after `nvidia.com/gpu` becomes allocatable:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: nvidia-smi-validation
spec:
  restartPolicy: Never
  nodeName: <gpu-flex-node-name>
  runtimeClassName: nvidia
  containers:
  - name: nvidia-smi
    image: nvcr.io/nvidia/cuda:12.8.0-base-ubuntu24.04
    command: ["nvidia-smi"]
    resources:
      limits:
        nvidia.com/gpu: 1
```

Save the manifest as `nvidia-smi-validation.yaml`, replace the node name, and apply it from your Bash environment:

```bash
kubectl apply -f nvidia-smi-validation.yaml
kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/nvidia-smi-validation --timeout=120s || exit 1
kubectl logs nvidia-smi-validation
kubectl delete pod nvidia-smi-validation --wait=true --timeout=60s
```

If the wait fails, retain the Pod and inspect its status, events, and logs before cleanup.

Expect: node `Ready`, `nvidia.com/gpu.product` and `nvidia.com/gpu.count` labels present, `nvidia.com/gpu: 1` allocatable, the validation Pod succeeds, and `nvidia-smi` lists the GPU.

<a id="current-validation-blockers"></a>
## Validation result

The successful 2026-11-08 run used:

- AKS `1.36.2`, Unbounded `v0.21.0`, and AKS Flex Node `v0.3.0`;
- a non-zonal `Standard_NC24ads_A100_v4` in `eastus2`; family quota and the regional SKU offering were verified before allocation;
- Ubuntu HPC `microsoft-dsvm:ubuntu-hpc:2404-v100:24.04.2026092201`, kernel `6.8.0-1067-azure`, and NVIDIA driver `580.178.04`;
- a 256 GiB OS disk;
- MIG disabled before bootstrap;
- managed-identity online bootstrap;
- GPU Operator `v26.7.1` with driver and toolkit management disabled;
- the NVIDIA runtime managed by AKS Flex Node;
- GPU Operator toolkit management disabled and its toolkit validator configured to request the CDI-qualified `nvidia.com/gpu=all` device.

The Flex Node became `Ready`, GPU Feature Discovery labeled the node as `NVIDIA-A100-80GB-PCIe`, `nvidia.com/gpu: 1` became allocatable, and an `nvidia-smi` Pod completed successfully.


## Troubleshooting

| Symptom | Check |
| --- | --- |
| Node not `Ready` | `kubectl describe node`, kubelet logs in the nspawn worker, API-server reachability, and bootstrap credentials. |
| Node `Ready`, no GPU labels | GPU Operator and GFD installed? Did bootstrap complete NVIDIA setup? Does `nvidia-smi` work on the host? |
| Bootstrap fails because `nvidia-ctk` is missing inside the nspawn worker (exit `203`) | Check the nspawn rootfs image. The standard `agent-ubuntu2404` image lacks `nvidia-ctk`; use `agent-ubuntu2404-nvidia` instead. For offline bootstrap, [stage the NVIDIA image](aks-public-cluster-offline-bootstrap.md#stage-the-rootfs-image-as-a-local-oci-layout) and select it with `--bootstrap-oci-image`. |
| GPU Operator toolkit validation can't find `nvidia-smi` | Keep `toolkit.enabled=false` and set its validator's `NVIDIA_VISIBLE_DEVICES` to the CDI-qualified value `nvidia.com/gpu=all`. |
| GPU Operator complains about the driver | `driver.enabled` should be `false`. Fix the host image rather than asking GPU Operator to replace its driver. |
| Pods pending for GPU | Workload uses DRA but DRA driver isn't installed, or uses legacy `nvidia.com/gpu` but cluster is DRA-only. Match request style to install. |
| Driver version drift | Pin the image version. |

## Caveats

- AKS Flex Node does not install the NVIDIA kernel driver.
- AKS Flex Node does not install GPU Operator, Device Plugin, GFD, or DRA. These are manual.
- Image + driver + kernel + containerd versions are part of the GPU node contract. Record them per validation run.

## Clean up

Remove validation workloads created for this lab. If the GPU stack was installed only for evaluation, remove it by following the NVIDIA operator or plugin documentation for the exact version you installed.

To detach the Flex node, follow [Reset and uninstall](../usage/operations.md#reset-and-uninstall). Delete an Azure GPU VM or its dedicated resource group after host cleanup to stop compute charges, and verify deletion. Don't remove a shared cluster GPU stack while other GPU nodes depend on it.
