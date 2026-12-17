#!/usr/bin/env bash
# Disposable Azure Container Linux Flex nodes. Copy this file anywhere; see README.md.
set -Eeuo pipefail
umask 077

usage() {
    cat <<'EOF'
aks-flex-dev.sh check [--with-local]  Check tools, subscription and gallery access
                up [--with-local]     Create or resume the lab
                add-local             Join QEMU with a pool-scoped Entra identity
                start-local           Boot just the local VM for SSH (no new join)
                upgrade azure|local|all SOURCE
                                      Switch running agents in place
                stop-local            Stop QEMU, keeping its disk and the Azure lab
                ssh azure|local [cmd] Open a shell or run a command as core
                allow-ssh             Refresh or change the Azure SSH rule
                status                Show nodes, sites and SSH endpoints
                down                  Remove lab, group and lab-created Entra app

Choose one agent source for check/up/add-local (default: v0.5.0), required for upgrade:
  --version TAG|latest   Published AKSFlexNode release
  --source DIR           Build a local checkout, including uncommitted edits
  --ref REF              Build a GitHub branch, tag or commit in a temporary checkout
  --binary FILE          Prebuilt Linux amd64 agent (also accepts AGENT_BINARY)

SSH source for check, up, add-local and allow-ssh (remembered after applying):
  --corpnet   CorpNetPublic service tag, without a public IP lookup
  --my-ip     SSH_SOURCE_IP or your detected public IPv4 address (default)
EOF
}
die() { echo "Error: $*" >&2; exit 1; }
step() { phase=$*; printf '\n==> %s\n' "$phase" >&2; }
phase=setup
trap 'echo "Failed: $phase (line $LINENO). Fix the error and rerun; see README.md for diagnostics." >&2' ERR

