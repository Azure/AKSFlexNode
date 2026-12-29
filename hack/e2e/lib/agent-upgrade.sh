#!/usr/bin/env bash
# =============================================================================
# AgentUpgrade blue/green, rollback, retry, and nspawn synchronization E2E test.
# =============================================================================
set -euo pipefail

[[ -n "${_E2E_AGENT_UPGRADE_LOADED:-}" ]] && return 0
readonly _E2E_AGENT_UPGRADE_LOADED=1

# shellcheck disable=SC1091
source "$(dirname "${BASH_SOURCE[0]}")/common.sh"

_agent_upgrade_ensure_api() {
  local unbounded_dir
  unbounded_dir="$(cd "${REPO_ROOT}" && go list -m -f '{{.Dir}}' github.com/Azure/unbounded)"
  kubectl apply -f "${unbounded_dir}/deploy/machina/crd/unbounded-cloud.io_machineoperations.yaml"
  kubectl wait --for=condition=Established \
    customresourcedefinition/machineoperations.unbounded-cloud.io --timeout=60s
}

_agent_upgrade_prepare_server() {
  local vm_ip="$1"
  local upload_path="/tmp/aks-flex-node-e2e-upgrade-binary"
  remote_copy "${E2E_BINARY}" "${vm_ip}" "${upload_path}"

  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
work=/opt/aks-flex-node-e2e-upgrade
sudo rm -rf "${work}"
sudo install -d -m 0755 "${work}"
sudo install -m 0755 /tmp/aks-flex-node-e2e-upgrade-binary "${work}/aks-flex-node-linux-amd64"
sudo tar -C "${work}" -czf "${work}/success.tar.gz" aks-flex-node-linux-amd64

cat >/tmp/aks-flex-node-e2e-broken <<'BROKEN'
#!/bin/sh
if [ "${1:-}" = "version" ]; then
  echo "e2e-forced-daemon-failure"
  exit 0
fi
exit 42
BROKEN
sudo install -m 0755 /tmp/aks-flex-node-e2e-broken "${work}/aks-flex-node-linux-amd64"
sudo tar -C "${work}" -czf "${work}/failure.tar.gz" aks-flex-node-linux-amd64
check_dir="$(mktemp -d)"
sudo tar -C "${check_dir}" -xzf "${work}/failure.tar.gz"
sudo "${check_dir}/aks-flex-node-linux-amd64" version >/dev/null
if sudo "${check_dir}/aks-flex-node-linux-amd64" agent >/dev/null 2>&1; then
  echo 'forced-failure archive unexpectedly starts the daemon command' >&2
  exit 1
fi
rm -rf "${check_dir}"
sudo install -m 0755 /tmp/aks-flex-node-e2e-upgrade-binary "${work}/aks-flex-node-linux-amd64"

sudo systemctl stop aks-flex-node-e2e-upgrade-server.service 2>/dev/null || true
sudo systemd-run --unit=aks-flex-node-e2e-upgrade-server.service \
  --property=WorkingDirectory="${work}" \
  /usr/bin/python3 -m http.server 18080 --bind 127.0.0.1 >/dev/null
for _ in $(seq 1 30); do
  if curl --silent --fail http://127.0.0.1:18080/success.tar.gz >/dev/null; then
    exit 0
  fi
  sleep 1
done
echo 'upgrade archive server did not become ready' >&2
exit 1
REMOTE
}

_agent_upgrade_digest() {
  local vm_ip="$1" archive="$2"
  remote_exec "${vm_ip}" "sha256sum /opt/aks-flex-node-e2e-upgrade/${archive} | awk '{print \$1}'"
}

_agent_upgrade_apply() {
  local operation="$1" vm_name="$2" archive="$3" digest="$4" token="$5" digest_parameter=""
  if [[ -n "${digest}" ]]; then
    digest_parameter="    sha256: ${digest}"
  fi
  cat <<EOF | kubectl apply -f -
apiVersion: unbounded-cloud.io/v1alpha3
kind: MachineOperation
metadata:
  name: ${operation}
spec:
  machineRef: ${vm_name}
  operationKind: AgentUpgrade
  parameters:
    downloadURL: http://127.0.0.1:18080/${archive}?sig=${token}
${digest_parameter}
  ttlSecondsAfterFinished: 3600
EOF
}

_agent_upgrade_wait_phase() {
  local operation="$1" phase="$2"
  if kubectl wait "machineoperation/${operation}" \
    --for="jsonpath={.status.phase}=${phase}" \
    --timeout="${E2E_AGENT_UPGRADE_TIMEOUT:-300}s"; then
    return 0
  fi
  log_error "MachineOperation ${operation} did not reach ${phase}"
  kubectl get machineoperation "${operation}" -o yaml || true
  return 1
}

