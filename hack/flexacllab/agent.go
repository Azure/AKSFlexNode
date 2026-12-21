package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type artifact struct {
	id                       string // OCI manifest digest or native executable SHA-256
	repository, registryPort string
	archive, archiveHash     string
}

func checksum(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	defer closeQuietly(f)
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func (l *lab) selected(target string) selection {
	if sel, ok := l.Upgraded[target]; ok {
		return sel
	}
	return l.Agent
}

func (l *lab) resolveSource(sel selection) error {
	if l.source != "" && l.resolved == sel {
		return nil
	}
	if sel.Binary != "" && l.Mode != "native" {
		return errors.New("--binary requires a native environment")
	}
	if sel.Version != "" && !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+([-.][a-zA-Z0-9.-]+)?$`).MatchString(sel.Version) {
		return errors.New("expected a release tag such as v0.5.0")
	}
	source := sel.Source
	if source == "" {
		source = "."
	}
	ref := sel.Ref
	if sel.Version != "" {
		ref = "refs/tags/" + sel.Version
	}
	if ref != "" {
		if _, err := l.cmd("git", "check-ref-format", "refs/heads/"+ref); err != nil || strings.HasPrefix(ref, "-") {
			return errors.New("invalid Git reference")
		}
		source = l.file("checkout")
		for _, args := range [][]string{
			{"init", "-q", source},
			{"-C", source, "fetch", "--depth=1", "https://github.com/Azure/AKSFlexNode.git", ref},
			{"-C", source, "checkout", "--detach", "FETCH_HEAD"},
		} {
			if _, err := l.cmd(append([]string{"git"}, args...)...); err != nil {
				return fmt.Errorf("fetch branch, tag or full commit ID: %w", err)
			}
		}
	}
	template := "scripts/aks-flex-node-agent-container.bu"
	if l.Mode == "native" {
		template = "scripts/aks-flex-node-bootstrap.bu"
	}
	for _, name := range []string{"go.mod", "scripts/bootstrap.sh", template} {
		if _, err := os.Stat(filepath.Join(source, name)); err != nil {
			return fmt.Errorf("run from the AKSFlexNode root or select a compatible --source: %w", err)
		}
	}
	l.source = source
	l.resolved = sel
	return nil
}

func (l *lab) prepare(sel selection, a *artifact) error {
	if err := l.resolveSource(sel); err != nil {
		return err
	}
	source := l.source
	if l.Mode == "native" {
		return l.nativeArtifact(sel, source, a)
	}
	if sel.Version != "" {
		body, err := l.cmd("gh", "release", "view", sel.Version, "--repo", "Azure/AKSFlexNode", "--json", "body", "--jq", ".body")
		if err != nil {
			return err
		}
		a.repository = "ghcr.io/azure/aks-flex-node-agent:" + sel.Version
		a.id = regexp.MustCompile(regexp.QuoteMeta(a.repository) + `@sha256:[0-9a-f]{64}`).FindString(body)
		if a.id == "" {
			return errors.New("release notes lack a pinned agent image")
		}
		_, a.id, _ = strings.Cut(a.id, "@")
		return nil
	}
	tag := "localhost/" + l.name() + ":agent"
	if err := l.buildImage(source, "aks-flex-node-agent", tag); err != nil {
		return err
	}
	var err error
	if a.registryPort, err = l.registry(); err != nil {
		return err
	}
	digest := l.file("manifest.digest")
	if _, err = l.cmd("podman", "push", "--tls-verify=false", "--digestfile", digest, tag, "127.0.0.1:"+a.registryPort+"/aks-flex-node-agent:dev"); err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Clean(digest))
	if err != nil {
		return err
	}
	a.id = strings.TrimSpace(string(raw))
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(a.id) {
		return errors.New("invalid image manifest digest")
	}
	a.repository = "127.0.0.1:5099/aks-flex-node-agent"
	return nil
}

// The production controller Dockerfile copies its entire context. Restrict
// both builds to their inputs, even for a custom state directory in the tree.
func (l *lab) buildImage(source, component, tag string) error {
	ignore := l.file("build.ignore")
	if err := os.WriteFile(ignore, []byte("*\n!go.mod\n!go.sum\n!cmd\n!pkg\n!scripts\n"), 0600); err != nil {
		return err
	}
	commit, err := l.cmd("git", "-C", source, "rev-parse", "--short", "HEAD")
	if err != nil {
		return err
	}
	file := "Dockerfile." + component
	if _, err = l.cmd("podman", "build", "--ignorefile", ignore, "-f", filepath.Join(source, file), "--build-arg", "GIT_COMMIT="+commit, "-t", tag, source); err != nil {
		return fmt.Errorf("build %s: %w", file, err)
	}
	return nil
}

func (l *lab) registryID() (string, error) {
	return l.cmd("podman", "ps", "-aq", "--no-trunc", "--filter", "label=flexacllab="+l.Owner, "--filter", "name=^"+l.name()+"-registry$")
}
func (l *lab) registry() (string, error) {
	id, err := l.registryID()
	if err != nil {
		return "", err
	}
	if id == "" {
		id, err = l.cmd("podman", "run", "-d", "--name", l.name()+"-registry", "--label", "flexacllab="+l.Owner, "-p", "127.0.0.1::5000", "docker.io/library/registry:2")
	} else {
		_, err = l.cmd("podman", "start", id)
	}
	if err != nil {
		return "", err
	}
	addr, err := l.cmd("podman", "port", id, "5000/tcp")
	if err != nil {
		return "", err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return "", errors.New("expected loopback registry")
	}
	return port, nil
}

// New ACL builds disable SSH forwarding. Transport the registry's content
// over stdin and serve it only on the worker's loopback during the pull.
func (l *lab) serveImage(t string, a artifact) (func(), error) {
	if a.registryPort == "" {
		return func() {}, nil
	}
	id, err := l.registryID()
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("lab registry disappeared")
	}
	if err = l.stream(t, `sudo -n mkdir -p /var/lib/flexacllab-registry && sudo -n tar -xf - -C /var/lib/flexacllab-registry`, "podman", "cp", id+":/var/lib/registry/.", "-"); err != nil {
		return nil, fmt.Errorf("copy image layers: %w", err)
	}
	const image = "docker.io/library/registry:2"
	if err = l.stream(t, "sudo -n ctr -n flexacllab images import -", "podman", "save", "--format", "docker-archive", image); err != nil {
		return nil, fmt.Errorf("import guest registry: %w", err)
	}
	unit := "flexacllab-registry"
	stop := func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 30*time.Second)
		defer cancel()
		cleanup.ctx = ctx
		_, _ = cleanup.remote(t, "sudo -n systemctl stop "+unit)
	}
	// A power loss can leave a container record even with ctr run --rm.
	if _, err = l.remote(t, `sudo -n systemctl stop flexacllab-registry 2>/dev/null || true
sudo -n ctr -n flexacllab task delete --force registry 2>/dev/null || true
sudo -n ctr -n flexacllab container delete registry 2>/dev/null || true`); err != nil {
		return nil, err
	}
	cmd := "sudo -n systemd-run --collect --unit=" + unit + " --property=RuntimeMaxSec=30min /usr/bin/ctr -n flexacllab run --rm --net-host" +
		" --env REGISTRY_HTTP_ADDR=127.0.0.1:5099 --mount type=bind,src=/var/lib/flexacllab-registry,dst=/var/lib/registry,options=rbind:rw " + image + " registry /bin/registry serve /etc/docker/registry/config.yml"
	if _, err = l.remote(t, cmd); err != nil {
		return nil, fmt.Errorf("start guest registry: %w", err)
	}
	if err = l.wait(time.Minute, func() error { _, err := l.remote(t, "curl -fsS --max-time 3 http://127.0.0.1:5099/v2/"); return err }); err != nil {
		stop()
		return nil, fmt.Errorf("check guest registry service: %w", err)
	}
	return stop, nil
}

func (l *lab) put(t, path string, data io.Reader) error {
	_, err := l.invoke(data, "", append(l.sshArgs(t), "sudo -n install -D -m 0600 /dev/stdin "+quote(path))...)
	return err
}

func (l *lab) install(t string, a artifact) error {
	installed, err := l.remote(t, "if test -e /etc/systemd/system/aks-flex-node-agent.service; then echo installed; fi")
	if err != nil {
		return fmt.Errorf("check agent installation: %w", err)
	}
	if installed == "installed" {
		return errors.New("agent is installed but inactive; inspect its service before retrying")
	}
	stopRegistry, err := l.serveImage(t, a)
	if err != nil {
		return err
	}
	defer stopRegistry()
	dir := "/etc/aks-flex-node/"
	env := ""
	if l.Mode == "native" {
		dir += "first-boot/"
		if err = l.uploadNative(t, a); err != nil {
			return err
		}
		env = "AKS_FLEX_NODE_AGENT_URL=file:///run/flex-agent.tgz\nAKS_FLEX_NODE_AGENT_SHA256=" + a.archiveHash + "\n"
	} else {
		// Scope plain HTTP to the guest registry. Published releases use TLS.
		hosts := "/etc/aks-flex-node-registry"
		if err = l.put(t, hosts+"/127.0.0.1:5099/hosts.toml", strings.NewReader("server = \"http://127.0.0.1:5099\"\n")); err != nil {
			return err
		}
		settings := "AKS_FLEX_NODE_IMAGE=" + a.repository + "@" + a.id + "\nAKS_FLEX_NODE_PULL_ARGS=--hosts-dir=" + hosts + "\n"
		if err = l.put(t, "/etc/sysconfig/aks-flex-node-container", strings.NewReader(settings)); err != nil {
			return err
		}
	}
	if l.Environment == "local" {
		config, err := l.localConfig()
		if err != nil {
			return err
		}
		if err = l.put(t, dir+"base-config.json", strings.NewReader(config)); err != nil {
			return err
		}
		env += "AKS_FLEX_NODE_BASE_CONFIG_FILE=" + dir + "base-config.json\n"
	} else {
		auth := "msi"
		if t == "local" {
			auth = "arc"
		}
		env += "AKS_FLEX_NODE_FETCH_BOOTSTRAP_DATA=true\nAKS_FLEX_NODE_CLUSTER_RESOURCE_ID=" + l.clusterID() + "\nAKS_FLEX_NODE_AGENT_POOL_NAME=" + pool + "\nAKS_FLEX_NODE_AUTH=" + auth + "\n"
	}
	if err = l.put(t, dir+"bootstrap.env", strings.NewReader(env)); err != nil {
		return err
	}
	l.Expected[t] = a.id
	if err = l.save(); err != nil {
		return err
	}
	// A oneshot service with Restart=on-failure can report a successful
	// start job even though it only scheduled another attempt.
	_, err = l.remote(t, "sudo -n systemctl enable --now aks-flex-node-bootstrap.service && systemctl is-enabled --quiet aks-flex-node-agent")
	if err != nil {
		if l.arcDiscoveryFailed(t) {
			return errors.New("the Arc host connected, but the agent container could not authenticate to fetch AKS bootstrap data (Identity not found); see hack/flexacllab/README.md")
		}
		return fmt.Errorf("bootstrap did not enable the agent; see flexacllab logs %s: %w", t, err)
	}
	return nil
}

func (l *lab) runningID(t string) (string, error) {
	if _, err := l.remote(t, "systemctl is-active --quiet aks-flex-node-agent"); err != nil {
		return "", err
	}
	if l.Mode == "native" {
		out, err := l.remote(t, `sudo -n sha256sum /proc/$(systemctl show -p MainPID --value aks-flex-node-agent)/exe`)
		id, _, _ := strings.Cut(out, " ")
		return id, err
	}
	ref, err := l.remote(t, `sudo -n ctr -n aks-flex containers info aks-flex-node | jq -er '.Image // .image'`)
	if err != nil {
		return "", err
	}
	_, digest, ok := strings.Cut(ref, "@")
	if !ok || !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(digest) {
		return "", errors.New("running container is not pinned by digest")
	}
	return digest, nil
}

func (l *lab) upgrade(targets []string, sel selection) error {
	var a artifact
	if err := l.step("Prepare candidate", func() error { return l.prepare(sel, &a) }); err != nil {
		return err
	}
	for _, t := range targets {
		current, err := l.runningID(t)
		if err != nil {
			return err
		}
		if current == a.id {
			l.row(l.node(t), "Already current")
		} else if err = l.step("Upgrade "+t, func() error {
			if l.Mode == "native" {
				return l.upgradeNative(t, a)
			}
			return l.upgradeContainer(t, a)
		}); err != nil {
			return err
		}
		l.Expected[t] = a.id
		if l.Upgraded == nil {
			l.Upgraded = make(map[string]selection)
		}
		l.Upgraded[t] = sel
		if err = l.save(); err != nil {
			return err
		}
		if err = l.ready(t); err != nil {
			return err
		}
	}
	return nil
}

func (l *lab) upgradeContainer(t string, a artifact) error {
	stopRegistry, err := l.serveImage(t, a)
	if err != nil {
		return err
	}
	defer stopRegistry()
	name := "flex-upgrade-" + randomID(6)
	op := fmt.Sprintf(`{
  "apiVersion": "unbounded-cloud.io/v1alpha3", "kind": "MachineOperation",
  "metadata": {"name": %q},
  "spec": {
    "machineRef": %q, "operationKind": "AgentUpgrade", "ttlSecondsAfterFinished": 3600,
    "parameters": {"downloadURL": %q, "sha256": %q}
  }
}`, name, l.node(t), "oci://"+a.repository, strings.TrimPrefix(a.id, "sha256:"))
	if _, err = l.kubeInput(op, "create", "-f", "-"); err != nil {
		return err
	}
	for deadline := time.Now().Add(15 * time.Minute); time.Now().Before(deadline); {
		phase, err := l.kubectl("get", "machineoperation", name, "-o", "jsonpath={.status.phase}")
		if err != nil {
			return err
		}
		switch phase {
		case "Complete":
			return nil
		case "Failed":
			return fmt.Errorf("AgentUpgrade failed; inspect machineoperation/%s", name)
		}
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-time.After(4 * time.Second):
		}
	}
	return fmt.Errorf("timed out waiting for machineoperation/%s", name)
}
