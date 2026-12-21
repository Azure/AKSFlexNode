package main

import (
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
test /proc/self/ns/pid -ef /proc/1/ns/pid
for dir in /etc/aks-flex-node /etc/systemd /var/lib/machines /run /opt/unbounded; do
  test "$dir" -ef "/host$dir"
done
test "$(readlink -f "$(command -v machinectl)")" = /opt/aks-flex-node/bin/host-exec
aks-flex-node version | grep -q 'AKS Flex Node Agent'`); err != nil {
		return fmt.Errorf("agent domain, host mounts or tool shims: %w", err)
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
	return l.wait(3*time.Minute, func() error { _, err := l.inAgent(`machinectl list --no-legend`); return err })
}

func (l *lab) arcMounts() (result error) {
	// These are synthetic files on the disposable non-Arc VM only. Never touch
	// existing Arc files, and remove the marker even if the restart fails.
	if err := l.onHost("test ! -e /opt/azcmagent && test ! -e /var/opt/azcmagent"); err != nil {
		return errors.New("the Arc mount check requires a VM without Arc")
	}
	const marker = "/opt/azcmagent/bin/himds"
	const challengeDir = "/var/opt/azcmagent/tokens"
	defer func() {
		cleanup := l.onHost(`rm -f ` + marker + ` ` + challengeDir + `/{lab-before,lab-after,lab-write}
rmdir /opt/azcmagent/bin /opt/azcmagent ` + challengeDir + ` /var/opt/azcmagent`)
		result = errors.Join(result, cleanup)
	}()
	if err := l.onHost("install -D -m 0755 /dev/null " + marker + "\ninstall -D -m 0640 /dev/null " + challengeDir + "/lab-before"); err != nil {
		return err
	}
	if err := l.restartAgent(); err != nil {
		return err
	}
	if err := l.onHost("touch " + challengeDir + "/lab-after"); err != nil {
		return err
	}
	_, err := l.inAgent(`for path in ` + marker + ` ` + challengeDir + `/{lab-before,lab-after}; do
  test "$path" -ef "/host$path"
done
if touch ` + marker + ` || touch ` + challengeDir + `/lab-write; then exit 1; fi`)
	if err != nil {
		return fmt.Errorf("read-only Arc discovery and challenge mounts (requires the Arc discovery fix): %w", err)
	}
	return nil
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
	if err = l.arcMounts(); err != nil {
		return err
	}
	if current, err := l.leader(slot); err != nil || current != leader {
		return errors.New("worker changed during agent restart")
	}
	// Pause the task so a normal SIGTERM cannot finish the stop. The unit's
	// bound scope must remove it even when the agent cannot respond.
	if err = l.onHost(`ctr -n aks-flex tasks pause aks-flex-node
trap 'ctr -n aks-flex tasks resume aks-flex-node 2>/dev/null || true' EXIT
systemctl stop aks-flex-node-agent || true
if ctr -n aks-flex tasks ls -q | grep -qx aks-flex-node; then exit 1; fi
test "$(systemctl show aks-flex-agent.scope -p LoadState --value)" = not-found`); err != nil {
		return fmt.Errorf("forced agent stop and scope cleanup: %w", err)
	}
	if err = l.restartAgent(); err != nil {
		return err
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