_agent_upgrade_snapshot() {
  local vm_ip="$1"
  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
current="$(sudo readlink -f /opt/unbounded/agent/lib/aks-flex-node/aks-flex-node-current)"
machine="$(sudo python3 - <<'PY'
import json
with open('/etc/aks-flex-node/daemon-state.json', encoding='utf-8') as stream:
    print(json.load(stream)['activeMachine'])
PY
)"
host_digest="$(sudo sha256sum "${current}" | awk '{print $1}')"
nspawn_digest="$(sudo sha256sum "/var/lib/machines/${machine}/usr/local/bin/aks-flex-node" | awk '{print $1}')"
printf '%s|%s|%s|%s\n' "${current}" "${machine}" "${host_digest}" "${nspawn_digest}"
REMOTE
}

_agent_upgrade_assert_synchronized() {
  local vm_ip="$1" snapshot current machine host_digest nspawn_digest
  snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r current machine host_digest nspawn_digest <<<"${snapshot}"
  if [[ -z "${current}" || -z "${machine}" || "${host_digest}" != "${nspawn_digest}" ]]; then
    log_error "Host/nspawn agent mismatch: ${snapshot}"
    return 1
  fi
  log_info "Agent binary synchronized: slot=${current} machine=${machine} digest=${host_digest}"
}

# _agent_upgrade_validate_kubelet_auth restarts the kubelet in the active machine,
# and requires the node's Lease to be renewed after the restart, with the node
# Ready. The old kubelet renews about every 10s, so only a renewal stamped after
# the restart returned counts; both times come from the VM's clock. The token VM
# authenticates with the client certificate it was issued through TLS bootstrap,
# not through the agent as an exec credential plugin, so this shows the upgraded
# node's kubelet can restart and authenticate, not that the plugin works.
_agent_upgrade_validate_kubelet_auth() {
  local vm_name="$1" vm_ip="$2" restarted_at elapsed=0
  restarted_at="$(remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
machine="$(sudo python3 - <<'PY'
import json
with open('/etc/aks-flex-node/daemon-state.json', encoding='utf-8') as stream:
    print(json.load(stream)['activeMachine'])
PY
)"
sudo systemd-run --machine="${machine}" --quiet --pipe systemctl restart kubelet.service
date +%s.%N
REMOTE
)"
  restarted_at="$(tail -n 1 <<<"${restarted_at}")"
  if [[ ! "${restarted_at}" =~ ^[0-9]+\.[0-9]+$ ]]; then
    log_error "Could not read when the kubelet was restarted: ${restarted_at}"
    return 1
  fi

  while (( elapsed < 120 )); do
    local renew renewed_at ready
    renew="$(kubectl get lease "${vm_name}" -n kube-node-lease -o jsonpath='{.spec.renewTime}' 2>/dev/null || true)"
    ready="$(kubectl get node "${vm_name}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)"
    if [[ -n "${renew}" && "${ready}" == "True" ]] && renewed_at="$(date -d "${renew}" +%s.%N 2>/dev/null)" &&
      awk -v renewed="${renewed_at}" -v restarted="${restarted_at}" 'BEGIN { exit !(renewed > restarted) }'; then
      log_success "The restarted kubelet renewed its Lease at ${renew} and the node is Ready"
      return 0
    fi
    sleep 5
    elapsed=$((elapsed + 5))
  done
  log_error "The restarted kubelet did not renew its Lease after AgentUpgrade"
  return 1
}