cmd=${1:-help}
with_local=false
ssh_mode=
selector=
selection=
case "$cmd" in
    check|up|add-local|allow-ssh|upgrade)
        shift
        if [[ $cmd == upgrade ]]; then
            case ${1:-} in azure|local|all) target=$1; shift;; *) die 'Specify upgrade azure, local or all';; esac
        fi
        if [[ $cmd == add-local ]]; then with_local=true; fi
        while (( $# )); do
            case "$1" in
                --with-local)
                    [[ $cmd == up || $cmd == check ]] || die "Unexpected --with-local for $cmd"
                    with_local=true ;;
                --corpnet|--my-ip)
                    [[ $cmd != upgrade ]] || die 'Use allow-ssh to change the SSH rule'
                    [[ ! $ssh_mode ]] || die 'Choose one SSH source: --corpnet or --my-ip'
                    ssh_mode=$1 ;;
                --version|--source|--ref|--binary)
                    [[ $cmd != allow-ssh ]] || die 'allow-ssh does not select an agent'
                    [[ ! $selector ]] || die 'Choose only one agent source'
                    [[ ${2:-} && $2 != -* ]] || die "Missing value for $1"
                    selector=$1; selection=$2; shift ;;
                *) die "Unexpected option for $cmd (see --help)" ;;
            esac
            shift
        done
        if [[ ! $selector && ${AGENT_BINARY:-} ]]; then selector=--binary; selection=$AGENT_BINARY; fi
        if [[ $cmd == upgrade && ! $selector ]]; then die 'Choose --version, --source, --ref or --binary'; fi ;;
    ssh) [[ ${2:-} == azure || ${2:-} == local ]] || die 'Specify ssh azure or ssh local' ;;
    status|start-local|stop-local|down) [[ $# == 1 ]] || die "Unexpected arguments for $cmd" ;;
    help|-h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
esac

state=$(cd -- "$(dirname -- "$0")" && pwd)/.aks-flex-dev
if [[ ! $ssh_mode ]]; then
    if [[ -e $state/corpnet ]]; then ssh_mode=--corpnet; else ssh_mode=--my-ip; fi
fi
export KUBECONFIG=$state/kubeconfig
key=$state/id_rsa
raw=https://raw.githubusercontent.com/Azure/AKSFlexNode/v0.5.0
agent_bin=/opt/unbounded/agent/bin/aks-flex-node
member=aks-flex-node-linux-amd64
work=
relay=
cleanup() {
    if [[ $work ]]; then rm -rf -- "$work"; fi
    if [[ $relay ]]; then kubectl delete pod "$relay" --ignore-not-found --wait=false >&2 || true; fi
}
trap cleanup EXIT
local_ip=127.0.0.1
local_port=2222
proxy=()

# Bind every command (including down) to the original subscription and names, even
# if the user switches Azure CLI defaults between runs. Never source a state file.
if [[ -s $state/lab ]]; then
    read -r sub region rg cluster pool vm guest size version owner gallery < "$state/lab"
    [[ $owner && ${AZURE_SUBSCRIPTION_ID:-$sub} == "$sub" ]] || die "Check $state/lab and AZURE_SUBSCRIPTION_ID"
else
    [[ $cmd != down ]] || { echo 'No lab here.'; exit 0; }
    [[ $cmd == check || $cmd == up ]] || die 'Run up first'
    command -v az >/dev/null || die 'Install Azure CLI and run az login'
    sub=${AZURE_SUBSCRIPTION_ID:-$(az account show --query id -o tsv)}
    region=${LOCATION:-westus2}
    rg=${RESOURCE_GROUP:-rg-aksflex-dev}
    cluster=${CLUSTER_NAME:-aks-flex-dev}
    pool=${FLEX_POOL_NAME:-aksflexnodes}
    vm=${AZURE_VM_NAME:-flex-azure-01}
    guest=${LOCAL_VM_NAME:-flex-local-01}
    size=${VM_SIZE:-Standard_D4s_v6}
    gallery=${ACL_GALLERY:-}
    [[ $gallery ]] || die 'Set ACL_GALLERY to the unique name of your shared ACL gallery (see README)'
    version=${ACL_IMAGE_VERSION:-latest}
    owner=$(cat /proc/sys/kernel/random/uuid)
fi
for value in "$sub" "$region" "$rg" "$cluster" "$pool" "$vm" "$guest" "$size" "$version" "$owner" "$gallery"; do
    [[ $value =~ ^[a-zA-Z0-9][a-zA-Z0-9._-]*$ ]] || die 'Invalid lab setting: use letters, digits, dots, underscores or hyphens'
done
[[ $vm != "$guest" ]] || die 'The two hostnames must differ'
image=/SharedGalleries/$gallery/Images/acl-1es-eval
aks_id=/subscriptions/$sub/resourceGroups/$rg/providers/Microsoft.ContainerService/managedClusters/$cluster
scope=$aks_id/agentPools/$pool
app_name=aks-flex-dev-$owner
local_pem=$state/local-agent.pem
azlab() { az "$@" --subscription "$sub" --only-show-errors; }
aks() { azlab aks "$@" -g "$rg" -n "$cluster"; }
query() { azlab "$@" -o tsv; }
group_exists() {
    exists=$(query group exists -n "$rg")
    [[ $exists == true || $exists == false ]] || die "Unexpected response checking $rg"
    if [[ $exists == true ]]; then verify_owner; fi
}
verify_owner() {
    local tag
    tag=$(query group show -n "$rg" --query tags.aksFlexDev)
    [[ $tag == "$owner" ]] || die "$rg isn't owned by this lab. Use a fresh RESOURCE_GROUP."
}

fetch() {
    local path=$state/$1 url=$2 digest=$3
    if [[ ! -f $path ]]; then
        curl -fsSL --retry 3 "$url" -o "$path.part"
        mv "$path.part" "$path"
    fi
    echo "$digest  $path" | sha256sum --check --status || die "Checksum mismatch: remove $path and retry"
}

# Microsoft Graph uses the CLI's current tenant, independent of --subscription.
check_tenant() {
    [[ $tenant && $(az account show --query tenantId -o tsv) == "$tenant" ]] ||
        die 'Select the lab subscription with az account set before managing the local identity'
}

# The UUID in the lab's owner tag also identifies the app. Never adopt or
# delete an app just because its display name matches, even after interruption.
lookup_app() {
    local apps filter="displayName eq '$app_name'"
    check_tenant
    if [[ -s $state/local-app ]]; then filter="appId eq '$(<"$state/local-app")'"; fi
    apps=$(az ad app list --filter "$filter" --query '[].{appId:appId,tags:tags}' -o json --only-show-errors) ||
        die 'Cannot access Microsoft Graph. Sign in with an approved Azure CLI session or supply an existing identity (see README).'
    client=$(jq -r '.[0].appId // empty' <<< "$apps")
    if [[ $client ]]; then
        if [[ ! -s $local_pem ]] || ! jq -e --arg tag "$app_name" 'length == 1 and (.[0].tags | index($tag) != null)' <<< "$apps" >/dev/null; then
            die 'Entra application ownership mismatch; check local lab state'
        fi
        if [[ -s $state/local-app && $(<"$state/local-app") != "$client" ]]; then die 'Entra application ID changed'; fi
    fi
}

check_identity() {
    tenant=$(query account show --query tenantId)
    principal=
    local guid='^[a-fA-F0-9-]{36}$'
    credential_flag=--sp-client-certificate-file
    if [[ ${LOCAL_CLIENT_ID:-}${LOCAL_SECRET_FILE:-}${LOCAL_CERT_FILE:-}${LOCAL_PRINCIPAL_ID:-} ]]; then
        [[ ! -e $local_pem && ! -e $state/local-app ]] || die 'This lab already uses its own Entra application'
        client=${LOCAL_CLIENT_ID:-}
        credential=${LOCAL_CERT_FILE:-${LOCAL_SECRET_FILE:-}}
        [[ $client =~ $guid && -f $credential && -s $credential && -r $credential ]] ||
            die 'Set LOCAL_CLIENT_ID and one of LOCAL_CERT_FILE or LOCAL_SECRET_FILE'
        if [[ ${LOCAL_SECRET_FILE:-} ]]; then
            [[ ! ${LOCAL_CERT_FILE:-} ]] || die 'Choose one local credential file'
            credential_flag=--sp-client-secret-file
        fi
        principal=${LOCAL_PRINCIPAL_ID:-}
        if [[ ! $principal ]]; then
            check_tenant
            principal=$(az ad sp show --id "$client" --query id -o tsv --only-show-errors)
        fi
        [[ $principal =~ $guid ]] || die 'Expected the service principal object ID (LOCAL_PRINCIPAL_ID)'
        if [[ -s $state/local-external && $(<"$state/local-external") != "$client $principal" ]]; then die 'Local identity changed'; fi
        return
    fi
    [[ ! -e $state/local-external ]] || die 'Supply the original external service principal settings for this lab'
    command -v openssl >/dev/null || die 'Install OpenSSL to create the local identity'
    credential=$local_pem
    if [[ -s $state/local-app && -s $state/local-principal ]]; then
        client=$(<"$state/local-app")
        principal=$(<"$state/local-principal")
        [[ $client =~ $guid && $principal =~ $guid && -s $local_pem ]] || die 'Incomplete local identity state'
    else
        step 'Checking Microsoft Graph access for the local identity'
        lookup_app
        if [[ ! $client && -s $state/local-app ]]; then die 'The saved Entra app was not found; check the active tenant'; fi
    fi
    if [[ -s $local_pem ]]; then
        openssl x509 -in "$local_pem" -checkend 0 -noout >/dev/null || die 'The local certificate is invalid or expired'
    fi
}

ensure_identity() {
    if [[ $credential != "$local_pem" ]]; then
        echo "$client $principal" > "$state/local-external"
        return
    fi
    if [[ ${principal:-} ]]; then return; fi
    step 'Preparing a certificate-backed Entra identity for the local VM'
    if [[ ! $client ]]; then
        if [[ ! -s $local_pem ]]; then
            openssl req -new -x509 -newkey rsa:3072 -nodes -sha256 -days 90 -subj "/CN=$app_name" \
                -keyout "$local_pem.part" -out "$state/local.crt" 2>"$state/openssl.log" || die "See $state/openssl.log"
            cat "$state/local.crt" >> "$local_pem.part"
            mv "$local_pem.part" "$local_pem"
        fi
        # Register only the public certificate, in the same request as the app.
        local cert body
        cert=$(openssl x509 -in "$local_pem" -outform DER | openssl base64 -A)
        body=$(jq -nc --arg name "$app_name" --arg cert "$cert" '{displayName:$name,tags:[$name],signInAudience:"AzureADMyOrg",
            keyCredentials:[{type:"AsymmetricX509Cert",usage:"Verify",key:$cert}]}')
        client=$(az rest --method post --url https://graph.microsoft.com/v1.0/applications --body "$body" \
            --query appId -o tsv --only-show-errors)
    fi
    [[ $client =~ ^[a-fA-F0-9-]{36}$ ]] || die 'Invalid application ID returned by Entra'
    echo "$client" > "$state/local-app"
    principal=$(az ad sp list --filter "appId eq '$client'" --query '[0].id' -o tsv --only-show-errors)
    if [[ ! $principal ]]; then
        principal=$(az ad sp create --id "$client" --query id -o tsv --only-show-errors) ||
            die 'Service principal creation failed; allow time for Entra replication, then rerun'
    fi
    [[ $principal =~ ^[a-fA-F0-9-]{36}$ ]] || die 'Invalid service principal ID returned by Entra'
    echo "$principal" > "$state/local-principal"
}

delete_identity() {
    if [[ ! -e $local_pem && ! -e $state/local-app ]]; then return; fi
    step 'Removing the lab-created application and its home-tenant service principal'
    tenant=$(query account show --query tenantId)
    lookup_app
    if [[ $client ]]; then az ad app delete --id "$client" --only-show-errors; fi
}

check() {
    step "Checking $region / $rg"
    local tools=(az kubectl curl jq ssh ssh-keygen sha256sum tar sort) tool cli preview feature
    [[ $(uname -sm) == 'Linux x86_64' ]] || die 'Run on Linux x86_64'
    if $with_local; then
        tools+=(python3 qemu-system-x86_64 qemu-img qemu-nbd)
        [[ -r /dev/kvm && -w /dev/kvm ]] || die 'Local VM needs access to /dev/kvm'
    fi
    for tool in "${tools[@]}"; do command -v "$tool" >/dev/null || die "Missing command: $tool"; done
    kubectl version --client -o json | jq -e '.clientVersion.minor | scan("^[0-9]+") | tonumber >= 31' >/dev/null || die 'Install kubectl >= 1.31'
    cli=$(az version -o json)
    preview=$(jq -r '.extensions["aks-preview"] // "missing"' <<< "$cli")
    cli=$(jq -r '.["azure-cli"]' <<< "$cli")
    printf 'Azure CLI %s; aks-preview %s\n' "$cli" "$preview"
    printf '%s\n' 2.90.0 "$cli" | sort -VC || die 'Upgrade Azure CLI to >= 2.90.0 and install aks-preview (see README)'
    if [[ $preview == missing ]] || ! printf '%s\n' 22.0.0b8 "$preview" | sort -VC; then
        die 'Install aks-preview >= 22.0.0b8 (see README)'
    fi
    for feature in AKSFlexNodePreview PutMachinePreview; do
        [[ $(query feature show --namespace Microsoft.ContainerService --name "$feature" --query properties.state) == Registered ]] || die "Register $feature first"
    done
    [[ $(query provider show -n Microsoft.ContainerService --query registrationState) == Registered ]] || die 'Register Microsoft.ContainerService'
    role=$(query role definition list --name 'Azure Kubernetes Service Flex Node Agent Role' --query "[?roleType=='BuiltInRole'].name | [0]")
    [[ $role ]] || die 'Flex Node Agent Role unavailable'
    version=$(query sig image-version show-shared --location "$region" --gallery-unique-name "$gallery" \
        --gallery-image-definition acl-1es-eval --gallery-image-version "$version" --query name)
    [[ $version =~ ^[0-9.]+$ ]] || die 'Could not resolve the ACL gallery image'
    echo "Azure Container Linux $version; AKS $cluster; pool $pool; SSH $ssh_mode"
    group_exists
    if [[ $exists == false && -e $KUBECONFIG ]]; then die 'Lab group disappeared. Run down to clear stale local state.'; fi
    if $with_local; then
        python3 -c 'import sys; sys.exit(sys.version_info < (3,10))' || die 'Install Python >= 3.10'
        check_identity
        if [[ $cmd == check ]]; then
            (
                tmp=$(mktemp -d)
                trap 'rm -rf -- "$tmp"' EXIT
                state=$tmp local_tools
            )
        fi
    fi
}

build_agent() {
    local tree=$1 revision pkg=github.com/Azure/AKSFlexNode/pkg/cmd/version
    [[ -f $tree/go.mod && -f $tree/scripts/bootstrap.sh ]] || die 'Expected the root of an AKSFlexNode checkout'
    revision=$(git -C "$tree" rev-parse --short=12 HEAD)
    if [[ $(git -C "$tree" status --porcelain) ]]; then revision+=-dirty; fi
    step "Building Linux amd64 agent at $revision"
    # No wall-clock build stamp: unchanged sources should yield the same digest.
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOWORK=off go -C "$tree" build -trimpath -buildvcs=false \
        -ldflags "-s -w -X $pkg.Version=dev -X $pkg.GitCommit=$revision" -o "$work/$member" ./cmd/aks-flex-node
    bootstrap=$tree/scripts/bootstrap.sh
}

prepare_agent() {
    local base digest commit tree
    work=$(mktemp -d)
    bootstrap=$work/bootstrap.sh
    archive=$work/agent.tgz
    case $selector in
        --ref|--source)
            if ! command -v go >/dev/null || ! command -v git >/dev/null; then die 'Building the agent requires Go and Git'; fi
            tree=$selection
            agent_origin=checkout
            if [[ $selector == --ref ]]; then
                git check-ref-format "refs/heads/$selection" || die 'Invalid Git ref'
                step "Resolving Azure/AKSFlexNode ref $selection"
                tree=$work/repo
                # Include history so abbreviated commit IDs resolve as well as branch names.
                git clone -q --no-checkout https://github.com/Azure/AKSFlexNode.git "$tree"
                commit=$(git -C "$tree" rev-parse -q --verify "refs/remotes/origin/$selection^{commit}" ||
                    git -C "$tree" rev-parse --verify --end-of-options "$selection^{commit}") || die "Unknown ref: $selection"
                git -C "$tree" checkout -q --detach "$commit"
                agent_origin=ref:$selection
            fi
            build_agent "$tree" ;;
        --binary)
            [[ -s $selection && -f $selection ]] || die 'Cannot read the selected agent binary'
            cp -- "$selection" "$work/$member"
            agent_origin=binary ;;
        *)
            selection=${selection:-v0.5.0}
            if [[ $selection == latest ]]; then
                selection=$(curl -fsSL --retry 3 https://api.github.com/repos/Azure/AKSFlexNode/releases/latest | jq -er .tag_name)
            fi
            [[ $selection =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]] || die 'Expected a release tag like v0.5.0 or latest'
            printf '%s\n' v0.3.0 "$selection" | sort -VC || die 'Use v0.3.0 or later for Azure Container Linux'
            step "Preparing AKSFlexNode $selection"
            agent_origin=release:$selection
            base=https://github.com/Azure/AKSFlexNode/releases/download/$selection
            digest=$(curl -fsSL --retry 3 "$base/checksums.txt" | awk -v file="$member.tar.gz" '$2==file {print $1}')
            [[ $digest =~ ^[a-f0-9]{64}$ ]] || die "No SHA-256 for $member.tar.gz in $selection"
            if [[ $selection == v0.5.0 && $digest != b4bdfdb8f5fc843f7ccf802ac2a6b9fa0242faf21992be819ddfd9357cadbe2f ]]; then
                die 'Release checksum differs from the pinned v0.5.0 digest'
            fi
            state=$work fetch agent.tgz "$base/$member.tar.gz" "$digest"
            if [[ $cmd != upgrade && $selection != v0.5.0 ]]; then
                curl -fsSL --retry 3 "https://raw.githubusercontent.com/Azure/AKSFlexNode/$selection/scripts/bootstrap.sh" -o "$bootstrap"
            fi ;;
    esac
    if [[ $cmd != upgrade ]]; then
        if [[ ! -f $bootstrap ]]; then
            state=$work fetch bootstrap.sh "$raw/scripts/bootstrap.sh" a9990f92cc888308b5997eb63546917d2c358199fca8c72f2bd42266aa38a284
        fi
        bash -n "$bootstrap"
    fi
    if [[ ! -f $archive ]]; then
        chmod 700 "$work/$member"
        tar -czf "$archive" -C "$work" "$member"
    fi
    archive_sha=$(sha256sum < "$archive" | cut -d' ' -f1)
    binary_sha=$(tar -xOzf "$archive" "$member" | sha256sum | cut -d' ' -f1)
}

