package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/tidwall/gjson"
)

const (
	pivotNS       = "unbounded-system"
	pivotPrefix   = "centerpivot.unbounded-cloud.io/"
	pivotSelector = "flexacllab.azure.com/worker"
	pivotHost     = "192.168.118.1"
)

// The upstream policies constrain what the controller itself may write.
// Enforce the host owner's side of the contract on the two lab workers.
const singleWriter = `apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata: {name: flexacllab-update-writer}
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
    - apiGroups: [""]
      apiVersions: ["v1"]
      operations: ["CREATE", "UPDATE"]
      resources: ["nodes"]
  matchConditions:
  - name: flex-worker
    expression: "object.metadata.name in ['WORKER_A', 'WORKER_B']"
  validations:
  - expression: >-
      request.userInfo.username == 'system:serviceaccount:unbounded-system:centerpivot' ||
      (oldObject == null ? !('acl.azure.com/update-request' in object.metadata.?annotations.orValue({})) :
      object.metadata.?annotations.orValue({})[?'acl.azure.com/update-request'] ==
      oldObject.metadata.?annotations.orValue({})[?'acl.azure.com/update-request'])
    message: only the lab Centerpivot controller can change the update request
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata: {name: flexacllab-update-writer}
spec:
  policyName: flexacllab-update-writer
  validationActions: [Deny]`

type pivotRun struct {
	*lab
	workers  []*lab
	before   map[string]bootIdentity
	ids      map[string]bool
	identity map[string]string
	server   *omaha
	backend  *nebraska
	image    string
}

func (l *lab) testCenterpivot() (result error) {
	if l.Workers != 2 || l.Environment != "local" || !l.ACLUpdates || l.Mode != "container" || l.rollback || l.handoff || l.centerpivot == "" || l.cosi == "" || l.targetVersion == "" {
		return errors.New("use a fresh local --workers 2 --acl-updates lab and supply --centerpivot-source DIR --cosi FILE --target-version VERSION")
	}
	var err error
	l.centerpivot, err = filepath.Abs(l.centerpivot)
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Clean(l.cosi))
	if err != nil {
		return err
	}
	defer closeQuietly(f)
	img, err := readCOSI(f, l.targetVersion)
	if err != nil {
		return err
	}
	p := &pivotRun{lab: l, workers: []*lab{l, l.worker("peer")}, before: map[string]bootIdentity{}, ids: map[string]bool{}, identity: map[string]string{}, image: "localhost/" + l.name() + ":centerpivot"}
	target, err := semver.StrictNewVersion(img.version)
	if err != nil {
		return err
	}
	for _, w := range p.workers {
		if err = w.localTestLab(); err != nil {
			return err
		}
		if err = w.checkTrident(); err != nil {
			return err
		}
		b, err := w.bootIdentity()
		if err != nil {
			return err
		}
		current, err := semver.StrictNewVersion(b.version)
		if err != nil || !target.GreaterThan(current) || b.hash == img.usrHash {
			return errors.New("the target image must be newer than both workers")
		}
		name := w.node("local")
		raw, err := w.kubectl("get", "node", name, "-ojson")
		if err != nil {
			return err
		}
		if gjson.Get(raw, "metadata.annotations").Map()[requestKey].Exists() || gjson.Get(raw, "spec.unschedulable").Bool() || len(gjson.Get(raw, "spec.taints").Array()) > 0 {
			return fmt.Errorf("worker %s already has a request or is cordoned", name)
		}
		p.before[name] = b
	}
	if out, err := l.kubectl("get", "clusterrole/centerpivot", "namespace/"+pivotNS, "--ignore-not-found", "-oname"); err != nil || out != "" {
		return errors.New("expected an unused Centerpivot installation and namespace; use a fresh lab")
	}
	if err = p.checkFleetNetwork(); err != nil {
		return err
	}
	ops, err := l.kubectl("get", "--raw", "/apis/unbounded-cloud.io/v1alpha3/machineoperations")
	if err != nil {
		return fmt.Errorf("require v1alpha3 MachineOperations for maintenance coordination: %w", err)
	}
	for _, op := range gjson.Get(ops, "items").Array() {
		phase := op.Get("status.phase").String()
		if _, ok := p.before[op.Get("spec.machineRef").String()]; ok && phase != "Complete" && phase != "Failed" {
			return errors.New("finish outstanding MachineOperations before enrollment")
		}
	}
	if err = l.step("Build and distribute Centerpivot", p.build); err != nil {
		return err
	}
	defer func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		result = errors.Join(result, cleanup.removeNebraska())
	}()
	if err = l.step("Start local Nebraska", func() error { p.backend, err = l.startNebraska(); return err }); err != nil {
		return err
	}
	// Both the controller pods and Trident must contact the very same TLS
	// endpoint. This address lives only on this lab's private bridge.
	if ok, err := l.checkLink(l.bridge()); err != nil || !ok {
		return errors.New("cannot verify lab bridge")
	}
	if _, err = l.sudo("ip", "addr", "add", pivotHost+"/24", "dev", l.bridge()); err != nil {
		return err
	}
	defer func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		_, err := cleanup.sudo("ip", "addr", "del", pivotHost+"/24", "dev", l.bridge())
		result = errors.Join(result, err)
	}()
	server, stop, err := l.serveUpdate(f, img, "", pivotHost, pivotHost, p.backend.proxy(), p.workers)
	if err != nil {
		return err
	}
	p.server = server
	defer func() { result = errors.Join(result, stop()) }()
	if err = p.backend.publish(l.ctx, server); err != nil {
		return err
	}
	for _, w := range p.workers {
		if _, err = w.remote("local", "curl -fsSI --max-time 15 "+quote(server.url+"/target.cosi")+" >/dev/null"); err != nil {
			return fmt.Errorf("worker %s cannot reach the lab HTTPS endpoint: %w", w.node("local"), err)
		}
	}
	// Freeze the writer before removing the test backend, including on
	// failure. A graceful pause alone allows a staged update to finalize.
	defer func() {
		cleanup := *l
		ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), 2*time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		out, err := cleanup.kubectl("-n", pivotNS, "get", "deployment/centerpivot", "--ignore-not-found", "-oname")
		if err == nil && out != "" {
			_, err = cleanup.kubectl("-n", pivotNS, "scale", "deployment/centerpivot", "--replicas=0")
			if err == nil {
				_, err = cleanup.kubectl("-n", pivotNS, "wait", "--for=delete", "pod", "-l", "app.kubernetes.io/name=centerpivot", "--timeout=90s")
			}
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("stop lab controller: %w", err))
		}
	}()
	if err = l.step("Admission and paused rollout", p.installPivot); err != nil {
		return err
	}
	if err = l.step("Workload and disruption budget", p.workload); err != nil {
		return err
	}
	if err = l.step("Serial Centerpivot rollout", p.roll); err != nil {
		return err
	}
	return l.step("Boot and Nebraska evidence", p.verify)
}

