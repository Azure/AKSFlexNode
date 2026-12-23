package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

func (l *lab) checkContainer() error {
	if err := l.onHost(`pid=$(ctr -n aks-flex tasks ls | awk '$1=="aks-flex-node" && $3=="RUNNING" {print $2}')
test -n "$pid"
grep -qx '0::/system.slice/system-aksflex.slice/aks-flex-agent.scope' /proc/$pid/cgroup
test "$(getenforce)" = Enforcing
stat -c %C /var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots | grep -q ':container_ro_file_t:'
systemctl show aks-flex-node-agent -p ExecStart --value | grep -q '/usr/bin/ctr .*aks-flex-node agent --config'
for root in /usr/local /opt/unbounded/agent; do
  for path in bin/aks-flex-node lib/aks-flex-node bin/unbounded-agent-nspawn-lifecycle; do
    test ! -e "$root/$path"
  done
done`); err != nil {
		return fmt.Errorf("agent scope, SELinux or native install check: %w", err)
	}
	if _, err := l.inAgent(`grep -q ':spc_t:' /proc/self/attr/current
test ! / -ef /host
test /proc/self/ns/pid -ef /host/proc/1/ns/pid
for dir in /etc/aks-flex-node /etc/systemd /var/lib/machines /run /opt/unbounded; do
  test "$dir" -ef "/host$dir"
done
test "$(readlink -f "$(command -v machinectl)")" = /opt/aks-flex-node/bin/host-exec
aks-flex-node version | grep -q 'AKS Flex Node Agent'`); err != nil {
		return fmt.Errorf("agent domain, host mounts or tool shims: %w", err)
	}
	host, err := l.remote("local", "machinectl --version | head -1; cat /etc/machine-id")
	if err != nil {
		return err
	}
	inside, err := l.inAgent("machinectl --version | head -1; cat /host/etc/machine-id")
	if err != nil || host == "" || host != inside {
		return errors.New("container machinectl or host machine ID mismatch")
	}
	slot, err := l.slot()
	if err != nil {
		return err
	}
	if err = l.onHost(`slot=` + slot + `
for phase in pre-start post-start; do
  unit=aks-flex-node-nspawn-$phase@.service
  grep -qF "flex-agent-entrypoint aks-flex-node nspawn-lifecycle $phase %i" /etc/systemd/system/$unit
  grep -qF "systemctl start aks-flex-node-nspawn-$phase@%i.service" /etc/systemd/system/unbounded-agent-regenerate-config@$slot.service /etc/systemd/system/systemd-nspawn@$slot.service.d/override.conf
done`); err != nil {
		return fmt.Errorf("nspawn lifecycle hooks: %w", err)
	}
	// Repave relies on the host-exec umount shim reaching the host mount namespace.
	path := "/run/flex-bpf-" + randomID(6)
	if err = l.onHost("mkdir " + path + " && mount -t bpf bpf " + path); err != nil {
		return err
	}
	defer func() { _, _ = l.remote("local", "sudo -n umount "+path+" 2>/dev/null; sudo -n rmdir "+path) }()
	if _, err = l.inAgent("umount " + path); err != nil {
		return fmt.Errorf("unmount host bpffs from agent: %w", err)
	}
	return l.onHost("if findmnt -rn " + path + "; then exit 1; fi")
}

func (l *lab) restartAgent() error {
	if _, err := l.remote("local", "sudo -n systemctl restart aks-flex-node-agent"); err != nil {
		return err
	}
	return l.waitAgentEntrypoint()
}

// ctr task exec bypasses the entrypoint and can run before its bind mounts.
// A previous invocation's ready message must not satisfy this restart.
func (l *lab) waitAgentEntrypoint() error {
	return l.wait(3*time.Minute, func() error {
		return l.onHost(`unit=aks-flex-node-agent.service
id=$(systemctl show "$unit" -p InvocationID --value)
test -n "$id"
journalctl -b --no-pager -o cat "_SYSTEMD_INVOCATION_ID=$id" | grep -Fq 'agent container ready;'
systemctl is-active --quiet "$unit"
test "$(systemctl show "$unit" -p InvocationID --value)" = "$id"`)
	})
}