prepare() {
    mkdir -p "$state"
    echo '*' > "$state/.gitignore"
    if [[ ! -s $state/lab ]]; then
        echo "$sub $region $rg $cluster $pool $vm $guest $size $version $owner $gallery" > "$state/lab"
    fi
    if [[ ! -f $key ]]; then ssh-keygen -q -t rsa -b 3072 -N '' -f "$key"; fi
    # Validate new labs before spending on Azure. On resume, defer downloads
    # and compilation until we know a host actually needs to join.
    if [[ ! -s $KUBECONFIG ]]; then prepare_agent; fi
    fetch unbounded.tgz https://github.com/Azure/unbounded/releases/download/v0.21.0/kubectl-unbounded-linux-amd64.tar.gz \
        468880f51a01880f6220b3b6f846d27d01a544b47c6a375dada3ca9c350d5db9
    tar -xzf "$state/unbounded.tgz" -C "$state" kubectl-unbounded
    if $with_local; then local_tools; fi
}

local_tools() {
    fetch acl.py "$raw/hack/acl/acl.py" 63a0bd2d314ba76bf5f5d9537bde7f29e41bd7b152961fdf6ea985ee8a8365c5
    fetch ukiboot.py "$raw/hack/acl/ukiboot.py" 91ecdde2cc18026f43cbe8719e4450d00f409d86f17c0240d5da0ec9899ed17a
    qemu_ctl check
}