_agent_upgrade_direct_activation() {
  local vm_name="$1" vm_ip="$2" before_snapshot before_slot before_digest after_snapshot after_slot after_digest
  before_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r before_slot _ before_digest _ <<<"${before_snapshot}"

  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
work=/opt/aks-flex-node-e2e-upgrade
candidate="${work}/aks-flex-node-direct-candidate"
current_link=/opt/unbounded/agent/lib/aks-flex-node/aks-flex-node-current
last_good_link=/opt/unbounded/agent/lib/aks-flex-node/aks-flex-node-last-good
# The unit names the link under the resolved host root.
unit_current="$(readlink -m /opt/unbounded/agent/lib/aks-flex-node)/aks-flex-node-current"
service=/etc/systemd/system/aks-flex-node-agent.service

sudo cp "${work}/aks-flex-node-linux-amd64" "${candidate}"
printf '\nAKS-FLEX-DIRECT-ACTIVATION-E2E\n' | sudo tee -a "${candidate}" >/dev/null
sudo chmod 0755 "${candidate}"
current_before="$(sudo readlink -f "${current_link}")"
last_good_before="$(sudo readlink -f "${last_good_link}")"
unit_before="$(sudo sha256sum "${service}" | awk '{print $1}')"

# An unusable temp directory catches executable snapshot regressions without
# changing host mounts or the service's environment.
sudo env TMPDIR=/dev/null "${candidate}" agent-upgrade --preflight | tee /tmp/direct-agent-upgrade-preflight.log
[[ "$(sudo readlink -f "${current_link}")" == "${current_before}" ]]
[[ "$(sudo readlink -f "${last_good_link}")" == "${last_good_before}" ]]
[[ "$(sudo sha256sum "${service}" | awk '{print $1}')" == "${unit_before}" ]]
sudo env TMPDIR=/dev/null "${candidate}" agent-upgrade | tee /tmp/direct-agent-upgrade.log
current_after="$(sudo readlink -f "${current_link}")"
[[ "${current_after}" != "${current_before}" ]]
[[ "$(sudo readlink -f "${last_good_link}")" == "${current_before}" ]]
[[ "$(sudo readlink -f /opt/unbounded/agent/bin/aks-flex-node)" == "${current_after}" ]]
[[ "$(sudo sha256sum "${candidate}" | awk '{print $1}')" == "$(sudo sha256sum "${current_after}" | awk '{print $1}')" ]]
sudo grep -Fq "ExecStart=${unit_current} agent" "${service}"
sudo systemctl is-active --quiet aks-flex-node-agent.service
pid="$(sudo systemctl show --property MainPID --value aks-flex-node-agent.service)"
[[ "$(sudo readlink -f "/proc/${pid}/exe")" == "${current_after}" ]]
[[ ! -e /etc/aks-flex-node/agent-upgrade-signal.json ]]
REMOTE

  after_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r after_slot _ after_digest _ <<<"${after_snapshot}"
  if [[ -z "${after_slot}" || "${after_slot}" == "${before_slot}" || "${after_digest}" == "${before_digest}" ]]; then
    log_error "Direct activation did not install a distinct inactive-slot candidate: before=${before_snapshot} after=${after_snapshot}"
    return 1
  fi
  _agent_upgrade_assert_synchronized "${vm_ip}"
  _agent_upgrade_validate_kubelet_auth "${vm_name}" "${vm_ip}"
  validate_node_joined "${vm_name}"
  log_success "Direct host activation preflight, switch, service health, and nspawn synchronization passed"
}

