package main

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	bootstrapEnv   = "/etc/aks-flex-node/bootstrap.env"
	baseConfig     = "/etc/aks-flex-node/base-config.json"
	imageSelection = "/etc/aks-flex-node/agent-image.env"
)

func (l *lab) resetAndRejoin(group string, image artifact, previous string) error {
	uid, err := l.uid()
	if err != nil {
		return err
	}
	var enabledByFlex bool
	if l.ACLUpdates {
		if err = l.checkTrident(); err != nil {
			return err
		}
		marker, err := l.remote("local", "if sudo -n test -f /etc/aks-flex-node/trident-acl-agent/enabled-by-unbounded; then echo owned; else echo preexisting; fi")
		if err != nil {
			return err
		}
		enabledByFlex = marker == "owned"
	}
	switch group {
	case "agentreset":
		if err = l.operation("local", "AgentReset", nil, "Complete", ""); err != nil {
			return err
		}
	case "reset":
		if err = l.onHost("systemctl start aks-flex-node-reset.service"); err != nil {
			return err
		}
	case "deletion":
		if l.ACLUpdates {
			// A stale request must not strand the worker after confirmed
			// deletion. No operation or IDs: Trident cannot act on it.
			if err = l.writeUpdate(uid, "", "{}", ""); err != nil {
				return err
			}
		}
		if err = l.setMachine("", ""); err != nil {
			return err
		}
		if _, err = l.kubectl("taint", "node", l.node("local"), "kubernetes.azure.com/flex-node-deleting=true:NoSchedule", "--overwrite"); err != nil {
			return err
		}
	default:
		return errors.New("unknown reset scenario")
	}
	if err = l.wait(5*time.Minute, func() error {
		return l.onHost(`test ! -e /etc/systemd/system/aks-flex-node-agent.service
test ! -e /etc/systemd/system/trident-acl-agent.service.d/zz-aks-flex-node.conf
test ! -L /etc/systemd/system/multi-user.target.wants/aks-flex-node-agent.service
test -z "$(ctr -n aks-flex tasks ls -q)"
test -z "$(machinectl list-images --no-legend)"
for dir in /run/bpffs /etc/aks-flex-node; do
  test ! -d "$dir" || test -z "$(ls -A "$dir")"
done
test -f /etc/sysconfig/aks-flex-node-container
systemctl cat aks-flex-node-bootstrap.service aks-flex-node-reset.service >/dev/null`)
	}); err != nil {
		return fmt.Errorf("check reset cleanup and retained installer: %w", err)
	}
	if l.ACLUpdates {
		if enabledByFlex {
			err = l.onHost(`test "$(systemctl show trident-acl-agent -p UnitFileState --value)" = disabled
test "$(systemctl show trident-acl-agent -p ActiveState --value)" = inactive`)
		} else {
			err = l.onHost("systemctl is-enabled --quiet trident-acl-agent")
		}
		if err != nil {
			return fmt.Errorf("check Trident ownership after reset: %w", err)
		}
		if group == "deletion" {
			out, err := l.kubectl("get", "node", l.node("local"), "-o", `jsonpath={.metadata.uid}|{.metadata.annotations.acl\.azure\.com/update-request}`)
			if err != nil || out != uid+"|{}" {
				return errors.New("cannot verify deletion reset with an outstanding request")
			}
		}
	}
	if _, err = l.kubectl("delete", "node", l.node("local"), "--ignore-not-found", "--timeout=90s"); err != nil {
		return err
	}
	if group == "deletion" {
		if err = l.checkPermanentFailure(); err != nil {
			return err
		}
	}
	if group == "reset" {
		if err = l.onHost(`systemctl stop flexacllab-registry 2>/dev/null || true
if curl -sS --max-time 3 http://127.0.0.1:5099/v2/ >/dev/null; then exit 1; else test "$?" = 7; fi`); err != nil {
			return fmt.Errorf("expected guest registry to be offline: %w", err)
		}
	} else {
		stop, err := l.serveImage("local", image)
		if err != nil {
			return err
		}
		defer stop()
	}
	joined, err := l.rejoinImage(image, previous)
	if err != nil {
		return err
	}
	if err = l.bootstrapLocal(""); err != nil {
		return err
	}
	if group == "reset" {
		if err = l.onHost(`since=$(date +%s)
systemctl start aks-flex-node-bootstrap.service
systemctl is-enabled --quiet aks-flex-node-agent
journalctl -b --since "@$since" --no-pager -u aks-flex-node-bootstrap.service -o cat | grep -Eiq 'connection refused|connection reset'`); err != nil {
			return fmt.Errorf("expected bootstrap to fall back to its cached image with the guest registry offline: %w", err)
		}
	} else if err = l.onHost("systemctl start aks-flex-node-bootstrap.service && systemctl is-enabled --quiet aks-flex-node-agent"); err != nil {
		return fmt.Errorf("rejoin after %s: %w", group, err)
	}
	if err = joined.checkCluster(); err != nil {
		return err
	}
	current, err := l.uid()
	if err != nil || current == "" || current == uid {
		return errors.New("reset did not replace the Node")
	}
	return nil
}