site() {
    kubectl apply -f - <<EOF
apiVersion: unbounded-cloud.io/v1alpha3
kind: Site
metadata: {name: $1}
spec:
  nodeCidrs: [$2]
  podCidrAssignments: [{assignmentEnabled: true, cidrBlocks: [$3]}]
  manageCniPlugin: true
EOF
}

ensure_pool() {
    local name=$1 status
    shift
    status=$(query aks nodepool list -g "$rg" --cluster-name "$cluster" --query "[?name=='$name'].provisioningState | [0]")
    if [[ ! $status ]]; then
        azlab aks nodepool add -g "$rg" --cluster-name "$cluster" -n "$name" --mode User "$@" -o none
    elif [[ $status != Succeeded ]]; then
        die "$name pool is $status; check az aks operation show-latest -g $rg -n $cluster before retrying"
    fi
}

cluster_up() {
    step "Provisioning $cluster (one system node, bring-your-own CNI)"
    if [[ $exists == false ]]; then
        azlab group create -n "$rg" -l "$region" --tags "aksFlexDev=$owner" -o none
    fi
    verify_owner
    local vnet managed
    vnet=$(query network vnet list -g "$rg" --query "[?name=='flex-net'].id | [0]")
    if [[ ! $vnet ]]; then
        azlab network vnet create -g "$rg" -n flex-net --address-prefixes 10.81.0.0/16 \
            --subnet-name aks --subnet-prefixes 10.81.1.0/24 -o none
    fi
    subnet=$(query network vnet subnet show -g "$rg" --vnet-name flex-net -n aks --query id)
    managed=$(query aks list -g "$rg" --query "[?name=='$cluster'].name | [0]")
    if [[ ! $managed ]]; then
        aks create -l "$region" --enable-aad --kubernetes-version 1.36.2 --network-plugin none --node-count 1 \
            --node-vm-size "$size" --vnet-subnet-id "$subnet" --pod-cidr 10.83.0.0/16 \
            --service-cidr 10.84.0.0/16 --dns-service-ip 10.84.0.10 --ssh-key-value "$key.pub" -o none
    fi
    aks get-credentials --admin --file "$KUBECONFIG" --overwrite-existing -o none
    step 'Configuring Unbounded-Net and the FlexNodes pool'
    "$state/kubectl-unbounded" install --kubeconfig "$KUBECONFIG"
    # The Azure VM and managed nodes share a routed VNet and one Unbounded Site.
    site azure-site 10.81.0.0/16 10.83.0.0/16
    kubectl -n unbounded-system wait --for=create ds/unbounded-net-node --timeout=3m
    # A stopped Flex VM still has an unavailable CNI pod until we resume it below.
    kubectl wait --for=condition=Ready nodes -l kubernetes.azure.com/mode=system --timeout=5m
    local k8s
    k8s=$(aks show --query currentKubernetesVersion -o tsv)
    ensure_pool "$pool" --vm-set-type FlexNodes --kubernetes-version "$k8s" --max-pods 250 --max-unavailable 1
}

