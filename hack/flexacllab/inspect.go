package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

func (l *lab) inspect(t string, full bool) error {
	node, err := l.kubectl("get", "node", l.node(t), "-ojson", "--request-timeout=10s")
	if err != nil {
		l.row("Kubernetes", "Unavailable")
	} else {
		l.row("Kubelet", gjson.Get(node, "status.nodeInfo.kubeletVersion").String())
		l.row("Ready", gjson.Get(node, `status.conditions.#(type=="Ready").status`).String())
	}
	if err := l.registration(t); err != nil {
		l.row("Machine", err.Error())
	} else if l.Environment == "local" {
		l.row("Machine", "Controller settings applied")
	} else {
		l.row("Machine", "ARM Succeeded · projection matches")
	}
	service, err := l.remote(t, "systemctl show aks-flex-node-agent -p ActiveState --value")
	if err != nil {
		l.row("SSH", "Unavailable")
		return nil
	}
	l.row("Agent service", service)
	if id, err := l.runningID(t); err == nil {
		l.row("Running artifact", id)
		if id != l.Expected[t] {
			l.row("Expected", l.Expected[t])
		}
	}
	if !full {
		return nil
	}
	version := "/opt/unbounded/agent/bin/aks-flex-node version"
	if l.Mode == "container" {
		version = "ctr -n aks-flex task exec --exec-id inspect-" + randomID(4) + " aks-flex-node /opt/aks-flex-node/bin/aks-flex-node version"
	}
	if out, err := l.remote(t, "sudo -n "+version+` | sed -n 's/^Version: //p'`); err == nil {
		l.row("Agent version", out)
	}
	// Only emit selected, non-credential fields. In particular, never copy a
	// kubeconfig, the agent config or systemd's full Environment to the client.
	facts, err := l.remote(t, "sudo -n bash -c "+quote(hostFacts))
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(facts, "\n") {
		key, val, ok := strings.Cut(line, "=")
		if !ok || val == "" {
			continue
		}
		if key == "Product UUID" {
			nodeID := gjson.Get(node, "status.nodeInfo.systemUUID").String()
			if nodeID != "" {
				l.row("Node UUID matches host", fmt.Sprint(strings.EqualFold(val, nodeID)))
			}
		}
		l.row(key, val)
	}
	return nil
}

const hostFacts = `. /etc/os-release
echo "Host OS=$PRETTY_NAME"
echo "VERSION_ID=$VERSION_ID"
echo "IMAGE_VERSION=$IMAGE_VERSION"
echo "Kernel=$(uname -rm)"
echo "Product UUID=$(cat /sys/class/dmi/id/product_uuid)"
echo "SELinux=$(getenforce)"
echo "Kubelet authentication=$(jq -r 'if .node.kubelet.kubeconfigData then "kubeconfig" elif .azure.bootstrapToken then "TLS bootstrap" else "exec credential" end' /etc/aks-flex-node/config.json)"
echo "ACL updates opted in=$(jq -r '.agent.enableACLUpdates // false' /etc/aks-flex-node/config.json)"
slot=$(jq -r .activeMachine /etc/aks-flex-node/daemon-state.json)
case "$slot" in
  kube1|kube2)
    echo "Active slot=$slot"
    echo "Isolation=$(machinectl show "$slot" -p Service --value)"
    pid=$(machinectl show "$slot" -p Leader --value)
    root=/proc/$pid/root
    if test -r "$root/run/unbounded/host/machine-id"; then echo 'Host machine ID=present'; else echo 'Host machine ID=absent'; fi
    # Kubelet rotates this link using an absolute target inside the worker.
    cert=$root/var/lib/kubelet/pki/kubelet-client-current.pem
    target=$(readlink "$cert")
    case "$target" in /var/lib/kubelet/pki/*) cert=$root$target;; esac
    if test -r "$cert"; then
      echo "Kubelet certificate=$(openssl x509 -in "$cert" -noout -enddate)"
      if openssl x509 -in "$cert" -checkend 0 -noout >/dev/null; then echo 'Certificate expiry=not expired'; else echo 'Certificate expiry=expired or invalid'; fi
    else echo 'Kubelet certificate=absent'; fi;;
esac
for name in trident trident-acl-agent; do
  service=$name
  if test "$name" = trident; then service=tridentd; fi
  echo "$name=$($name --version 2>/dev/null | head -1) · $(systemctl is-active "$service")"
done
echo "Trident unit=$(systemctl show trident-acl-agent -p FragmentPath --value)"
echo "Trident drop-ins=$(systemctl show trident-acl-agent -p DropInPaths --value)"
systemctl show trident-acl-agent -p Environment --value | tr ' ' '\n' | sed -n 's/^TRIDENT_ACL_AGENT_KUBERNETES_ANNOTATION_PREFIX=/Annotation prefix=/p'
`

func (l *lab) logs(t string) error {
	if l.arcDiscoveryFailed(t) {
		l.row("Arc authentication", "Identity not found during bootstrap; check container identity discovery")
	}
	// Do not return free-form agent messages. Project only task transitions
	// from the structured logs; even failed downloads can include signed URLs.
	events, err := l.remote(t, `sudo -n journalctl --no-pager -b -n 60 -u aks-flex-node-bootstrap -u aks-flex-node-agent _PID=1 -o short-iso`)
	if err != nil {
		return err
	}
	fmt.Println(events)
	tasks, err := l.remote(t, `sudo -n journalctl --no-pager -b -n 300 -u aks-flex-node-bootstrap -u aks-flex-node-agent -o cat | grep -Eo 'level=(INFO|WARN|ERROR) msg=(started|completed|failed) task=[a-z][a-z0-9-]{1,80}( |$)' | tail -30`)
	if err != nil {
		return err
	}
	if tasks != "" {
		fmt.Println(tasks)
	}
	for _, unit := range []string{"aks-flex-node-bootstrap", "aks-flex-node-agent"} {
		status, err := l.remote(t, "systemctl show -p ActiveState,SubState,Result,ExecMainStatus,NRestarts "+unit)
		if err != nil {
			return err
		}
		l.row(unit, strings.Join(strings.Fields(status), " · "))
	}
	return nil
}

func (l *lab) smoke(t string) error {
	if err := l.ready(t); err != nil {
		return err
	}
	name := "flex-smoke-" + randomID(6)
	pod := fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %s, namespace: default}
spec:
  nodeName: %s
  restartPolicy: Never
  tolerations: [{operator: Exists}]
  terminationGracePeriodSeconds: 1
  containers:
  - name: probe
    image: mcr.microsoft.com/azurelinux/busybox:1.36
    command: [sh, -c, 'echo %s; sleep 600']`, name, l.node(t), name)
	if _, err := l.kubeInput(pod, "create", "-f", "-"); err != nil {
		return err
	}
	if _, err := l.kubectl("-n", "default", "wait", "pod/"+name, "--for=condition=Ready", "--timeout=300s"); err != nil {
		return fmt.Errorf("inspect pod %s: %w", name, err)
	}
	logs, err := l.kubectl("-n", "default", "logs", name)
	if err != nil {
		return err
	}
	if logs != name {
		return errors.New("workload log marker missing")
	}
	if _, err = l.kubectl("-n", "default", "delete", "pod", name, "--timeout=60s"); err != nil {
		return err
	}
	l.row("✓ Workload and logs", "Passed")
	return nil
}
