#!/usr/bin/env bash
# =============================================================================
# hack/e2e/lib/node-join-token.sh - Join / unjoin an AKS flex node using
#                                    bootstrap token auth
#
# Functions:
#   node_join_token   - Create bootstrap token/RBAC, deploy binary, run agent
#   node_unjoin_token - Simulate RP delete and verify node cleanup
# =============================================================================
set -euo pipefail

[[ -n "${_E2E_NODE_JOIN_TOKEN_LOADED:-}" ]] && return 0
readonly _E2E_NODE_JOIN_TOKEN_LOADED=1

# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

# ---------------------------------------------------------------------------
# node_join_token - Join the Token VM with the build under test or a release tag.
# The optional config directory must already exist on the host.
# ---------------------------------------------------------------------------
node_join_token() {
  local release="${1:-}" isolation="${2:-nspawn}" config_dir="${3:-}"
  case "${isolation}" in nspawn|none|container) ;; *) log_error "Unknown worker isolation: ${isolation}"; return 1 ;; esac
  log_section "Joining Token Node${release:+ with ${release}}"
  local start
  start=$(timer_start)

  local vm_ip
  vm_ip="$(state_get token_vm_ip)"
  local vm_private_ip
  vm_private_ip="$(state_get token_vm_private_ip)"
  local cluster_name
  cluster_name="$(state_get cluster_name)"
  local resource_group
  resource_group="$(state_get resource_group)"
  local subscription_id
  subscription_id="$(state_get subscription_id)"

  if [[ -z "${vm_private_ip}" ]] || ! is_valid_ipv4 "${vm_private_ip}"; then
    log_error "Invalid token VM private IP in state: '${vm_private_ip}'"
    return 1
  fi

  if [[ ! "${E2E_KUBELET_MAX_PODS}" =~ ^[0-9]+$ ]]; then
    log_error "E2E_KUBELET_MAX_PODS must be numeric, got '${E2E_KUBELET_MAX_PODS}'"
    return 1
  fi

  log_info "Setting up bootstrap token RBAC resources..."
  with_cluster_lock "${REPO_ROOT}/scripts/aks-flex-config" setup-node-rbac \
    --resource-group "${resource_group}" \
    --cluster-name "${cluster_name}" \
    --subscription "${subscription_id}"

  ensure_flex_controller

  log_info "Generating token config..."
  local config_file="${E2E_WORK_DIR}/config-token.json"
  with_cluster_lock "${REPO_ROOT}/scripts/aks-flex-config" generate-node-config \
    --resource-group "${resource_group}" \
    --cluster-name "${cluster_name}" \
    --subscription "${subscription_id}" \
    --agent-pool-name "${E2E_TARGET_AGENT_POOL_NAME}" \
    --bootstrap-token \
    --output "${config_file}"

  # The production approver uses this label to distinguish RP-issued tokens
  # from arbitrary bootstrap token Secrets.
  with_cluster_lock mark_e2e_bootstrap_token_aks_managed \
    "$(jq -er '.azure.bootstrapToken.token' "${config_file}")"

  jq \
    --arg nodeIP "${vm_private_ip}" \
    --arg isolation "${isolation}" \
    --arg configDir "${config_dir}" \
    --arg machineEndpointURL "${E2E_CONTROLLER_SERVICE_PROXY_PATH}" \
    --arg kubernetesVersion "${E2E_KUBERNETES_VERSION}" \
    --arg containerdVersion "${E2E_CONTAINERD_VERSION}" \
    --arg runcVersion "${E2E_RUNC_VERSION}" \
    --argjson maxPods "${E2E_KUBELET_MAX_PODS}" \
    --arg systemReservedCPU "${E2E_KUBELET_SYSTEM_RESERVED_CPU}" \
    --arg systemReservedMemory "${E2E_KUBELET_SYSTEM_RESERVED_MEMORY}" \
    --arg kubeReservedCPU "${E2E_KUBELET_KUBE_RESERVED_CPU}" \
    --arg kubeReservedMemory "${E2E_KUBELET_KUBE_RESERVED_MEMORY}" \
    '.agent.logLevel = "debug"
      | .bootstrap.isolation = $isolation
      | .bootstrap.experimental.containerIsolation = ($isolation == "container")
      | if $isolation == "nspawn" then . else .agent.machineReconcileInterval = "5s" end
      | .agent.machineClient.mode = "in-cluster"
      | .agent.machineClient.endpointUrl = $machineEndpointURL
      | .agent.requireMachineRegistration = true
      | .node.kubelet.nodeIP = $nodeIP
      | .node.maxPods = $maxPods
      | .node.kubelet.systemReserved = {"cpu": $systemReservedCPU, "memory": $systemReservedMemory}
      | .node.kubelet.kubeReserved = {"cpu": $kubeReservedCPU, "memory": $kubeReservedMemory}
      | .node.kubelet.verbosity = 2
      | .node.kubelet.imageGCHighThreshold = 85
      | if $configDir == "" then . else
          .node.kubelet.configDir = $configDir
          | if $isolation == "nspawn" then
              .bootstrap.additionalHostMounts += [{source: $configDir, readOnly: true}]
            else . end
        end
      | .node.kubelet.experimentalSettings = {
          "serializeImagePulls": false,
          "maxParallelImagePulls": 4,
          "imageGCHighThresholdPercent": 95,
          "logging": {"format": "text", "verbosity": 9}
        }
      | .components = (.components // {})
      | .components.kubernetes = $kubernetesVersion
      | .components.containerd = $containerdVersion
      | .components.runc = $runcVersion
      | del(.kubernetes, .containerd, .runc)' \
    "${config_file}" > "${config_file}.tmp"
  mv "${config_file}.tmp" "${config_file}"

  # Step 3: Publish the AKS Machine goal and deploy the agent.
  machine_configmap_upsert "$(state_get token_vm_name)" "${E2E_KUBERNETES_VERSION}" "${E2E_KUBERNETES_VERSION}"
  _deploy_and_start_agent "${vm_ip}" "${config_file}" "aks-flex-node-token" "${release}"

  log_success "Token node joined in $(timer_elapsed "${start}")s"
}

# ---------------------------------------------------------------------------
# node_unjoin_token - Simulate RP delete and verify node cleanup
# ---------------------------------------------------------------------------
node_unjoin_token() {
  log_section "Unjoining Token Node"
  local start
  start=$(timer_start)

  local vm_ip vm_name
  vm_ip="$(state_get token_vm_ip)"
  vm_name="$(state_get token_vm_name)"

  _rp_delete_unjoin_node "${vm_ip}" "${vm_name}"

  log_success "Token node unjoined in $(timer_elapsed "${start}")s"
}
