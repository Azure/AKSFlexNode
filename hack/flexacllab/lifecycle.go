package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var lifecycleGroups = []string{"container", "cluster", "repave", "nodereboot", "machines", "upgrade", "agentreset", "reset", "deletion"}

func selectGroups(requested []string) ([]string, error) {
	for _, name := range requested {
		if !slices.Contains(lifecycleGroups, name) {
			return nil, fmt.Errorf("unknown lifecycle group %q; choose from %s", name, strings.Join(lifecycleGroups, ", "))
		}
	}
	var groups []string
	for _, name := range lifecycleGroups {
		if len(requested) == 0 || slices.Contains(requested, name) {
			groups = append(groups, name)
		}
	}
	return groups, nil
}

// These tests change controller goals, remove Nodes and reset the worker.
// Check both the VM and the cluster behind the kubeconfig before any mutation.
func (l *lab) lifecycleLab() error {
	if l.Environment != "local" || l.Mode != "container" {
		return errors.New("lifecycle requires a disposable local container lab")
	}
	return l.localTestLab()
}

func (l *lab) localTestLab() error {
	if l.Environment != "local" {
		return errors.New("requires a disposable local kind lab")
	}
	if ok, err := l.kindExists(); err != nil || !ok {
		return errors.New("cannot verify the lab's kind control plane")
	}
	if pid, err := l.vmPID(); err != nil || pid == 0 {
		return errors.New("cannot verify the running lab VM")
	}
	if err := l.verifyLocalTargets(); err != nil {
		return err
	}
	return l.ready("local")
}

func (l *lab) verifyLocalTargets() error {
	host, err := l.remote("local", "sudo -n cat /sys/class/dmi/id/product_uuid")
	if err != nil || !strings.EqualFold(host, l.vmUUID()) {
		return errors.New("SSH guest does not match the lab VM")
	}
	ca, err := l.sudo("podman", "exec", l.KindID, "cat", "/etc/kubernetes/pki/ca.crt")
	if err != nil {
		return err
	}
	encoded, err := l.kubectl("config", "view", "--raw", "--minify", "-o", "jsonpath={.clusters[0].cluster.certificate-authority-data}")
	if err != nil {
		return err
	}
	cert, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || ca == "" || strings.TrimSpace(string(cert)) != ca {
		return errors.New("kubeconfig does not match the lab's kind CA")
	}
	return nil
}

func (l *lab) lifecycle(requested []string) error {
	groups, err := selectGroups(requested)
	if err != nil {
		return err
	}
	if err = l.lifecycleLab(); err != nil {
		return fmt.Errorf("lifecycle prerequisites: %w; after an interrupted upgrade, use upgrade local with the original source", err)
	}
	// An owner may opt in after upgrading an older installation. Preserve the
	// live setting across a reset and rejoin, even on labs predating the flag.
	optedIn, err := l.remote("local", `sudo -n jq -r '.agent.enableACLUpdates // false' /etc/aks-flex-node/config.json`)
	if err != nil || (optedIn != "true" && optedIn != "false") {
		return errors.New("cannot read ACL update opt-in before lifecycle test")
	}
	if l.ACLUpdates && optedIn != "true" {
		return errors.New("lab opted in but installed configuration did not enable ACL updates")
	}
	l.ACLUpdates = optedIn == "true"
	ref, err := l.localImage()
	if err != nil {
		return err
	}
	repository, digest, pinned := strings.Cut(ref, "@")
	if !pinned || digest != l.Expected["local"] {
		return errors.New("agent image selection differs from the running artifact")
	}
	original := artifact{repository: repository, id: digest}
	if slices.Contains(groups, "upgrade") || slices.Contains(groups, "reset") {
		if repository != "127.0.0.1:5099/aks-flex-node-agent" {
			return errors.New("upgrade and offline reset require a local source or Git build")
		}
	}
	var candidate artifact
	l.heading("Container lifecycle · " + l.node("local"))
	for _, group := range groups {
		err := l.step(group, func() error {
			switch group {
			case "container":
				return l.checkContainer()
			case "cluster":
				return l.checkCluster()
			case "repave":
				return l.repave()
			case "nodereboot":
				return l.nodeReboot()
			case "machines":
				return l.machines()
			case "upgrade":
				candidate, err = l.candidate(false)
				if err != nil {
					return err
				}
				return l.checkUpgrade(original, candidate)
			case "agentreset":
				// Keep the pre-test image available for the next offline reset,
				// even if the lab was upgraded after installation.
				if candidate.id != "" && slices.Contains(groups, "reset") {
					return l.resetAndRejoin(group, candidate, ref)
				}
				return l.resetAndRejoin(group, original, ref)
			default:
				return l.resetAndRejoin(group, original, "")
			}
		})
		if err != nil {
			return fmt.Errorf("%w; inspect the retained VM with logs local; use upgrade local to restore the original image after an interrupted switch", err)
		}
	}
	return nil
}