gateway() {
    step 'Connecting the QEMU site through the public WireGuard gateway'
    ensure_pool pubgw --node-count 1 --node-vm-size "$size" --vnet-subnet-id "$subnet" \
        --enable-node-public-ip --allowed-host-ports 51820-51899/udp --labels net.unbounded-cloud.io/gateway=public
    site local-site 192.168.111.0/24 10.85.0.0/16
    kubectl apply -f - <<'EOF'
apiVersion: net.unbounded-cloud.io/v1alpha1
kind: GatewayPool
metadata: {name: flex-gw}
spec:
  type: External
  nodeSelector: {net.unbounded-cloud.io/gateway: public}
  tunnelProtocol: WireGuard
---
apiVersion: net.unbounded-cloud.io/v1alpha1
kind: SiteGatewayPoolAssignment
metadata: {name: flex-sites}
spec:
  sites: [azure-site, local-site]
  gatewayPools: [flex-gw]
  tunnelProtocol: WireGuard
EOF
    kubectl wait --for='jsonpath={.status.nodes[*].externalIPs[*]}' gatewaypool/flex-gw --timeout=5m
}

allow_ssh() {
    local source=CorpNetPublic
    if [[ $ssh_mode == --my-ip ]]; then
        source=${SSH_SOURCE_IP:-$(curl -4fsS --max-time 15 https://api.ipify.org)}
        [[ $source =~ ^[0-9]+(\.[0-9]+){3}$ ]] || die 'Set SSH_SOURCE_IP to your public IPv4 address'
        source+=/32
    fi
    step "Allowing SSH from $source"
    azlab network nsg rule create -g "$rg" --nsg-name flex-ssh -n dev-ssh --priority 110 \
        --direction Inbound --protocol Tcp --access Allow --source-address-prefixes "$source" --destination-port-ranges 22 -o none
    # A rejected rule update must leave the previous preference intact.
    if [[ $ssh_mode == --corpnet ]]; then touch "$state/corpnet"; else rm -f "$state/corpnet"; fi
}

azure_up() {
    step "Provisioning $vm with ACL $version"
    local identity
    identity=$(query vm list -g "$rg" --query "[?name=='$vm'].identity.principalId | [0]")
    if [[ ! $identity ]]; then
        azlab network vnet subnet create -g "$rg" --vnet-name flex-net -n flex --address-prefixes 10.81.2.0/24 -o none
        azlab network nsg create -g "$rg" -n flex-ssh -o none
        # A bare core account on ACL can have /sbin/nologin. Provision access
        # independently of the agent, so a failed join is still debuggable.
        jq -n --arg key "$(cat "$key.pub")" '{ignition:{version:"3.4.0"},passwd:{users:[{
          name:"core",shell:"/bin/bash",groups:["sudo","systemd-journal"],sshAuthorizedKeys:[$key]}]}}' > "$state/azure.ign"
        azlab vm create -g "$rg" -n "$vm" --size "$size" --image "$image/Versions/$version" \
            --vnet-name flex-net --subnet flex --nsg flex-ssh --public-ip-sku Standard --assign-identity \
            --custom-data "$state/azure.ign" --admin-username core --ssh-key-values "$key.pub" -o none
        identity=$(query vm show -g "$rg" -n "$vm" --query identity.principalId)
    fi
    allow_ssh
    azure_ip=$(query vm show -d -g "$rg" -n "$vm" --query publicIps)
    [[ $azure_ip ]] || die "No public IP on $vm; check VM power state"
    echo "$azure_ip" > "$state/azure.ip"
    grant "$identity"
}