// Deliberate starts count against the production limit of 5 per 5 minutes.
// Let earlier jobs age out instead of changing the limit or clearing state.
func (l *lab) waitForStarts(needed int) error {
	err := l.wait(6*time.Minute, func() error {
		return l.onHost(fmt.Sprintf(`starts=$(journalctl -b -u aks-flex-node-agent.service --since=-5min --no-pager | grep -c 'Starting aks-flex-node-agent.service' || true)
test "$starts" -le %d`, 5-needed))
	})
	if err != nil {
		return fmt.Errorf("agent start budget: %w", err)
	}
	return nil
}

func (l *lab) arcMounts() (result error) {
	// These are synthetic files on the disposable non-Arc VM only. Never touch
	// existing Arc files, and remove the marker even if the restart fails.
	const marker = "/opt/azcmagent/bin/himds"
	const challengeDir = "/var/opt/azcmagent/tokens"
	owner := "/opt/azcmagent/.flexacllab-" + l.Owner
	// An interrupted check can leave its fixtures behind. Only reuse files
	// bearing the lab marker on a host with no real Arc installation.
	if err := l.onHost(`if test ! -e /opt/azcmagent && test ! -e /var/opt/azcmagent; then
  mkdir /opt/azcmagent
  touch ` + owner + `
else
  test -f ` + owner + `
  test ! -e /opt/azcmagent/bin/azcmagent
  test ! -s ` + marker + `
fi`); err != nil {
		return errors.New("the Arc mount check requires a VM without Arc")
	}
	defer func() {
		cleanupLab := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 30*time.Second)
		defer cancel()
		cleanupLab.ctx = ctx
		cleanup := cleanupLab.onHost(`rm -f ` + marker + ` ` + challengeDir + `/{lab-before,lab-after,lab-write}
for dir in /opt/azcmagent/bin ` + challengeDir + ` /var/opt/azcmagent; do
  test ! -d "$dir" || rmdir "$dir"
done
rm -f ` + owner + `
rmdir /opt/azcmagent`)
		result = errors.Join(result, cleanup)
	}()
	if err := l.onHost(`install -D -m 0755 /dev/null ` + marker + `
install -D -m 0640 /dev/null ` + challengeDir + `/lab-before
printf before > ` + challengeDir + `/lab-before`); err != nil {
		return err
	}
	if err := l.restartAgent(); err != nil {
		return err
	}
	if err := l.onHost("umask 027; printf after > " + challengeDir + "/lab-after"); err != nil {
		return err
	}
	_, err := l.inAgent(`for path in ` + marker + ` ` + challengeDir + `/{lab-before,lab-after}; do
  test "$path" -ef "/host$path"
done
test "$(cat ` + challengeDir + `/{lab-before,lab-after})" = beforeafter
if touch ` + marker + ` || touch ` + challengeDir + `/lab-write; then exit 1; fi`)
	if err != nil {
		return fmt.Errorf("verify read-only Arc discovery and challenge mounts: %w", err)
	}
	return nil
}