func (l *lab) onHost(script string) error {
	_, err := l.input("set -eu\n"+script+"\n", append(l.sshArgs("local"), "sudo -n bash -s")...)
	return err
}

func (l *lab) inAgent(command string) (string, error) {
	return l.remote("local", "sudo -n ctr -n aks-flex task exec --exec-id lab-"+randomID(6)+" aks-flex-node /bin/bash -ec "+quote(command))
}

func (l *lab) localImage() (string, error) {
	return l.inAgent(`printf %s "$AKS_FLEX_NODE_IMAGE"`)
}

func (l *lab) slot() (string, error) {
	slot, err := l.remote("local", `sudo -n jq -er .activeMachine /etc/aks-flex-node/daemon-state.json`)
	if err != nil {
		return "", err
	}
	if slot != "kube1" && slot != "kube2" {
		return "", errors.New("expected an active kube1 or kube2 worker")
	}
	return slot, nil
}

func (l *lab) leader(slot string) (string, error) {
	pid, err := l.remote("local", "machinectl show "+slot+" -p Leader --value")
	if err != nil {
		return "", err
	}
	if pid == "" || pid == "0" {
		return "", fmt.Errorf("no leader for %s", slot)
	}
	return pid, nil
}

func (l *lab) checkCluster() error {
	// SSH can be available before nspawn starts, and the API can still report
	// the previous boot's Ready condition. Check the guest before probing a pod.
	err := l.wait(5*time.Minute, func() error {
		return l.onHost(`systemctl is-active --quiet aks-flex-node-agent
ctr -n aks-flex tasks ls | awk '$1=="aks-flex-node" && $3=="RUNNING" {found=1} END {exit !found}'
slot=$(jq -er .activeMachine /etc/aks-flex-node/daemon-state.json)
case "$slot" in kube1|kube2) ;; *) exit 1 ;; esac
test ! -e /etc/aks-flex-node/bootstrap.env
test ! -e /etc/aks-flex-node/base-config.json
test "$(machinectl show "$slot" -p State --value)" = running`)
	})
	if err != nil {
		return fmt.Errorf("check active worker and bootstrap input cleanup: %w", err)
	}
	if l.ACLUpdates {
		if err = l.checkTrident(); err != nil {
			return fmt.Errorf("check active slot after worker change: %w", err)
		}
	}
	return l.smoke("local")
}

func (l *lab) uid() (string, error) {
	return l.kubectl("get", "node", l.node("local"), "-o", "jsonpath={.metadata.uid}")
}