grant() {
    local assigned
    assigned=$(query role assignment list --scope "$scope" --role "$role" --assignee-object-id "$1" \
        --fill-principal-name false --fill-role-definition-name false --query '[0].id')
    if [[ ! $assigned ]]; then
        step "Granting Flex Node Agent Role on $pool"
        azlab role assignment create --scope "$scope" --role "$role" --assignee-object-id "$1" \
            --assignee-principal-type ServicePrincipal -o none
    fi
}

# Some networks allow SSH only over the VNet. Keep the key on the workstation;
# the temporary system-pool pod only carries the encrypted SSH stream.
private_ssh() {
    local host
    host=$(query vm show -d -g "$rg" -n "$vm" --query privateIps)
    [[ $host =~ ^[0-9]+(\.[0-9]+){3}$ ]] || die "No private IPv4 address on $vm"
    step "Using private SSH to $vm via AKS"
    local pod=flex-ssh-$$-$RANDOM
    kubectl run "$pod" --image=busybox:1.36 --restart=Never \
        --overrides='{"spec":{"automountServiceAccountToken":false,"activeDeadlineSeconds":7200,"nodeSelector":{"kubernetes.azure.com/mode":"system"}}}' \
        --command -- sleep 7200 >&2
    relay=$pod
    kubectl wait --for=condition=Ready "pod/$relay" --timeout=2m >&2
    proxy=(-o "ProxyCommand=kubectl exec -i $relay -- nc $host %p")
}

prefer_private() { [[ ${SSH_VIA_AKS:-0} == 1 || -e $state/private-ssh ]]; }

connect() {
    local host=$local_ip port=$local_port
    local opts=()
    if [[ $1 == azure ]]; then
        [[ -s $state/azure.ip ]] || die 'Azure VM is not ready yet. Run up first.'
        host=$(cat "$state/azure.ip"); port=22
        opts=("${proxy[@]}")
    elif [[ ! -e $state/local.qcow2 ]]; then
        die 'Run add-local first'
    fi
    shift
    ssh -i "$key" -p "$port" "${opts[@]}" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=12 \
        -o StrictHostKeyChecking=accept-new -o "UserKnownHostsFile=$state/known_hosts" "core@$host" "$@"
}

# Read the SSH stream directly: on some systems it's a socket and reopening
# /dev/stdin fails. Only fixed, script-owned paths are passed here.
upload() {
    connect "$1" "sudo bash -c 'umask 077; cat > $2'" < "$3"
}