agent_upgrade_e2e() {
  log_section "Managed and Direct AgentUpgrade E2E"
  local vm_name vm_ip suffix success_digest failure_digest before before_slot success_snapshot success_slot success_binary_digest rollback_snapshot rollback_binary_digest retry_snapshot retry_binary_digest
  vm_name="$(state_get token_vm_name)"
  vm_ip="$(state_get token_vm_ip)"
  suffix="$(date +%s)"

  validate_node_joined "${vm_name}"
  _agent_upgrade_ensure_api
  # MachineOperation discovery occurs during daemon startup. Restart after the
  # CRD is established so this focused command also works on previously joined
  # environments where the API was absent.
  remote_exec "${vm_ip}" 'sudo systemctl restart aks-flex-node-agent.service'
  validate_node_joined "${vm_name}"
  _agent_upgrade_prepare_server "${vm_ip}"
  success_digest="$(_agent_upgrade_digest "${vm_ip}" success.tar.gz)"
  failure_digest="$(_agent_upgrade_digest "${vm_ip}" failure.tar.gz)"
  before="$(_agent_upgrade_snapshot "${vm_ip}")"
  before_slot="$(cut -d'|' -f1 <<<"${before}")"
  log_info "Pre-upgrade agent snapshot: ${before}"

  local rejection rejection_digest rejection_reason rejection_op actual_reason rejection_snapshot
  for rejection in missing-digest mismatched-digest; do
    rejection_digest=""
    rejection_reason="InvalidParameters"
    if [[ "${rejection}" == "mismatched-digest" ]]; then
      rejection_digest="${failure_digest}"
      rejection_reason="ExecutionFailed"
    fi
    rejection_op="agent-upgrade-${rejection}-${suffix}"
    _agent_upgrade_apply "${rejection_op}" "${vm_name}" success.tar.gz "${rejection_digest}" "${rejection}-${suffix}"
    _agent_upgrade_wait_phase "${rejection_op}" Failed
    actual_reason="$(kubectl get machineoperation "${rejection_op}" -o jsonpath='{.status.conditions[?(@.type=="Completed")].reason}')"
    if [[ "${actual_reason}" != "${rejection_reason}" ]]; then
      log_error "AgentUpgrade ${rejection_op} failed with ${actual_reason}, expected ${rejection_reason}"
      return 1
    fi
    rejection_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
    if [[ "${rejection_snapshot}" != "${before}" ]]; then
      log_error "Rejected AgentUpgrade changed the active binaries: before=${before} after=${rejection_snapshot}"
      return 1
    fi
    if kubectl get machineoperation "${rejection_op}" -o jsonpath='{.status.message}' | grep -q "${rejection}-${suffix}"; then
      log_error "Rejected AgentUpgrade status leaked sensitive URL query data"
      return 1
    fi
    remote_exec "${vm_ip}" 'sudo systemctl is-active --quiet aks-flex-node-agent.service && sudo test ! -e /etc/aks-flex-node/agent-upgrade-signal.json'
    log_success "AgentUpgrade rejected ${rejection} without changing the active binaries"
  done

  local success_op="agent-upgrade-success-${suffix}"
  _agent_upgrade_apply "${success_op}" "${vm_name}" success.tar.gz "${success_digest}" "success-${suffix}"
  _agent_upgrade_wait_phase "${success_op}" Complete
  validate_node_joined "${vm_name}"
  _agent_upgrade_assert_synchronized "${vm_ip}"
  success_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r success_slot _ success_binary_digest _ <<<"${success_snapshot}"
  if [[ -z "${success_slot}" || "${success_slot}" == "${before_slot}" ]]; then
    log_error "Successful AgentUpgrade did not switch the active binary slot: before=${before} after=${success_snapshot}"
    return 1
  fi

  # Restart kubelet and require a Lease renewal by the restarted kubelet, so the
  # upgraded node can still authenticate.
  _agent_upgrade_validate_kubelet_auth "${vm_name}" "${vm_ip}"

  local failure_op="agent-upgrade-rollback-${suffix}"
  _agent_upgrade_apply "${failure_op}" "${vm_name}" failure.tar.gz "${failure_digest}" "failure-${suffix}"
  _agent_upgrade_wait_phase "${failure_op}" Failed
  rollback_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r _ _ rollback_binary_digest _ <<<"${rollback_snapshot}"
  if [[ "${rollback_binary_digest}" != "${success_binary_digest}" ]]; then
    log_error "Rollback did not restore the successful candidate: success=${success_snapshot} rollback=${rollback_snapshot}"
    return 1
  fi
  if kubectl get machineoperation "${failure_op}" -o jsonpath='{.status.message}' | grep -q "failure-${suffix}"; then
    log_error "AgentUpgrade status leaked sensitive URL query data"
    return 1
  fi
  remote_exec "${vm_ip}" 'sudo systemctl is-active --quiet aks-flex-node-agent.service'
  _agent_upgrade_assert_synchronized "${vm_ip}"
  validate_node_joined "${vm_name}"

  local retry_op="agent-upgrade-retry-${suffix}"
  _agent_upgrade_apply "${retry_op}" "${vm_name}" success.tar.gz "${success_digest}" "retry-${suffix}"
  _agent_upgrade_wait_phase "${retry_op}" Complete
  retry_snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r _ _ retry_binary_digest _ <<<"${retry_snapshot}"
  if [[ "${retry_binary_digest}" != "${success_binary_digest}" ]]; then
    log_error "Retry did not install the expected successful candidate: ${retry_snapshot}"
    return 1
  fi
  _agent_upgrade_assert_synchronized "${vm_ip}"
  validate_node_joined "${vm_name}"

  _agent_upgrade_direct_activation "${vm_name}" "${vm_ip}"
  smoke_test "${vm_name}" "agent-upgrade"

  log_success "Managed AgentUpgrade success/rollback/retry and direct host activation E2E passed"
}

# ---------------------------------------------------------------------------
# host_root_migration_e2e - Move a host installed by a release before the host
# root to the build under test
# ---------------------------------------------------------------------------
# _host_root_migration_uninstall removes what the joins before it installed, and
# /opt/unbounded too. uninstall.sh keeps /opt/unbounded, which belongs to the
# host, but on the test VM only the agent uses it, and the "migrated" check has
# to see the directory this build creates, not one an earlier join of it left.
# The checks use sudo: the older release makes /usr/local/lib/aks-flex-node
# 0750, which the SSH user cannot look inside.
_host_root_migration_uninstall() {
  local vm_ip="$1"
  remote_copy "${REPO_ROOT}/scripts/uninstall.sh" "${vm_ip}" "/tmp/aks-flex-node-uninstall.sh"
  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
sudo bash /tmp/aks-flex-node-uninstall.sh --force
for path in /opt/unbounded/agent /opt/unbounded/agent.staging /usr/local/bin/aks-flex-node /usr/local/lib/aks-flex-node /etc/aks-flex-node; do
  if sudo test -e "${path}" || sudo test -L "${path}"; then
    echo "uninstall left ${path}" >&2
    exit 1
  fi
done
if sudo test -e /opt/unbounded || sudo test -L /opt/unbounded; then
  if ! sudo rmdir /opt/unbounded; then
    echo "cannot remove /opt/unbounded, which only the agent uses on the test VM:" >&2
    sudo ls -la /opt/unbounded >&2 || true
    exit 1
  fi
fi
REMOTE
}