func (p *pivotRun) checkFleetNetwork() error {
	for _, args := range [][]string{{"-j", "route", "show", "table", "all", "root", "192.168.118.0/24"}, {"-j", "addr", "show", "to", "192.168.118.0/24"}} {
		raw, err := p.cmd(append([]string{"ip"}, args...)...)
		if err != nil || !gjson.Parse(raw).IsArray() || len(gjson.Parse(raw).Array()) != 0 {
			return errors.New("lab bridge range 192.168.118.0/24 already in use or could not be checked")
		}
	}
	return nil
}

func (p *pivotRun) build() error {
	work, err := os.MkdirTemp(p.file(""), "centerpivot-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	if _, err = p.invoke(nil, p.centerpivot, "go", "build", "-trimpath", "-o", filepath.Join(work, "centerpivot"), "./cmd/centerpivot"); err != nil {
		return fmt.Errorf("build controller: %w", err)
	}
	if err = os.WriteFile(filepath.Join(work, "Containerfile"), []byte("FROM scratch\nCOPY centerpivot /centerpivot\nENTRYPOINT [\"/centerpivot\"]\n"), 0600); err != nil {
		return err
	}
	if _, err = p.cmd("podman", "build", "-t", p.image, work); err != nil {
		return err
	}
	archive := filepath.Join(work, "image.tar")
	if _, err = p.cmd("podman", "save", "--format", "docker-archive", "-o", archive, p.image); err != nil {
		return err
	}
	if err = p.kind("load", "image-archive", archive, "--name", p.name()); err != nil {
		return err
	}
	for _, w := range p.workers {
		slot := p.before[w.node("local")].slot
		cmd := `sudo -n nsenter -t "$(machinectl show ` + slot + ` -p Leader --value)" -m -p -r -- /bin/sh -c 'ctr -n k8s.io images import -'`
		if err = w.stream("local", cmd, "cat", archive); err != nil {
			return fmt.Errorf("import node-info on %s: %w", w.node("local"), err)
		}
	}
	return nil
}

