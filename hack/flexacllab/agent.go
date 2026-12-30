package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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
	if err := l.checkBuildPaths(source); err != nil {
		return err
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
	return l.pushAgent(tag, "dev", a)
}

func (l *lab) pushAgent(tag, version string, a *artifact) error {
	var err error
	if a.registryPort, err = l.registry(); err != nil {
		return err
	}
	digest := l.file(version + ".digest")
	if _, err = l.cmd("podman", "push", "--tls-verify=false", "--digestfile", digest, tag, "127.0.0.1:"+a.registryPort+"/aks-flex-node-agent:"+version); err != nil {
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

var buildDirs = []string{"cmd", "pkg", "scripts"}

// The controller copies the entire build context. Check the real paths before
// creating keys or invoking Podman: a negated ignore rule includes descendants.
func (l *lab) checkBuildPaths(source string) error {
	stateDir, err := filepath.EvalSymlinks(l.dir)
	if err != nil {
		return fmt.Errorf("resolve state directory: %w", err)
	}
	root, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	for _, dir := range buildDirs {
		input, err := filepath.EvalSymlinks(filepath.Join(root, dir))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("resolve build input %s: %w", dir, err)
		}
		rel, err := filepath.Rel(input, stateDir)
		if err != nil {
			return err
		}
		if filepath.IsLocal(rel) {
			return fmt.Errorf("choose a --state-dir outside the selected source's %s directory; it is included in the image build", dir)
		}
	}
	return nil
}

func (l *lab) buildImage(source, component, tag string) error {
	ignore := l.file("build.ignore")
	rules := "*\n!go.mod\n!go.sum\n!" + strings.Join(buildDirs, "\n!") + "\n"
	if err := os.WriteFile(ignore, []byte(rules), 0600); err != nil {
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

// Collect offline so the registry cannot accept writes during the sweep.
// Keep the current version of each lab tag, including rollback fixtures.
func (l *lab) compactRegistry(id string) error {
	if _, err := l.cmd("podman", "stop", id); err != nil {
		return err
	}
	_, err := l.cmd("podman", "run", "--rm", "--volumes-from", id, "--entrypoint", "/bin/registry",
		"docker.io/library/registry:2", "garbage-collect", "--delete-untagged", "/etc/docker/registry/config.yml")
	_, restartErr := l.cmd("podman", "start", id)
	return errors.Join(err, restartErr)
}

// New ACL builds disable SSH forwarding. Transport the registry's content
// over stdin and serve it only on the worker's loopback during the pull.
func (l *lab) serveImage(t string, a artifact) (stop func(), result error) {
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
	if err = l.compactRegistry(id); err != nil {
		return nil, fmt.Errorf("prune untagged lab images: %w", err)
	}
	// A failed transfer or power loss may leave a partial tree or a stale
	// container. Stop it before touching the data, including on the next run.
	const clear = `sudo -n systemctl stop flexacllab-registry 2>/dev/null || true
sudo -n ctr -n flexacllab task delete --force registry 2>/dev/null || true
sudo -n ctr -n flexacllab container delete registry 2>/dev/null || true
sudo -n rm -rf -- /var/lib/flexacllab-registry`
	if _, err = l.remote(t, clear); err != nil {
		return nil, fmt.Errorf("clear guest registry: %w", err)
	}
	cleanupRegistry := func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 30*time.Second)
		defer cancel()
		cleanup.ctx = ctx
		if _, err := cleanup.remote(t, clear); err != nil {
			l.detail("guest registry cleanup failed on %s; retrying before next transfer", t)
		}
	}
	defer func() {
		if result != nil {
			cleanupRegistry()
		}
	}()
	if err = l.stream(t, `sudo -n mkdir -p /var/lib/flexacllab-registry && sudo -n tar -xf - -C /var/lib/flexacllab-registry`, "podman", "cp", id+":/var/lib/registry/.", "-"); err != nil {
		return nil, fmt.Errorf("copy image layers: %w", err)
	}
	const image = "docker.io/library/registry:2"
	if err = l.stream(t, "sudo -n ctr -n flexacllab images import -", "podman", "save", "--format", "docker-archive", image); err != nil {
		return nil, fmt.Errorf("import guest registry: %w", err)
	}
	cmd := "sudo -n systemd-run --collect --unit=flexacllab-registry --property=RuntimeMaxSec=30min /usr/bin/ctr -n flexacllab run --rm --net-host" +
		" --env REGISTRY_HTTP_ADDR=127.0.0.1:5099 --mount type=bind,src=/var/lib/flexacllab-registry,dst=/var/lib/registry,options=rbind:rw " + image + " registry /bin/registry serve /etc/docker/registry/config.yml"
	if _, err = l.remote(t, cmd); err != nil {
		return nil, fmt.Errorf("start guest registry: %w", err)
	}
	if err = l.wait(time.Minute, func() error { _, err := l.remote(t, "curl -fsS --max-time 3 http://127.0.0.1:5099/v2/"); return err }); err != nil {
		return nil, fmt.Errorf("check guest registry service: %w", err)
	}
	return cleanupRegistry, nil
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
	if l.ACLUpdates {
		override := `{"agent":{"enableACLUpdates":true}}`
		// The native unit uses systemd EnvironmentFile. The container's
		// bootstrap script instead reads everything after '=' literally.
		if l.Mode == "native" {
			override = quote(override)
		}
		env += "AKS_FLEX_NODE_CONFIG_OVERRIDES=" + override + "\n"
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

// After a quick restart, SSH and a stale Node Ready condition can precede
// both the agent service and its container. Bound the SSH probes as well.
func (l *lab) waitAgentReady(t string) error {
	want := l.Expected[l.target(t)]
	if want == "" {
		return fmt.Errorf("no expected agent artifact for %s; run up first", t)
	}
	const timeout = 2 * time.Minute
	ctx, cancel := context.WithTimeout(l.ctx, timeout)
	defer cancel()
	probe := *l
	probe.ctx = ctx
	var lastErr error
	err := probe.wait(timeout, func() error {
		actual, err := probe.runningID(t)
		if err == nil && actual != want {
			err = errors.New("running agent does not match expected artifact")
		}
		if ctx.Err() == nil {
			lastErr = err
		}
		return err
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && lastErr != nil {
			err = fmt.Errorf("%w: %w", err, lastErr)
		}
		return fmt.Errorf("waiting for agent on %s: %w; see flexacllab logs %s", t, err, t)
	}
	return nil
}

func (l *lab) upgrade(targets []string, sel selection) error {
	var a artifact
	if err := l.step("Prepare candidate", func() error { return l.prepare(sel, &a) }); err != nil {
		return err
	}
	for _, t := range targets {
		l := l.worker(t)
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
	return l.operation(t, "AgentUpgrade", a.parameters(), "Complete", "")
}

func (a artifact) parameters() map[string]string {
	return map[string]string{"downloadURL": "oci://" + a.repository, "sha256": strings.TrimPrefix(a.id, "sha256:")}
}

func (l *lab) operation(t, kind string, params map[string]string, wantPhase, wantReason string) error {
	name := "flex-" + strings.ToLower(kind) + "-" + randomID(6)
	if err := l.createOperation(t, name, kind, params); err != nil {
		return err
	}
	return l.awaitOperation(name, kind, wantPhase, wantReason)
}

func (l *lab) createOperation(t, name, kind string, params map[string]string) error {
	spec := map[string]any{"machineRef": l.node(t), "operationKind": kind, "ttlSecondsAfterFinished": 3600}
	if params != nil {
		spec["parameters"] = params
	}
	op, err := json.Marshal(map[string]any{"apiVersion": "unbounded-cloud.io/v1alpha3", "kind": "MachineOperation", "metadata": map[string]string{"name": name}, "spec": spec})
	if err != nil {
		return err
	}
	l.detail("request machineoperation/%s", name)
	_, err = l.kubeInput(string(op), "create", "-f", "-")
	return err
}

func (l *lab) awaitOperation(name, kind, wantPhase, wantReason string) error {
	for deadline := time.Now().Add(30 * time.Minute); time.Now().Before(deadline); {
		status, err := l.kubectl("get", "machineoperation", name, "-o", `jsonpath={.status.phase}|{.status.conditions[?(@.type=="Completed")].reason}`)
		if err != nil {
			return err
		}
		phase, reason, _ := strings.Cut(status, "|")
		if phase == "Complete" || phase == "Failed" {
			if phase != wantPhase || (wantReason != "" && reason != wantReason) {
				return fmt.Errorf("unexpected %s result %s (%s); inspect machineoperation/%s", kind, phase, reason, name)
			}
			return nil
		}
		select {
		case <-l.ctx.Done():
			return l.ctx.Err()
		case <-time.After(4 * time.Second):
		}
	}
	return fmt.Errorf("timed out waiting for machineoperation/%s", name)
}
