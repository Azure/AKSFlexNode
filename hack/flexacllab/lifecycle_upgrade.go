package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Build from this lab's agent. The good candidate changes the executable
// digest without changing its behavior. The second passes the version check
// but fails on activation so the production recovery unit must roll it back.
func (l *lab) candidate(broken bool) (artifact, error) {
	name := "good"
	recipe := `RUN printf '\nflexacllab upgrade\n' >> /opt/aks-flex-node/bin/aks-flex-node`
	if broken {
		name = "broken"
		recipe = `RUN cd /opt/aks-flex-node/bin && mv aks-flex-node original && \
    printf '%s\n' '#!/bin/bash' 'if [[ $1 == version ]]; then exec /opt/aks-flex-node/bin/original "$@"; fi' 'exit 1' > aks-flex-node && chmod 0755 aks-flex-node`
	}
	dir, err := os.MkdirTemp(l.file(""), "candidate-")
	if err != nil {
		return artifact{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	base := "localhost/" + l.name() + ":agent"
	tag := base + "-" + name
	if _, err = l.input("FROM "+base+"\n"+recipe+"\n", "podman", "build", "--pull=never", "-f", "-", "-t", tag, dir); err != nil {
		return artifact{}, fmt.Errorf("build %s candidate from %s: %w", name, base, err)
	}
	var image artifact
	err = l.pushAgent(tag, name, &image)
	return image, err
}

func (l *lab) agentHash() (string, error) {
	out, err := l.inAgent("sha256sum /opt/aks-flex-node/bin/aks-flex-node")
	if err != nil {
		return "", err
	}
	hash, _, _ := strings.Cut(out, " ")
	return hash, nil
}

func (l *lab) verifyCandidate(image artifact, hash string) error {
	return l.wait(3*time.Minute, func() error {
		running, err := l.runningID("local")
		if err != nil {
			return err
		}
		if running != image.id {
			return errors.New("unexpected active image digest")
		}
		current, err := l.agentHash()
		if err != nil {
			return err
		}
		if current != hash {
			return errors.New("unexpected active binary")
		}
		slot, err := l.slot()
		if err != nil {
			return err
		}
		out, err := l.remote("local", "sudo -n sha256sum /var/lib/machines/"+slot+"/usr/local/bin/aks-flex-node")
		if err != nil {
			return err
		}
		if !strings.HasPrefix(out, hash+" ") {
			return errors.New("worker credential plugin differs from active agent")
		}
		return nil
	})
}

func (l *lab) checkUpgrade() error {
	original := artifact{repository: "127.0.0.1:5099/aks-flex-node-agent", id: l.Expected["local"]}
	before, err := l.agentHash()
	if err != nil {
		return err
	}
	good, err := l.candidate(false)
	if err != nil {
		return err
	}
	broken, err := l.candidate(true)
	if err != nil {
		return err
	}
	// Four restarts (including recovery) must fit the agent unit's five starts
	// in five minutes. Don't clear the production start limit.
	if err = l.wait(6*time.Minute, func() error {
		return l.onHost(`starts=$(journalctl -b -u aks-flex-node-agent.service --since=-5min --no-pager | grep -c 'Starting aks-flex-node-agent.service' || true)
test "$starts" -le 1`)
	}); err != nil {
		return fmt.Errorf("agent start budget: %w", err)
	}
	stop, err := l.serveImage("local", good)
	if err != nil {
		return err
	}
	defer stop()
	// Prove the original and both candidates are present before switching.
	for _, image := range []artifact{original, good, broken} {
		if err = l.onHost(`curl -fsSI --max-time 10 -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' ` + quote("http://127.0.0.1:5099/v2/aks-flex-node-agent/manifests/"+image.id) + " >/dev/null"); err != nil {
			return fmt.Errorf("manifest %s unavailable: %w", image.id, err)
		}
	}
	if err = l.operation("local", "AgentUpgrade", good.parameters(), "Complete", ""); err != nil {
		return err
	}
	upgraded, err := l.agentHash()
	if err != nil {
		return err
	}
	if upgraded == before {
		return errors.New("candidate did not change the agent binary")
	}
	if err = l.verifyCandidate(good, upgraded); err != nil {
		return err
	}
	if err = l.operation("local", "AgentUpgrade", broken.parameters(), "Failed", ""); err != nil {
		return err
	}
	if err = l.verifyCandidate(good, upgraded); err != nil {
		return fmt.Errorf("rollback: %w", err)
	}
	if err = l.checkRejections(good); err != nil {
		return err
	}
	if err = l.operation("local", "AgentUpgrade", original.parameters(), "Complete", ""); err != nil {
		return err
	}
	if err = l.verifyCandidate(original, before); err != nil {
		return err
	}
	images, err := l.remote("local", "sudo -n ctr -n aks-flex images ls -q")
	if err != nil {
		return err
	}
	if strings.Contains(images, broken.id) || !strings.Contains(images, good.id) {
		return errors.New("expected only the last good candidate to be retained")
	}
	return l.ready("local")
}

func (l *lab) checkRejections(good artifact) error {
	selection, err := l.remote("local", "sudo -n sha256sum "+imageSelection)
	if err != nil {
		return err
	}
	p := good.parameters()
	for _, invalid := range []map[string]string{
		{"downloadURL": p["downloadURL"]},
		{"downloadURL": p["downloadURL"] + "@" + good.id, "sha256": p["sha256"]},
		{"downloadURL": "https://example.invalid/agent.tar.gz", "sha256": p["sha256"]},
	} {
		if err = l.operation("local", "AgentUpgrade", invalid, "Failed", "InvalidParameters"); err != nil {
			return err
		}
	}
	after, err := l.remote("local", "sudo -n test ! -e /etc/aks-flex-node/agent-upgrade-signal.json && sudo -n sha256sum "+imageSelection)
	if err != nil || after != selection {
		return errors.New("rejected upgrade changed image selection or left a signal")
	}
	return nil
}