join() {
    local target=$1 node=$2 deadline=$((SECONDS + 360)) attempt rc
    local log=$state/$target-bootstrap.log
    local auth=(--auth msi)
    step "Waiting for SSH on $node (try: $0 ssh $target)"
    if [[ $target == azure ]] && prefer_private; then private_ssh; fi
    until connect "$target" 'sudo -n true' 2> "$state/$target-ssh.log"; do
        if [[ $target == azure && ${#proxy[@]} == 0 ]] && grep -qi 'timed out' "$state/$target-ssh.log"; then
            private_ssh
            touch "$state/private-ssh"
            continue
        fi
        if (( SECONDS >= deadline )); then cat "$state/$target-ssh.log" >&2; die "Check SSH and sudo on $node"; fi
        sleep 5
    done
    if ! connect "$target" 'systemctl is-active --quiet aks-flex-node-agent'; then
        if [[ ! $work ]]; then prepare_agent; fi
        step "Bootstrapping $node (log: $log)"
        if [[ $target == local ]]; then
            connect local 'sudo install -d -m 700 /etc/aks-flex-node/credentials'
            upload local /etc/aks-flex-node/credentials/sp "$credential"
            auth=(--auth service-principal --sp-tenant-id "$tenant" --sp-client-id "$client" "$credential_flag" /etc/aks-flex-node/credentials/sp)
        fi
        upload "$target" /run/agent.tgz "$archive"
        upload "$target" /run/aks-flex-bootstrap.sh "$bootstrap"
        # Retry only the pool data fetch, before the agent starts mutating the host.
        for attempt in {1..6}; do
            if connect "$target" sudo bash /run/aks-flex-bootstrap.sh --fetch-bootstrap-data --cluster-resource-id "$aks_id" \
                --agent-pool-name "$pool" "${auth[@]}" --agent-url file:///run/agent.tgz --agent-sha256 "$archive_sha" 2>&1 | tee "$log"; then
                break
            else
                rc=$?
            fi
            if (( attempt == 6 )) || ! grep -qF 'fetch bootstrap data returned HTTP status 403' "$log"; then
                return "$rc"
            fi
            echo 'Waiting 30s for the pool role to propagate…' >&2
            sleep 30
        done
        echo "$binary_sha $agent_origin" > "$state/$target-agent"
        connect "$target" sudo rm -f /run/agent.tgz /run/aks-flex-bootstrap.sh
    elif [[ $selector ]]; then
        echo "$node is already running. Use 'upgrade $target' to change its agent."
    fi
    step "Waiting for $node to be Ready"
    kubectl wait --for=create "node/$node" --timeout=3m
    kubectl wait --for=condition=Ready "node/$node" --timeout=5m
    step "Verifying ARM Machine registration for $node in $pool"
    local machine
    deadline=$((SECONDS + 180))
    while true; do
        machine=$(query aks machine list -g "$rg" --cluster-name "$cluster" --nodepool-name "$pool" \
            --query "[?properties.kubernetes.nodeName=='$node'].properties.provisioningState | [0]")
        case $machine in
            Succeeded) echo "$node: ARM Machine Succeeded"; break ;;
            Failed|Canceled) die "ARM Machine $node: $machine" ;;
        esac
        (( SECONDS < deadline )) || die "ARM Machine $node: ${machine:-not found}. Check agent logs and pool role."
        sleep 10
    done
}

upgrade_node() {
    local dest=$1 node=$2 current dir log=$state/$1-upgrade.log
    step "Checking $node against $agent_origin"
    if [[ $dest == azure ]] && prefer_private; then private_ssh; fi
    current=$(connect "$dest" "sudo -n systemctl is-active --quiet aks-flex-node-agent && sudo -n sha256sum /proc/\$(systemctl show -p MainPID --value aks-flex-node-agent)/exe") ||
        die "Cannot inspect running agent on $node. Check '$0 ssh $dest' and the service."
    if [[ ${current%% *} == "$binary_sha" ]]; then
        echo 'Already running this exact binary; skipping activation.'
    else
        step "Activating $agent_origin on $node (log: $log)"
        dir=$(connect "$dest" sudo -n mktemp -d /var/tmp/aks-flex.XXXXXXXX)
        [[ $dir =~ ^/var/tmp/aks-flex\.[a-zA-Z0-9]{8}$ ]] || die "Unexpected staging directory on $node"
        upload "$dest" "$dir/agent.tgz" "$archive"
        # The candidate owns the blue/green switch, service restart and worker sync.
        connect "$dest" sudo -n bash -s -- "$dir" "$archive_sha" "$binary_sha" "$member" 2>&1 <<'REMOTE' | tee "$log"
set -euo pipefail
trap 'rm -rf -- "$1"' EXIT
cd "$1"
echo "$2  agent.tgz" | sha256sum -c -
tar -xOzf agent.tgz "$4" > candidate
echo "$3  candidate" | sha256sum -c -
chmod 700 candidate
./candidate version
./candidate agent-upgrade --preflight
./candidate agent-upgrade
systemctl is-active aks-flex-node-agent
pid=$(systemctl show -p MainPID --value aks-flex-node-agent)
echo "$3  /proc/$pid/exe" | sha256sum -c -
REMOTE
        echo "$binary_sha $agent_origin" > "$state/$dest-agent"
    fi
    kubectl wait --for=condition=Ready "node/$node" --timeout=5m
    agent_status "$dest"
}

agent_status() {
    local dest=$1 info hash saved origin=unknown
    if ! info=$(connect "$dest" "if sudo -n test -x $agent_bin; then sudo -n sha256sum $agent_bin && sudo -n $agent_bin version; else echo absent; fi" 2>/dev/null); then
        echo "Agent ($dest): unavailable over SSH"
        return
    fi
    if [[ $info == absent ]]; then echo "Agent ($dest): not installed"; return; fi
    hash=${info%% *}
    if [[ -s $state/$dest-agent ]]; then
        read -r saved origin < "$state/$dest-agent"
        if [[ $saved != "$hash" ]]; then origin=unknown; fi
    fi
    awk -v dest="$dest" -v origin="$origin" '/^Version:/ {v=$2} /^Git Commit:/ {print "Agent (" dest "): " v "  commit: " $3 "  source: " origin}' <<< "$info"
}

# Reuse the release's sparse gallery export and UKI first-boot support. Use
# unprivileged QEMU networking instead of the harness's kind bridge and TAP.
qemu_ctl() {
    ACL_IMAGE_RESOURCE_GROUP=$rg ACL_IMAGE_SUBSCRIPTION=$sub ACL_IMAGE_VERSION=$version \
    ACL_IMAGE_GALLERY_LOCATION=$region ACL_IMAGE_GALLERY_IMAGE=$image ACL_IMAGE_DIR=$state/images \
    ACL_STATE_DIR=$state ACL_SUBNET=192.168.111 ACL_VM_CPUS=${LOCAL_CPUS:-4} ACL_VM_MEMORY=${LOCAL_MEMORY_MB:-4096} \
        python3 -I - "$state" "$1" "$guest" "$local_port" <<'PY'
import json, shutil, sys
from pathlib import Path

state, action, name, port = sys.argv[1:]
sys.path.insert(0, state)
import acl

disk = acl.STATE / 'local.qcow2'
pid = acl.STATE / 'qemu.pid'
if acl.vm_running():
    proc = Path('/proc') / pid.read_text().strip() / 'cmdline'
    if str(disk).encode() not in proc.read_bytes():
        acl.die('Stale qemu.pid: verify the old VM is gone and remove the PID file')
    if action == 'stop':
        acl.stop_vm()
    sys.exit(0)
if action == 'stop':
    sys.exit(0)
code, template = acl.ovmf_firmware()
if action == 'check':
    sys.exit(0)

acl.NODE_NAME = name
acl.GATEWAY = '192.168.111.2'  # QEMU user-mode host alias
doc = acl.add_harness_access({'ignition': {'version': '3.4.0'}}, (acl.STATE / 'id_rsa.pub').read_text().strip())
network = doc['storage']['files'][1]['contents']
network['source'] = acl.data_url(f'''[Match]
MACAddress={acl.mac_address()}
[Network]
Address={acl.VM_IP}/24
Gateway={acl.GATEWAY}
DNS=192.168.111.3
''')
ign = acl.STATE / 'local.ign'
ign.write_text(json.dumps(doc))
args = acl.first_boot_kargs(f'http://{acl.GATEWAY}:{acl.SERVE_PORT}/local.ign')
acl.GATEWAY = '127.0.0.1'  # Only serve public boot settings on loopback.
variables = acl.STATE / 'OVMF_VARS.fd'
if not disk.exists():
    hosts = acl.STATE / 'known_hosts'
    if hosts.exists():
        acl.run(['ssh-keygen', '-R', f'[127.0.0.1]:{port}', '-f', str(hosts)])
    base = acl.gallery_image()
    tmp = disk.with_suffix('.part')
    acl.run(['qemu-img', 'create', '-q', '-f', 'qcow2', '-F', 'qcow2', '-b', str(base), str(tmp)])
    acl.ukiboot.patch_firstboot_cmdline(tmp, args)
    shutil.copyfile(template, variables)
    tmp.replace(disk)

def ssh_ready():
    if not acl.vm_running():
        acl.die(f'QEMU stopped; inspect {acl.STATE}/serial.log')
    return acl.run(['ssh', '-p', port, '-o', 'ConnectTimeout=4', '-o', 'BatchMode=yes',
                    '-o', 'IdentitiesOnly=yes', '-o', 'StrictHostKeyChecking=accept-new',
                    '-o', f'UserKnownHostsFile={acl.STATE}/known_hosts', '-i', str(acl.STATE / 'id_rsa'),
                    'core@127.0.0.1', 'true'], check=False, capture=True).returncode == 0

with acl.FileServer({'local.ign': ign}):
    acl.run(['qemu-system-x86_64', '-machine', 'q35', '-cpu', 'host', '-accel', 'kvm',
             '-m', acl.VM_MEMORY, '-smp', acl.VM_CPUS, '-display', 'none', '-daemonize',
             '-drive', f'if=pflash,format=raw,readonly=on,file={code}',
             '-drive', f'if=pflash,format=raw,file={variables}',
             '-drive', f'file={disk},format=qcow2,if=virtio',
             '-netdev', f'user,id=net0,net=192.168.111.0/24,hostfwd=tcp:127.0.0.1:{port}-{acl.VM_IP}:22',
             '-device', f'virtio-net-pci,netdev=net0,mac={acl.mac_address()}',
             '-pidfile', str(pid), '-serial', f'file:{acl.STATE}/serial.log'])
    acl.wait_until(f'SSH on {name}; inspect {acl.STATE}/serial.log', 360, ssh_ready)
PY
}

status() {
    echo "Region: $region   Group: $rg   Cluster: $cluster   ACL: $version   SSH: $ssh_mode"
    echo "export KUBECONFIG='$KUBECONFIG'"
    if [[ -s $state/azure.ip ]]; then
        echo "SSH: $0 ssh azure (core@$(cat "$state/azure.ip"))"
        if [[ $cmd == status && ${SSH_VIA_AKS:-0} == 1 ]]; then private_ssh; fi
        agent_status azure
    fi
    if [[ -e $state/local.qcow2 ]]; then
        echo "SSH: $0 ssh local (core@$local_ip:$local_port)"
        agent_status local
    fi
    if [[ -s $KUBECONFIG ]]; then
        kubectl get nodes -o wide -L unbounded-cloud.io/site
        kubectl get sites,gatewaypools
    fi
}

case "$cmd" in
    check) check; if [[ $selector ]]; then prepare_agent; fi ;;
    upgrade)
        if [[ $target == local && ! -e $state/local.qcow2 ]]; then die 'Run add-local first'; fi
        prepare_agent
        if [[ $target != local ]]; then upgrade_node azure "$vm"; fi
        if [[ $target == local || ( $target == all && -e $state/local.qcow2 ) ]]; then upgrade_node local "$guest"; fi ;;
    up|add-local)
        check
        prepare
        if $with_local; then ensure_identity; fi
        cluster_up
        azure_up
        join azure "$vm"
        if $with_local; then
            grant "$principal"
            gateway
            step "Starting $guest (console: $state/serial.log)"
            qemu_ctl start
            join local "$guest"
        fi
        status ;;
    ssh)
        shift
        if [[ $1 == azure ]] && prefer_private; then private_ssh; fi
        trap - ERR
        connect "$@" ;;
    start-local)
        verify_owner
        local_tools
        step "Booting $guest only (console: $state/serial.log)"
        qemu_ctl start
        echo "SSH: $0 ssh local. To register a new node with AKS, run $0 add-local." ;;
    stop-local) if [[ -e $state/qemu.pid ]]; then qemu_ctl stop; fi ;;
    status) status ;;
    allow-ssh) verify_owner; allow_ssh; rm -f "$state/private-ssh" ;;
    down)
        step "Removing lab $region / $rg"
        group_exists
        delete_identity
        if [[ -e $state/qemu.pid ]]; then qemu_ctl stop; fi
        if [[ $exists == true ]]; then azlab group delete -n "$rg" --yes; fi
        rm -rf -- "$state" ;;
esac