func (l *lab) repave() (result error) {
	old, err := l.slot()
	if err != nil {
		return err
	}
	uid, err := l.uid()
	if err != nil {
		return err
	}
	version, err := l.kubectl("get", "node", l.node("local"), "-o", "jsonpath={.status.nodeInfo.kubeletVersion}")
	if err != nil || version == "" {
		return errors.New("missing kubelet version")
	}
	version, _, _ = strings.Cut(strings.TrimPrefix(version, "v"), "+")
	settings := "repave-" + randomID(6)
	var restore func() error
	var faultFile string
	if l.ACLUpdates {
		if err = l.checkTrident(); err != nil {
			return err
		}
		// Leave the current invocation running. Only the attempt to rebind
		// the new worker will hit this failure, and systemd won't retry it.
		faultFile = "/run/systemd/system/trident-acl-agent.service.d/zzz-flexacllab-" + randomID(6) + ".conf"
		restore = func() error {
			cleanup := *l
			ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 2*time.Minute)
			defer cancel()
			cleanup.ctx = ctx
			return cleanup.onHost("rm -f " + faultFile + "\nsystemctl daemon-reload")
		}
		defer func() {
			if restore != nil {
				result = errors.Join(result, restore())
			}
		}()
		if err = l.put("local", faultFile, strings.NewReader("[Service]\nRestart=no\nExecStartPre=/usr/bin/false\n")); err != nil {
			return err
		}
		if err = l.onHost("systemctl daemon-reload"); err != nil {
			return err
		}
	}
	if err = l.setMachine(version, settings); err != nil {
		return err
	}
	if _, err = l.kubectl("delete", "node", l.node("local"), "--timeout=90s"); err != nil {
		return err
	}
	if l.ACLUpdates {
		if err = l.wait(20*time.Minute, func() error {
			return l.onHost(`jq -e '.aclHandoffPending and .activeMachine != "` + old + `"' /etc/aks-flex-node/daemon-state.json >/dev/null
systemctl is-failed --quiet trident-acl-agent
test -L /var/lib/machines/` + old + `/var/lib/kubelet/pki/kubelet-client-current.pem
test "$(systemctl show systemd-nspawn@` + old + ` -p ActiveState --value)" = inactive`)
		}); err != nil {
			return fmt.Errorf("verify stopped worker retained during failed Trident restart: %w", err)
		}
		current, err := l.uid()
		if err != nil || current == "" || current == uid {
			return errors.New("missing replacement Node for Trident recovery")
		}
		if err = l.writeUpdate(current, "", "{}", ""); err != nil {
			return err
		}
		// A skipped start succeeds without a PID. Override the effective
		// binding while leaving Flex's own on-disk drop-in correct.
		stale := "[Unit]\nConditionPathExists=/run/flexacllab-missing-" + randomID(6) + "\n[Service]\nBindReadOnlyPaths=\nBindReadOnlyPaths=/var/lib/machines/" + old + "/var/lib/kubelet/pki:/var/lib/kubelet/pki\n"
		if err = l.put("local", faultFile, strings.NewReader(stale)); err != nil {
			return err
		}
		if err = l.onHost("systemctl daemon-reload"); err != nil {
			return err
		}
		if err = l.restartAgent(); err != nil {
			return err
		}
		if err = l.wait(3*time.Minute, func() error {
			return l.onHost(`unit=trident-acl-agent.service
id=$(systemctl show aks-flex-node-agent -p InvocationID --value)
journalctl -b --no-pager -o cat "_SYSTEMD_INVOCATION_ID=$id" | grep -qF "systemd has not loaded the active worker's Trident PKI binding"
test ! -e /etc/aks-flex-node/trident-acl-agent/reload-pending
test "$(systemctl show "$unit" -p MainPID --value)" = 0
systemctl show "$unit" -p BindReadOnlyPaths --value | grep -qF '/var/lib/machines/` + old + `/var/lib/kubelet/pki:/var/lib/kubelet/pki'
jq -e '.aclHandoffPending' /etc/aks-flex-node/daemon-state.json >/dev/null
test -L /var/lib/machines/` + old + `/var/lib/kubelet/pki/kubelet-client-current.pem`)
		}); err != nil {
			return fmt.Errorf("verify stale systemd binding holds old worker PKI: %w", err)
		}
		l.row("Stopped Trident with stale binding", "Previous PKI retained")
		if err = restore(); err != nil {
			return err
		}
		restore = nil
		// No manual Trident restart. The daemon must recover using durable
		// state despite a request on the new Node and then retire the old PKI.
		if err = l.checkTrident(); err != nil {
			return fmt.Errorf("automatic Trident recovery: %w", err)
		}
		if err = l.wait(3*time.Minute, func() error {
			return l.onHost(`jq -e '.aclHandoffPending != true' /etc/aks-flex-node/daemon-state.json >/dev/null
test ! -e /var/lib/machines/` + old)
		}); err != nil {
			return err
		}
		if err = l.writeUpdate(current, "{}", "", ""); err != nil {
			return err
		}
		l.row("Trident rebind after failure", "Recovered across agent restart")
	}
	if err = l.wait(20*time.Minute, func() error {
		current, err := l.slot()
		if err != nil {
			return err
		}
		if current == old {
			return errors.New("waiting for alternate worker slot")
		}
		return l.onHost(`test "$(jq -r .appliedSettingsVersion /etc/aks-flex-node/daemon-state.json)" = ` + quote(settings) + `
test ! -e /run/bpffs/` + old + `
test ! -e /var/lib/machines/` + old)
	}); err != nil {
		return err
	}
	if err = l.checkCluster(); err != nil {
		return err
	}
	current, err := l.uid()
	if err != nil || current == "" || current == uid {
		return errors.New("repave did not replace the Node")
	}
	return nil
}

