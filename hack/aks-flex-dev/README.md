# AKS Flex Node dev lab

Bring up a public AKS cluster with Microsoft Entra ID and an **Azure Container Linux (ACL)** VM in one VNet.
Optionally join a second ACL VM running locally to the **same FlexNodes pool**.
Both use the same gallery build and `core` SSH account. The Azure VM uses its own
managed identity; the QEMU VM uses Azure Arc. ACL support is experimental.

```text
AKS system node ── Azure Flex VM      (two billable Azure VMs)
       └── optional public WireGuard gateway ── local QEMU Flex VM
                   (+ one billable Azure VM)
```

## Quick start

Copy `aks-flex-dev.sh` into a writable directory on **Linux x86_64**. It defaults to
AKSFlexNode v0.5.0 and Unbounded v0.21.0. You need Bash, Azure CLI
2.90+, kubectl 1.31+ (prefer 1.36), jq, curl, tar, OpenSSH and GNU coreutils.

```bash
chmod +x aks-flex-dev.sh
az login
export AZURE_SUBSCRIPTION_ID="$(az account show --query id -o tsv)"  # or set your subscription GUID
az extension add -n aks-preview --allow-preview true --version 22.0.0b8 --upgrade
az sig list-shared -l westus2 --shared-to tenant --query '[].name' -o tsv
export ACL_GALLERY='<unique name of the shared gallery containing acl-1es-eval>'
./aks-flex-dev.sh check
./aks-flex-dev.sh up
./aks-flex-dev.sh status
./aks-flex-dev.sh ssh azure
```

Use a subscription with access to the shared `acl-1es-eval` image in `westus2`,
AKS admin credentials, resource creation and pool role-assignment permissions.
If `check` reports missing previews, register `AKSFlexNodePreview` and `PutMachinePreview`
with `az feature register --namespace Microsoft.ContainerService --name NAME`.
Once both are `Registered`, run `az provider register -n Microsoft.ContainerService --wait`.

Defaults: `rg-aksflex-dev`, `aks-flex-dev`, `aksflexnodes`, `Standard_D4s_v6`, AKS
`1.36.2`. Override `RESOURCE_GROUP`, `CLUSTER_NAME`, `FLEX_POOL_NAME`, `VM_SIZE`,
`AZURE_VM_NAME`, `LOCAL_VM_NAME`, `LOCATION` or `ACL_IMAGE_VERSION` before first `up`.
Use a **new, dedicated group**. Keep `.aks-flex-dev/` private and beside the script:
it holds the pinned settings, SSH key, admin kubeconfig, downloads and optional VM disk.
Share only the script and README. `ACL_GALLERY` is saved on the first `up`.

## Choose or upgrade the agent

Use one of these options on `check`, `up`, `add-local` or `upgrade`. `check` prepares
the selected agent without deploying it. `up` and `add-local` skip active agents.

| Option | Agent source |
| --- | --- |
| `--version v0.5.0` | Published release (ACL: v0.3.0 or newer), checked against `checksums.txt`. `latest` resolves the latest stable release. |
| `--source DIR` | Local AKSFlexNode repository root, including uncommitted edits. |
| `--ref REF` | Branch, tag or commit from `Azure/AKSFlexNode` on GitHub, built in a temporary checkout. |
| `--binary FILE` | Prebuilt static Linux amd64 agent. `AGENT_BINARY` still works when no flag is given. |