// The alternative image is temporary. Preserve the original desired
// artifact even when a later reset is interrupted.
func (l *lab) rejoinImage(image artifact, previous string) (*lab, error) {
	ref := image.repository + "@" + image.id
	installed, err := l.remote("local", `sudo -n sed -n 's/^AKS_FLEX_NODE_IMAGE=//p' /etc/sysconfig/aks-flex-node-container`)
	if err != nil {
		return nil, err
	}
	if previous != "" || installed != ref {
		selection := "AKS_FLEX_NODE_IMAGE=" + ref + "\n"
		if previous != "" && previous != ref {
			// ContainerConvergence prunes upgrade images other than the
			// installed, running, selected and last-good images.
			selection += "AKS_FLEX_NODE_LAST_GOOD_IMAGE=" + previous + "\n"
		}
		if err = l.put("local", imageSelection, strings.NewReader(selection)); err != nil {
			return nil, err
		}
	}
	joined := *l
	stateCopy := *l.state
	joined.state = &stateCopy
	joined.Expected = map[string]string{"local": image.id}
	return &joined, nil
}

func (l *lab) bootstrapLocal(extra string) error {
	if l.ACLUpdates {
		extra += "AKS_FLEX_NODE_CONFIG_OVERRIDES={\"agent\":{\"enableACLUpdates\":true}}\n"
	}
	config, err := l.localConfig()
	if err != nil {
		return err
	}
	if err = l.put("local", baseConfig, strings.NewReader(config)); err != nil {
		return err
	}
	return l.put("local", bootstrapEnv, strings.NewReader("AKS_FLEX_NODE_BASE_CONFIG_FILE="+baseConfig+"\n"+extra))
}

// Invalid input is permanent: bootstrap must retain its inputs and exit 78
// instead of retrying. The rejoin that follows supplies fresh valid inputs.
func (l *lab) checkPermanentFailure() error {
	if err := l.bootstrapLocal("AKS_FLEX_NODE_AUTH=kerberos\n"); err != nil {
		return err
	}
	if err := l.onHost(`if systemctl start aks-flex-node-bootstrap.service; then exit 1; fi
unit=aks-flex-node-bootstrap.service
test "$(systemctl show "$unit" -p ActiveState --value)" = failed
test "$(systemctl show "$unit" -p ExecMainStatus --value)" = 78
test "$(systemctl show "$unit" -p NRestarts --value)" = 0
test -s /etc/aks-flex-node/bootstrap.env && test -s /etc/aks-flex-node/base-config.json`); err != nil {
		return fmt.Errorf("bootstrap did not stop permanently with retained inputs: %w", err)
	}
	return nil
}