func (p *pivotRun) policy(budget int) (string, error) {
	spec := map[string]any{
		"name": "flex", "maxUnavailable": budget, "nebraskaURL": p.server.url + "/v1/update", "caConfigMap": "flex-ca",
		"apps":          []map[string]string{{"name": "acl", "appID": p.backend.app, "defaultTrack": "pin-" + p.targetVersion}},
		"checkInterval": "2m", "statusDeadline": "2m", "drainDeadline": "5m", "restartDeadline": "15m",
		"recoveryDeadline": "5m", "settleTime": "30s", "updateTimeout": "75m",
	}
	data, err := json.Marshal(map[string]any{"policies": []any{spec}})
	return string(data), err
}

func (p *pivotRun) setBudget(budget int) error {
	policy, err := p.policy(budget)
	if err != nil {
		return err
	}
	return p.configMap("centerpivot-config", "policies.yaml", policy)
}

func (p *pivotRun) configMap(name, key, value string) error {
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]string{"name": name, "namespace": pivotNS}, "data": map[string]string{key: value}})
	if err != nil {
		return err
	}
	_, err = p.apply(string(data))
	return err
}

func (p *pivotRun) installPivot() error {
	policy, err := p.policy(0)
	if err != nil {
		return err
	}
	source := p.file("policies.yaml")
	if err = os.WriteFile(source, []byte(policy), 0600); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(p.file(""), "manifests-")
	if err != nil {
		return err
	}
	if _, err = p.invoke(nil, p.centerpivot, "go", "run", "./cmd/centerpivot/internal/render", "--policies", source, "--output-dir", dir, "--namespace", pivotNS, "--image", p.image, "--trident-prefix", "acl.azure.com", "--node-info-selector", pivotSelector+"=true", "--machine-operations"); err != nil {
		return fmt.Errorf("render independent installation: %w", err)
	}
	if _, err = p.kubectl("create", "namespace", pivotNS); err != nil {
		return err
	}
	if _, err = p.kubectl("apply", "-f", filepath.Join(p.centerpivot, "deploy/machina/crd/unbounded-cloud.io_machines.yaml")); err != nil {
		return err
	}
	if _, err = p.kubectl("wait", "--for=condition=Established", "crd/machines.unbounded-cloud.io", "--timeout=120s"); err != nil {
		return err
	}
	if err = p.configMap("flex-ca", "ca.crt", p.server.ca); err != nil {
		return err
	}
	if err = p.setBudget(0); err != nil {
		return err
	}
	if _, err = p.apply(strings.NewReplacer("WORKER_A", p.node("local"), "WORKER_B", p.node("peer")).Replace(singleWriter)); err != nil {
		return fmt.Errorf("install single writer admission: %w", err)
	}
	for _, w := range p.workers {
		if _, err = p.kubectl("label", "node", w.node("local"), pivotSelector+"=true"); err != nil {
			return err
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 || filepath.Base(files[0]) != "00-admission.yaml" {
		return errors.New("missing Centerpivot admission manifests")
	}
	for _, path := range files {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return err
		}
		manifest := strings.ReplaceAll(string(data), "imagePullPolicy: Always", "imagePullPolicy: Never")
		if _, err = p.apply(manifest); err != nil {
			return fmt.Errorf("install %s: %w", filepath.Base(path), err)
		}
	}
	for _, name := range []string{"deployment/centerpivot", "daemonset/centerpivot-node-info"} {
		if _, err = p.kubectl("-n", pivotNS, "rollout", "status", name, "--timeout=180s"); err != nil {
			return fmt.Errorf("wait for %s: %w", name, err)
		}
	}
	if err = p.checkAdmission(); err != nil {
		return err
	}
	if err = p.checkControllerTLS(); err != nil {
		return err
	}
	// DaemonSet readiness can precede the first successful Node patch. Check
	// the whole inventory before enrolling even the first Machine.
	for _, w := range p.workers {
		name := w.node("local")
		if err = p.wait(5*time.Minute, func() error {
			raw, err := p.kubectl("get", "node", name, "-ojson")
			if err != nil {
				return err
			}
			info := gjson.Get(raw, "metadata.annotations").Map()[pivotPrefix+"agent-info"].String()
			id := gjson.Get(info, "machineId").String()
			if !uuid.MatchString(id) || gjson.Get(info, "currentVersion").String() != p.before[name].version || gjson.Get(raw, "metadata.uid").String() != p.before[name].uid {
				return fmt.Errorf("waiting for node-info identity and booted version for %s", name)
			}
			p.identity[name] = id
			return nil
		}); err != nil {
			return err
		}
		if p.ids[p.identity[name]] {
			return errors.New("the two workers published the same Nebraska identity")
		}
		p.ids[p.identity[name]] = true
	}
	for _, w := range p.workers {
		name := w.node("local")
		// The local Flex controller serves Machine goals through a ConfigMap.
		// Project the corresponding inventory independently, as AKS-RP does.
		version, err := p.kubectl("get", "node", name, "-o", "jsonpath={.status.nodeInfo.kubeletVersion}")
		if err != nil {
			return err
		}
		goal, err := p.kubectl("-n", "kube-system", "get", "cm/aks-flex-machines", "-o", `jsonpath={.data.`+name+`\.json}`)
		if err != nil {
			return err
		}
		if gjson.Get(goal, "id").String() != p.localClusterID()+"/agentPools/"+pool+"/machines/"+name {
			return errors.New("published Machine goal does not match worker")
		}
		machine := map[string]any{
			"apiVersion": "unbounded-cloud.io/v1alpha3", "kind": "Machine",
			"metadata": map[string]any{"name": name,
				"labels":      map[string]string{"kubernetes.azure.com/aks-flex-node": "true", "kubernetes.azure.com/aks-agent-pool": pool, "unbounded-cloud.io/site": "flex-site"},
				"annotations": map[string]string{"kubernetes.azure.com/managed-by": "aks-flex-node-controller", "kubernetes.azure.com/aks-machine-resource-id": gjson.Get(goal, "id").String(), "kubernetes.azure.com/aks-machine-settings-version": gjson.Get(goal, "properties.eTag").String()},
			},
			"spec": map[string]any{"kubernetes": map[string]string{"version": version}},
		}
		data, err := json.Marshal(machine)
		if err != nil {
			return err
		}
		if _, err = p.kubeInput(string(data), "create", "-f", "-"); err != nil {
			return err
		}
		if _, err = p.kubectl("label", "machine", name, pivotPrefix+"policy=flex"); err != nil {
			return err
		}
	}
	return nil
}

func (p *pivotRun) checkControllerTLS() error {
	probe := `apiVersion: v1
kind: Pod
metadata: {name: flex-omaha-probe, namespace: unbounded-system}
spec:
  automountServiceAccountToken: false
  restartPolicy: Never
  nodeName: ` + p.name() + `-control-plane
  containers:
  - name: probe
    image: docker.io/curlimages/curl:8.17.0@sha256:43ebaa53d3806db6b1ce4353b6b26ae638ec1c167ee351524b05690f988bb20d
    args: ["--fail", "--head", "--max-time", "20", "--cacert", "/trust/ca.crt", "` + p.server.url + `/target.cosi"]
    volumeMounts: [{name: trust, mountPath: /trust, readOnly: true}]
  volumes:
  - name: trust
    configMap: {name: flex-ca}`
	if _, err := p.kubeInput(probe, "create", "-f", "-"); err != nil {
		return err
	}
	if _, err := p.kubectl("-n", pivotNS, "wait", "--for=jsonpath={.status.phase}=Succeeded", "pod/flex-omaha-probe", "--timeout=150s"); err != nil {
		return fmt.Errorf("verify HTTPS from the controller network; inspect flex-omaha-probe: %w", err)
	}
	return nil
}

func (p *pivotRun) checkAdmission() error {
	// The authorized request must be accepted and a different application
	// denied under exactly the service account the controller will use.
	return p.wait(time.Minute, func() error {
		for _, check := range []struct {
			app       string
			as        string
			rejection string
		}{
			{p.backend.app, "controller", ""}, {"other", "controller", "Centerpivot source rejected by admission"},
			{p.backend.app, "admin", "another writer rejected by admission"}, {p.backend.app, "worker", "another writer rejected by admission"},
		} {
			request := fmt.Sprintf(`{"server":"%s/v1/update","appId":"%s"}`, p.server.url, check.app)
			args := []string{"annotate", "node", p.node("local"), requestKey + "=" + request, "--dry-run=server"}
			switch check.as {
			case "controller":
				args = append(args, "--as=system:serviceaccount:"+pivotNS+":centerpivot")
			case "worker":
				args = append(args, "--as=system:node:"+p.node("local"), "--as-group=system:nodes", "--as-group=system:authenticated")
			}
			_, err := p.kubectl(args...)
			if check.rejection == "" && err != nil {
				return err
			}
			if check.rejection != "" && (err == nil || !strings.Contains(err.Error(), check.rejection)) {
				return fmt.Errorf("expected %s", check.rejection)
			}
		}
		return nil
	})
}