Only source builds need Git and Go (version in the checkout's `go.mod`). The lab
keeps its ACL provisioning helpers and Unbounded-Net pinned independently.

```bash
# From hack/aks-flex-dev, choose one command for a running lab:
./aks-flex-dev.sh upgrade azure --source ../..
./aks-flex-dev.sh upgrade azure --ref main
./aks-flex-dev.sh upgrade local --binary /path/to/aks-flex-node-linux-amd64
./aks-flex-dev.sh upgrade all --version v0.5.0
./aks-flex-dev.sh status
```

`upgrade` runs the candidate's preflight and native blue/green activation over SSH,
then checks the running executable and node readiness. Identical binaries skip the
restart. `all` updates Azure first, then the local VM if configured; start it first
if stopped. A failure stops the sequence. See `.aks-flex-dev/<target>-upgrade.log`.
`status` reports the installed version and commit over SSH; source is `unknown` if
the lab has no matching deployment record.

## SSH from CorpNet

By default, the lab allows TCP 22 from your public IPv4 address (`SSH_SOURCE_IP`
or `api.ipify.org`). Use `./aks-flex-dev.sh up --corpnet` to allow the Azure
`CorpNetPublic` service tag instead. This skips IP discovery and keeps the VM's
public endpoint. You can also combine `--corpnet` with `--with-local`.

Change the existing rule without reprovisioning:

```bash
./aks-flex-dev.sh allow-ssh --corpnet  # replace the /32 with CorpNetPublic
./aks-flex-dev.sh allow-ssh --my-ip    # switch back to a single IP
```

`status` shows the saved mode. `up`, `add-local` and `allow-ssh` reuse it until
you switch back. A rejected tag never falls back to a public IP rule.

## Add the local VM

You need Python 3.10+, KVM, QEMU x86 with user networking, `qemu-img`, `qemu-nbd`,
OVMF, `rpm2cpio` and free loopback ports 2222 and 8299. The first run exports
the ACL image through a temporary Azure disk. You need disk export and Azure
Connected Machine onboarding permissions, plus `Microsoft.HybridCompute`,
`Microsoft.GuestConfiguration` and `Microsoft.HybridConnectivity` registered.

```bash
./aks-flex-dev.sh check --with-local
./aks-flex-dev.sh add-local     # or start both from scratch with: ./aks-flex-dev.sh up --with-local
./aks-flex-dev.sh status
./aks-flex-dev.sh ssh local
```

`add-local` connects the guest to Azure Arc using your workstation's Azure CLI
sign-in. The short-lived ARM credential travels over SSH to a temporary root-only
config in `/run`. Arc manages the guest's ongoing identity. No app registration,
Graph sign-in or client secret is needed. Only the Flex Node Agent Role on the
pool is granted. Both FlexNodes must be `Ready` with `Succeeded` ARM Machines.

**Experimental Arc installation:** ACL's `/usr` is read-only. The script verifies
the pinned Azure Linux Arc 1.71 RPM, extracts its `/opt` and `/var` files and
installs the packaged systemd units under `/etc`. This is a lab install outside
the RPM database. To inspect it, run `sudo /opt/azcmagent/bin/azcmagent show`
in the guest. `down` disconnects a running, reachable guest before removing the
dedicated resource group (including its Arc resource) and local state.

`start-local` boots just the VM for SSH in an existing lab. Use `add-local` to
finish a pending join. QEMU defaults to `LOCAL_CPUS=4` and `LOCAL_MEMORY_MB=4096`.
After a workstation reboot, rerun `add-local` to reuse the disk and Arc identity.
`stop-local` stops only QEMU. Keep its disk until the Arc machine is disconnected.

## Debug and clean up

```bash
./aks-flex-dev.sh status    # copy and run the printed export KUBECONFIG=... line
kubectl get nodes -o wide -L unbounded-cloud.io/site
kubectl -n unbounded-system get pods -o wide
./aks-flex-dev.sh ssh azure 'sudo journalctl -u aks-flex-node-agent -n 50 --no-pager'
./aks-flex-dev.sh ssh local 'sudo systemctl status aks-flex-node-agent'
./aks-flex-dev.sh ssh local 'sudo systemctl status himdsd'

# Test pod DNS and the kubelet logs callback; try flex-local-01 too.
node=flex-azure-01
kubectl run flex-smoke --restart=Never --image=busybox:1.36 \
  --overrides="{\"spec\":{\"nodeName\":\"$node\"}}" -- nslookup kubernetes.default.svc.cluster.local
kubectl logs -f flex-smoke --pod-running-timeout=2m
kubectl delete pod flex-smoke

./aks-flex-dev.sh down          # stops QEMU, deletes the tagged group and all local lab state
```

- **SSH:** `allow-ssh` refreshes the Azure SSH rule after an IP change.
  If direct SSH times out during `up`, the script remembers to use a temporary AKS
  pod for private SSH until `allow-ssh` runs. Force this route with
  `SSH_VIA_AKS=1 ./aks-flex-dev.sh ssh azure`. The pod exits after two hours at most.
  Check `.aks-flex-dev/{azure,local}-ssh.log` and `serial.log` (local console).
- **Join:** the script retries a 403 fetching pool data while roles propagate. Check
  `.aks-flex-dev/{azure,local}-bootstrap.log` for the last attempt. For a partial
  deployment, inspect the agent logs before resetting the affected node.
- **Networking:** avoid overlaps with `10.81.0.0/16`, `10.83.0.0/16`, `10.84.0.0/16`,
  `10.85.0.0/16` and `192.168.111.0/24`. If `kubectl logs` or `exec` stalls on a
  local pod, check `kubectl get gatewaypool flex-gw -o yaml` and UDP 51820–51899
  from your network to the gateway, including Azure subnet security rules. The
  tunnel MTU is 1280 to accommodate a 1360-byte workstation path.