# _host_root_migration_assert checks the host root. "legacy" is a host the older
# release installed, with no /opt/unbounded: the uninstall before it removed that,
# and the older release knows nothing of it. "migrated" is the same host once
# this build has run: /opt/unbounded/agent links to /usr/local, inside an
# /opt/unbounded the agent created 0755, and the unit and links the older release
# wrote are unchanged, so it could still be returned to.
_host_root_migration_assert() {
  local vm_ip="$1" state="$2"
  remote_exec "${vm_ip}" "STATE=${state} bash -s" <<'REMOTE'
set -euo pipefail
service=/etc/systemd/system/aks-flex-node-agent.service
case "${STATE}" in
  legacy)
    if sudo test -e /opt/unbounded || sudo test -L /opt/unbounded; then
      echo "/opt/unbounded exists before this build has run: $(ls -ld /opt/unbounded 2>&1)" >&2
      exit 1
    fi
    ;;
  migrated)
    if [[ ! -L /opt/unbounded/agent || "$(readlink /opt/unbounded/agent)" != /usr/local ]]; then
      echo "/opt/unbounded/agent is not a link to /usr/local: $(ls -ld /opt/unbounded/agent 2>&1)" >&2
      exit 1
    fi
    if [[ "$(stat -c '%a %U' /opt/unbounded)" != "755 root" ]]; then
      echo "/opt/unbounded is not 0755 root: $(ls -ld /opt/unbounded 2>&1)" >&2
      exit 1
    fi
    ;;
esac
[[ "$(readlink /usr/local/bin/aks-flex-node)" == /usr/local/lib/aks-flex-node/aks-flex-node-current ]] ||
  { echo "compatibility link is $(readlink /usr/local/bin/aks-flex-node)" >&2; exit 1; }
sudo grep -Fq "ExecStart=/usr/local/lib/aks-flex-node/aks-flex-node-current agent" "${service}" ||
  { echo "agent unit does not run the legacy current link:" >&2; sudo cat "${service}" >&2; exit 1; }
sudo systemctl is-active --quiet aks-flex-node-agent.service
REMOTE
}