func (l *lab) hookRuns(slot, phase string) (string, error) {
	return l.remote("local", `sudo -n journalctl -b -o json --no-pager _PID=1 UNIT=aks-flex-node-nspawn-`+phase+`@`+slot+`.service JOB_TYPE=start | jq -r 'select(.JOB_RESULT) | .JOB_RESULT'`)
}

func (l *lab) nodeReboot() error {
	slot, err := l.slot()
	if err != nil {
		return err
	}
	leader, err := l.leader(slot)
	if err != nil {
		return err
	}
	runs := map[string]string{}
	for _, phase := range []string{"pre-start", "post-start"} {
		runs[phase], err = l.hookRuns(slot, phase)
		if err != nil {
			return err
		}
	}
	if l.ACLUpdates {
		err = l.deferredReboot(slot, leader)
	} else {
		err = l.operation("local", "NodeReboot", nil, "Complete", "")
	}
	if err != nil {
		return err
	}
	current, err := l.leader(slot)
	if err != nil || current == leader {
		return fmt.Errorf("NodeReboot did not restart %s", slot)
	}
	for phase, before := range runs {
		after, err := l.hookRuns(slot, phase)
		if err != nil || len(after) <= len(before) || !strings.HasSuffix(after, "done") {
			return fmt.Errorf("no successful %s job for %s after reboot", phase, slot)
		}
	}
	return l.ready("local")
}

// An unanswered request holds a disruptive MachineOperation. Use a payload
// with no operation or ID so Trident cannot actually service it.
func (l *lab) deferredReboot(slot, leader string) error {
	uid, err := l.uid()
	if err != nil {
		return err
	}
	if err = l.writeUpdate(uid, "", "{}", ""); err != nil {
		return err
	}
	name := "flex-nodereboot-" + randomID(6)
	if err = l.createOperation("local", name, "NodeReboot", nil); err != nil {
		return err
	}
	if err = l.wait(2*time.Minute, func() error {
		status, err := l.kubectl("get", "machineoperation", name, "-o", `jsonpath={.status.phase}|{.status.conditions[?(@.type=="Completed")].reason}`)
		if err != nil {
			return err
		}
		if status != "Pending|WaitingForACLUpdate" {
			return errors.New("expected a pending NodeReboot waiting on ACL servicing")
		}
		return nil
	}); err != nil {
		return err
	}
	if current, err := l.leader(slot); err != nil || current != leader {
		return errors.New("worker restarted while OS servicing was unresolved")
	}
	if err = l.writeUpdate(uid, "{}", "", ""); err != nil {
		return err
	}
	return l.awaitOperation(name, "NodeReboot", "Complete", "")
}