// A paused container thaws on stop and exits normally. Exercise the actual
// service and its bound scope with a disposable, non-responsive workload
// instead of altering signal handling in a running agent. Keep the production
// ctr invocation and replace only the command it runs, until the next start.
func (l *lab) checkForcedStop() (result error) {
	const dropin = "/run/systemd/system/aks-flex-node-agent.service.d/flexacllab-stop.conf"
	if err := l.onHost("test ! -e " + dropin); err != nil {
		return err
	}
	defer func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 2*time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		// Restart also replaces the test workload if a check failed before stop.
		result = errors.Join(result, cleanup.onHost("rm -f "+dropin+"\nsystemctl daemon-reload\nsystemctl restart aks-flex-node-agent"))
	}()
	if err := l.onHost(`unit=/etc/systemd/system/aks-flex-node-agent.service
file=` + dropin + `
mkdir -p "$(dirname "$file")"
{
  printf '[Service]\nExecStart=\n'
  sed -n '/^ExecStart=/,/flex-agent-entrypoint aks-flex-node agent --config/{ /flex-agent-entrypoint aks-flex-node agent --config/!p; }' "$unit"
  echo "  /bin/bash -c 'trap \"\" TERM; exec sleep 120'"
} >"$file"
grep -q '^ExecStart=/usr/bin/ctr ' "$file"
systemctl daemon-reload
systemctl restart aks-flex-node-agent`); err != nil {
		return fmt.Errorf("start unresponsive test container: %w", err)
	}
	if err := l.wait(time.Minute, func() error {
		return l.onHost(`pid=$(ctr -n aks-flex tasks ls | awk '$1=="aks-flex-node" && $3=="RUNNING" {print $2}')
test -n "$pid"
test "$(cat /proc/$pid/comm)" = sleep`)
	}); err != nil {
		return fmt.Errorf("wait for unresponsive test container: %w", err)
	}
	if err := l.onHost(`before=$SECONDS
systemctl stop aks-flex-node-agent || true
elapsed=$((SECONDS-before))
test "$elapsed" -ge 25
test "$elapsed" -le 45`); err != nil {
		return fmt.Errorf("expected a forced stop at the scope's 30-second timeout: %w", err)
	}
	return l.wait(time.Minute, func() error {
		return l.onHost(`if ctr -n aks-flex tasks ls | grep -q '^aks-flex-node .*RUNNING'; then exit 1; fi
test "$(systemctl show aks-flex-agent.scope -p LoadState --value)" = not-found`)
	})
}

func (l *lab) machines() error {
	slot, err := l.slot()
	if err != nil {
		return err
	}
	leader, err := l.leader(slot)
	if err != nil {
		return err
	}
	if err = l.onHost(`systemctl show systemd-nspawn@` + slot + `.service -p ControlGroup --value | grep -q '^/machine.slice/'
systemd-run --machine=` + slot + ` --pipe --wait --quiet /usr/local/bin/aks-flex-node version`); err != nil {
		return fmt.Errorf("worker cgroup or credential plugin: %w", err)
	}
	if _, err = l.inAgent(`systemd-run --machine=` + slot + ` --pipe --wait --quiet grep -q '^ID=' /etc/os-release
machinectl shell ` + slot + ` /bin/sh -c 'echo shell-ok' </dev/null | grep -q shell-ok`); err != nil {
		return fmt.Errorf("access worker from container: %w", err)
	}
	if err = l.waitForStarts(3); err != nil {
		return err
	}
	if err = l.arcMounts(); err != nil {
		return err
	}
	if current, err := l.leader(slot); err != nil || current != leader {
		return errors.New("worker changed during agent restart")
	}
	if err = l.checkForcedStop(); err != nil {
		return fmt.Errorf("forced agent stop and scope cleanup: %w", err)
	}
	if err = l.waitAgentEntrypoint(); err != nil {
		return fmt.Errorf("wait for agent after forced stop: %w", err)
	}
	if _, err = l.inAgent(`test ! -e /opt/azcmagent/bin/himds`); err != nil {
		return errors.New("unexpected Arc marker after restart")
	}
	if current, err := l.leader(slot); err != nil || current != leader {
		return errors.New("worker changed during forced stop")
	}
	uid, err := l.uid()
	if err != nil {
		return err
	}
	boot, err := l.remote("local", "cat /proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	if err = l.stopVM(); err != nil {
		return err
	}
	if err = l.startVM(); err != nil {
		return err
	}
	now, err := l.remote("local", "cat /proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(now) == "" || boot == now {
		return errors.New("host did not reboot")
	}
	if err = l.checkCluster(); err != nil {
		return err
	}
	if current, err := l.uid(); err != nil || uid != current {
		return errors.New("host reboot replaced Node")
	}
	return nil
}