# _host_root_migration_wait_moved waits for the daemon to move a linked host into
# a real /opt/unbounded/agent, then checks nothing is left of the older layout and
# the units and the running daemon follow the new one. The move takes two daemon
# starts: the first copies the files, points the units at them and restarts, and
# the restarted daemon removes the older layout, so the root is "moving" between.
_host_root_migration_wait_moved() {
  local vm_ip="$1"
  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
moved() {
  [[ -d /opt/unbounded/agent && ! -L /opt/unbounded/agent ]] || return 1
  sudo test ! -e /opt/unbounded/agent/.moving || return 1
  pid="$(systemctl show --property MainPID --value aks-flex-node-agent.service)"
  [[ "${pid:-0}" -gt 0 && "$(sudo readlink -f "/proc/${pid}/exe")" == /opt/unbounded/agent/lib/aks-flex-node/* ]]
}
for _ in $(seq 1 60); do
  moved && break
  sleep 5
done
if ! moved; then
  echo "the host was not moved to /opt/unbounded/agent: $(ls -ld /opt/unbounded/agent 2>&1)" >&2
  sudo journalctl -u aks-flex-node-agent.service -n 50 --no-pager >&2 || true
  exit 1
fi
for path in /opt/unbounded/agent.staging /usr/local/bin/aks-flex-node /usr/local/lib/aks-flex-node \
  /usr/local/bin/unbounded-agent-nspawn-lifecycle /etc/aks-flex-node/host-root-agents; do
  if sudo test -e "${path}" || sudo test -L "${path}"; then
    echo "${path} is left after the move" >&2
    exit 1
  fi
done
sudo grep -Fq "ExecStart=/opt/unbounded/agent/lib/aks-flex-node/aks-flex-node-current agent" \
  /etc/systemd/system/aks-flex-node-agent.service ||
  { echo "agent unit does not run the moved current link" >&2; exit 1; }
sudo systemctl is-active --quiet aks-flex-node-agent.service
REMOTE
}

# _host_root_migration_assert_helper checks a moved host's nspawn lifecycle
# hooks: every one starts the agent's nspawn lifecycle units, which run the agent
# under /opt/unbounded/agent, and the helper beside it, kept for hooks an earlier
# release writes, is a link to the running agent's binary. The move copies the
# earlier release's helper, and converging the agent's files replaces it.
_host_root_migration_assert_helper() {
  local vm_ip="$1"
  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
helper=/opt/unbounded/agent/bin/unbounded-agent-nspawn-lifecycle
binary=/opt/unbounded/agent/bin/aks-flex-node
pid="$(systemctl show --property MainPID --value aks-flex-node-agent.service)"
[[ "${pid:-0}" -gt 0 ]] || { echo "aks-flex-node-agent.service is not running" >&2; exit 1; }
running="$(sudo readlink -f "/proc/${pid}/exe")"
[[ "$(sudo readlink "${helper}")" == aks-flex-node ]] ||
  { echo "${helper} is not a link to aks-flex-node: $(sudo ls -l "${helper}")" >&2; exit 1; }
sudo cmp -s "${helper}" "${running}" ||
  { echo "${helper} is not the running agent's binary ${running}" >&2; exit 1; }
hooks="$(sudo sh -c 'grep -h "^ExecStartPost=" /etc/systemd/system/systemd-nspawn@*.service.d/override.conf; \
  grep -h "^ExecStart=" /etc/systemd/system/unbounded-agent-regenerate-config@*.service' 2>/dev/null || true)"
[[ -n "${hooks}" ]] || { echo "found no nspawn lifecycle hooks" >&2; exit 1; }
if grep -v -x -E 'Exec(Start|StartPost)=/usr/bin/systemctl start aks-flex-node-nspawn-(pre|post)-start@%i\.service' <<<"${hooks}"; then
  echo "nspawn lifecycle hooks do not all start the agent's nspawn lifecycle units" >&2
  exit 1
fi
for phase in pre-start post-start; do
  sudo grep -Fqx "ExecStart=${binary} nspawn-lifecycle ${phase} %i" "/etc/systemd/system/aks-flex-node-nspawn-${phase}@.service" ||
    { echo "aks-flex-node-nspawn-${phase}@.service does not run ${binary}" >&2; exit 1; }
done
REMOTE
}

# _host_root_migration_noexec mounts /opt noexec ("on") or restores it ("off"), with
# a bind mount over it that covers only the window in which the agent would move
# its files there. The upgrade server started before the mount keeps serving from
# the /opt underneath.
#
# "off" unmounts only a noexec mount at /opt, so it is safe to run whether or not
# "on" got that far, and never takes down a real /opt mount.
_host_root_migration_noexec() {
  local vm_ip="$1" mode="$2"
  case "${mode}" in
    on) remote_exec "${vm_ip}" 'sudo mount --bind /opt /opt && sudo mount -o remount,bind,noexec /opt' ;;
    off) remote_exec "${vm_ip}" 'bash -s' <<'REMOTE' ;;
set -euo pipefail
# Only the noexec bind comes off: whatever is mounted at /opt underneath stays.
if findmnt -no OPTIONS --target /opt | tr ',' '\n' | grep -qx noexec; then
  sudo umount /opt || sudo umount -l /opt
fi
if findmnt -no OPTIONS --target /opt | tr ',' '\n' | grep -qx noexec; then
  echo "/opt is still mounted noexec: $(findmnt --target /opt 2>&1)" >&2
  exit 1
fi
REMOTE
  esac
}

# _host_root_migration_assert_kept_linked waits for a daemon started since SINCE to
# decline the move because /opt is mounted noexec, and checks the host is still
# linked to /usr/local, with nothing copied and the units unchanged.
_host_root_migration_assert_kept_linked() {
  local vm_ip="$1" since="$2"
  remote_exec "${vm_ip}" "SINCE='${since}' bash -s" <<'REMOTE'
set -euo pipefail
declined() {
  sudo journalctl -u aks-flex-node-agent.service --since "${SINCE}" --no-pager \
    --grep='mounted noexec' -n 1 >/dev/null
}
for _ in $(seq 1 60); do
  declined && break
  sleep 5
done
if ! declined; then
  echo "the daemon did not report that /opt is mounted noexec" >&2
  sudo journalctl -u aks-flex-node-agent.service -n 50 --no-pager >&2 || true
  exit 1
fi
[[ -L /opt/unbounded/agent && "$(readlink /opt/unbounded/agent)" == /usr/local ]] ||
  { echo "/opt/unbounded/agent is no longer linked to /usr/local: $(ls -ld /opt/unbounded/agent 2>&1)" >&2; exit 1; }
sudo test ! -e /opt/unbounded/agent.staging || { echo "the agent copied its files to a noexec /opt" >&2; exit 1; }
sudo grep -Fq "ExecStart=/usr/local/lib/aks-flex-node/aks-flex-node-current agent" /etc/systemd/system/aks-flex-node-agent.service ||
  { echo "the agent unit no longer runs the legacy current link" >&2; exit 1; }
sudo systemctl is-active --quiet aks-flex-node-agent.service
REMOTE
}

# _host_root_migration_downgrade upgrades a host moved into /opt/unbounded/agent to
# the release before the host root, with an executable left at
# /usr/local/bin/aks-flex-node, which that release would take as its own binary and
# install itself under /usr/local from. While that file cannot be removed, the
# upgrade is refused before anything is switched. Once it can be, the upgrade
# removes it, that release finds nothing under /usr/local and cannot start, and the
# agent rolls back to last-good, leaving no installation under /usr/local.
_host_root_migration_downgrade() {
  local vm_name="$1" vm_ip="$2" release="$3" suffix="$4" release_q digest op message before after before_slot before_digest after_slot after_digest
  release_q="$(printf '%q' "${release}")"
  remote_exec "${vm_ip}" "RELEASE=${release_q} bash -s" <<'REMOTE'
set -euo pipefail
work=/opt/aks-flex-node-e2e-upgrade
sudo curl -fsSL -o "${work}/legacy.tar.gz" \
  "https://github.com/Azure/AKSFlexNode/releases/download/${RELEASE}/aks-flex-node-linux-amd64.tar.gz"
sudo install -m 0755 "${work}/aks-flex-node-linux-amd64" /usr/local/bin/aks-flex-node
REMOTE
  digest="$(_agent_upgrade_digest "${vm_ip}" legacy.tar.gz)"
  before="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r before_slot _ before_digest _ <<<"${before}"

  # The file has to be removable again however this ends, or a rerun's
  # uninstall.sh cannot remove it. A subshell's EXIT trap also runs when set -e
  # ends it, which a RETURN trap would not.
  op="host-root-downgrade-refused-${suffix}"
  (
    trap 'remote_exec "${vm_ip}" "sudo chattr -i /usr/local/bin/aks-flex-node" || true' EXIT
    remote_exec "${vm_ip}" 'sudo chattr +i /usr/local/bin/aks-flex-node'
    _agent_upgrade_apply "${op}" "${vm_name}" legacy.tar.gz "${digest}" "refused-${suffix}"
    _agent_upgrade_wait_phase "${op}" Failed
    message="$(kubectl get machineoperation "${op}" -o jsonpath='{.status.message}')"
    if [[ "${message}" != *"/usr/local/bin/aks-flex-node"* ]]; then
      log_error "The refused downgrade did not name the binary in /usr/local/bin: ${message}"
      kubectl get machineoperation "${op}" -o yaml || true
      exit 1
    fi
  )
  after="$(_agent_upgrade_snapshot "${vm_ip}")"
  if [[ "${after}" != "${before}" ]]; then
    log_error "The refused downgrade switched the agent: before=${before} after=${after}"
    return 1
  fi

  op="host-root-downgrade-${suffix}"
  _agent_upgrade_apply "${op}" "${vm_name}" legacy.tar.gz "${digest}" "downgrade-${suffix}"
  _agent_upgrade_wait_phase "${op}" Failed
  # Failed alone could be another refusal. The daemon and the recovery script
  # word the start of a rollback's message differently, but not its end.
  message="$(kubectl get machineoperation "${op}" -o jsonpath='{.status.message}')"
  if [[ "${message}" != *"restored last-good binary"* ]]; then
    log_error "The downgrade failed without a rollback to last-good: ${message}"
    kubectl get machineoperation "${op}" -o yaml || true
    return 1
  fi
  after="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r after_slot _ after_digest _ <<<"${after}"
  if [[ "${after_slot}" != "${before_slot}" || "${after_digest}" != "${before_digest}" ]]; then
    log_error "The downgrade was not rolled back to last-good: before=${before} after=${after}"
    return 1
  fi
  # sudo: the older release would make /usr/local/lib/aks-flex-node 0750, which
  # the SSH user cannot look inside.
  remote_exec "${vm_ip}" 'bash -s' <<'REMOTE'
set -euo pipefail
for path in /usr/local/bin/aks-flex-node /usr/local/lib/aks-flex-node/aks-flex-node-blue \
  /usr/local/lib/aks-flex-node/aks-flex-node-green /usr/local/lib/aks-flex-node/aks-flex-node-current \
  /usr/local/lib/aks-flex-node/aks-flex-node-last-good /usr/local/lib/aks-flex-node; do
  if sudo test -e "${path}" || sudo test -L "${path}"; then
    echo "the downgrade left ${path}" >&2
    exit 1
  fi
done
sudo test ! -e /etc/aks-flex-node/agent-upgrade-signal.json ||
  { echo "the rollback left the AgentUpgrade signal" >&2; exit 1; }
sudo systemctl is-active --quiet aks-flex-node-agent.service
pid="$(systemctl show --property MainPID --value aks-flex-node-agent.service)"
[[ "$(sudo readlink -f "/proc/${pid}/exe")" == /opt/unbounded/agent/lib/aks-flex-node/* ]] ||
  { echo "the daemon does not run from /opt/unbounded/agent after the rollback" >&2; exit 1; }
REMOTE
  log_success "An AgentUpgrade to ${release} was refused while it could adopt a binary, and rolled back once it could not"
}

host_root_migration_e2e() {
  local release="${E2E_LEGACY_RELEASE}"
  log_section "Host Root Migration from ${release}"
  local vm_name vm_ip suffix success_digest op snapshot slot since
  vm_name="$(state_get token_vm_name)"
  vm_ip="$(state_get token_vm_ip)"
  suffix="$(date +%s)"

  # Start over from a host the older release installed. The older daemon
  # discovers the MachineOperation API only when it starts, so the API goes in
  # first, rather than restarting it after: every start counts against the
  # unit's start limit, which the move's restart below has to stay inside.
  _agent_upgrade_ensure_api
  node_unjoin_token
  _host_root_migration_uninstall "${vm_ip}"
  node_join_token "${release}"
  validate_node_joined "${vm_name}"
  _host_root_migration_assert "${vm_ip}" legacy

  # The older daemon performs the upgrade. This build's daemon then starts on a
  # host it did not install, and links the host root to the older layout.
  _agent_upgrade_prepare_server "${vm_ip}"
  success_digest="$(_agent_upgrade_digest "${vm_ip}" success.tar.gz)"
  op="host-root-migration-${suffix}"
  _agent_upgrade_apply "${op}" "${vm_name}" success.tar.gz "${success_digest}" "migration-${suffix}"
  _agent_upgrade_wait_phase "${op}" Complete
  validate_node_joined "${vm_name}"
  _host_root_migration_assert "${vm_ip}" migrated

  snapshot="$(_agent_upgrade_snapshot "${vm_ip}")"
  IFS='|' read -r slot _ _ _ <<<"${snapshot}"
  if [[ "${slot}" != /usr/local/lib/aks-flex-node/* ]]; then
    log_error "The migrated host is not running from the older layout: ${snapshot}"
    return 1
  fi
  _agent_upgrade_assert_synchronized "${vm_ip}"
  _agent_upgrade_validate_kubelet_auth "${vm_name}" "${vm_ip}"

  # The next upgrade pushes the older release out of last-good, so the daemon it
  # starts would move the host into a real /opt/unbounded/agent. With /opt mounted
  # noexec it cannot run from there, so it keeps the host linked.
  # Every later join needs /opt to allow running programs, so the mount comes off
  # however this step ends. A subshell's EXIT trap also runs when set -e ends it.
  op="host-root-noexec-${suffix}"
  (
    trap '_host_root_migration_noexec "${vm_ip}" off || true' EXIT
    _host_root_migration_noexec "${vm_ip}" on
    since="$(remote_exec "${vm_ip}" "date '+%Y-%m-%d %H:%M:%S'")"
    _agent_upgrade_apply "${op}" "${vm_name}" success.tar.gz "${success_digest}" "noexec-${suffix}"
    _agent_upgrade_wait_phase "${op}" Complete
    _host_root_migration_assert_kept_linked "${vm_ip}" "${since}"
  )
  # The trap's own call ignores a failure; this one fails the test if /opt is
  # still noexec.
  _host_root_migration_noexec "${vm_ip}" off

  # The next daemon start tries again, and moves it. The test makes this start,
  # so it clears the unit's start counter first rather than spend the product's:
  # the older release's bootstrap, the two upgrades and this restart can all fall
  # in one StartLimitIntervalSec, against a StartLimitBurst of 5.
  remote_exec "${vm_ip}" 'sudo systemctl reset-failed aks-flex-node-agent.service && sudo systemctl restart aks-flex-node-agent.service'
  _host_root_migration_wait_moved "${vm_ip}"
  _host_root_migration_assert_helper "${vm_ip}"
  validate_node_joined "${vm_name}"
  _agent_upgrade_assert_synchronized "${vm_ip}"
  _agent_upgrade_validate_kubelet_auth "${vm_name}" "${vm_ip}"

  # Restart the machine, as a host reboot would. Its pre-start runs through the
  # helper, and the earlier release's helper would point the hooks back at
  # /usr/local, which the move removed, so the machine would not start again.
  _reconcile_nspawn_lifecycle token
  _host_root_migration_assert_helper "${vm_ip}"

  _host_root_migration_downgrade "${vm_name}" "${vm_ip}" "${release}" "${suffix}"
  validate_node_joined "${vm_name}"
  _agent_upgrade_assert_synchronized "${vm_ip}"
  smoke_test "${vm_name}" "host-root-migration"

  log_success "Host root migration from ${release} passed"
}
