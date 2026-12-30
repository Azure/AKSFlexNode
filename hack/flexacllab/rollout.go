package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/tidwall/gjson"
	"k8s.io/apimachinery/pkg/util/wait"
)

const pivotWorkload = `apiVersion: apps/v1
kind: Deployment
metadata: {name: flex-rollout, namespace: default}
spec:
  replicas: 2
  selector: {matchLabels: {app: flex-rollout}}
  template:
    metadata: {labels: {app: flex-rollout}}
    spec:
      terminationGracePeriodSeconds: 1
      nodeSelector: {flexacllab.azure.com/worker: "true"}
      topologySpreadConstraints:
      - maxSkew: 1
        topologyKey: kubernetes.io/hostname
        whenUnsatisfiable: DoNotSchedule
        nodeTaintsPolicy: Honor
        nodeAffinityPolicy: Honor
        labelSelector: {matchLabels: {app: flex-rollout}}
      containers:
      - name: probe
        image: mcr.microsoft.com/azurelinux/busybox:1.36
        command: [sh, -c, 'echo ready; sleep 14400']
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata: {name: flex-rollout, namespace: default}
spec:
  minAvailable: 1
  selector: {matchLabels: {app: flex-rollout}}`

func (p *pivotRun) workload() error {
	if _, err := p.apply(pivotWorkload); err != nil {
		return err
	}
	if _, err := p.kubectl("rollout", "status", "deployment/flex-rollout", "--timeout=5m"); err != nil {
		return err
	}
	raw, err := p.kubectl("get", "pods", "-l", "app=flex-rollout", "-ojson")
	if err != nil {
		return err
	}
	hosts := map[string]bool{}
	for _, pod := range gjson.Get(raw, "items").Array() {
		if !pod.Get("metadata.deletionTimestamp").Exists() && pod.Get(`status.conditions.#(type=="Ready").status`).String() == "True" {
			hosts[pod.Get("spec.nodeName").String()] = true
		}
	}
	for name := range p.before {
		if !hosts[name] {
			return fmt.Errorf("missing initial workload on %s", name)
		}
	}
	return nil
}

type pivotProgress struct {
	phase     string
	stage     updateRequest
	finalize  updateRequest
	tainted   bool
	requested bool
	committed bool
}

// A Machine and its Node change independently. Count concurrency from one
// Machine list, and correlate the requests and commit on each Node by ID.
func (s *pivotProgress) observe(node gjson.Result, uid, target, server, app string) error {
	if node.Get("metadata.uid").String() != uid {
		return errors.New("worker Node replaced during rollout")
	}
	annotations := node.Get("metadata.annotations").Map()
	// Centerpivot removes the taint on entering Recovering, but can retain
	// the finalize request until displaced workloads have recovered. Only
	// accept this after observing a tainted finalize and its matching commit.
	if s.finalize.ID != "" && s.finalize.status(annotations["acl.azure.com/update-commit-status"].String(), "commit") == "Success" {
		s.committed = true
	}
	s.tainted = false
	s.requested = annotations[requestKey].Exists()
	for _, t := range node.Get("spec.taints").Array() {
		if t.Get("key").String() == pivotPrefix+"updating" && t.Get("effect").String() == "NoSchedule" {
			s.tainted = true
		}
	}
	if raw, ok := annotations[requestKey]; ok {
		var req updateRequest
		if json.Unmarshal([]byte(raw.String()), &req) != nil || req.Schema != "1.0" || !uuid.MatchString(req.Update) || !uuid.MatchString(req.ID) || req.Version != target || req.Server != server || req.App != app || req.Track != "pin-"+target {
			return errors.New("unexpected Centerpivot update request")
		}
		switch req.Operation {
		case "stage":
			if s.stage.ID != "" && s.stage != req {
				return errors.New("stage request changed unexpectedly")
			}
			s.stage = req
		case "finalize":
			if (!s.tainted && !s.committed) || s.stage.Update != req.Update || s.stage.ID == req.ID || s.finalize.ID != "" && s.finalize != req {
				return errors.New("finalize without prior stage, a new operation ID and a drain taint")
			}
			s.finalize = req
		default:
			return errors.New("unexpected update operation")
		}
	}
	return nil
}

func (p *pivotRun) roll() (result error) {
	states := map[string]*pivotProgress{}
	for name := range p.before {
		states[name] = &pivotProgress{}
	}
	if err := p.setBudget(1); err != nil {
		return err
	}
	var first string
	var pausedAt time.Time
	resumed := false
	// Pause new grants on any exit. Do not erase outstanding state or
	// remove protections while an earlier operation is still active.
	defer func() {
		cleanup := *p
		worker := *p.lab
		cleanup.lab = &worker
		ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), time.Minute)
		defer cancel()
		cleanup.ctx = ctx
		result = errors.Join(result, cleanup.setBudget(0))
	}()
	return wait.PollUntilContextTimeout(p.ctx, 2*time.Second, 150*time.Minute, true, func(ctx context.Context) (bool, error) {
		probe := *p.lab
		probe.ctx = ctx
		raw, err := probe.kubectl("get", "machines.unbounded-cloud.io,nodes,deployments", "-ojson", "--request-timeout=10s")
		if err != nil {
			return false, err
		}
		active, done, nodes, machines := 0, 0, 0, 0
		disruptive := 0
		available := int64(0)
		for _, obj := range gjson.Get(raw, "items").Array() {
			name := obj.Get("metadata.name").String()
			if obj.Get("kind").String() == "Deployment" && name == "flex-rollout" {
				available = obj.Get("status.availableReplicas").Int()
				continue
			}
			s := states[name]
			if s == nil {
				continue
			}
			switch obj.Get("kind").String() {
			case "Machine":
				machines++
				state := obj.Get("metadata.annotations").Map()[pivotPrefix+"state"].String()
				phase := gjson.Get(state, "phase").String()
				if phase != s.phase {
					p.row(name, phase)
					s.phase = phase
				}
				if first != "" && !resumed && name != first && phase != "" && phase != "Idle" {
					return false, errors.New("another worker started during the graceful pause")
				}
				switch phase {
				case "Held":
					return false, fmt.Errorf("rollout held on %s; inspect the Machine state", name)
				case "", "Idle":
					if s.committed && phase == "Idle" && !gjson.Get(state, "grant").Exists() && !gjson.Get(state, "endGrant").Exists() && !gjson.Get(state, "confirm").Exists() && !gjson.Get(state, "keepSlot").Bool() && len(gjson.Get(state, "workloads").Array()) == 0 && !obj.Get(`metadata.finalizers.#(=="centerpivot.unbounded-cloud.io/grant")`).Exists() {
						done++
					}
				default:
					active++
				}
			case "Node":
				nodes++
				if err = s.observe(obj, p.before[name].uid, p.targetVersion, p.server.url+"/v1/update", p.backend.app); err != nil {
					return false, fmt.Errorf("%s: %w", name, err)
				}
				if s.tainted || s.requested {
					disruptive++
				}
			}
		}
		if available < 1 {
			return false, errors.New("workload lost availability during rollout")
		}
		if nodes != 2 || machines != 2 || active > 1 || disruptive > 1 {
			return false, fmt.Errorf("rollout inventory or budget violated: %d Nodes, %d Machines, %d active, %d tainted or requested", nodes, machines, active, disruptive)
		}
		// Pause after the controller has made the first durable stage request.
		// It must finish this worker, then leave the other eligible worker
		// untouched for longer than a full policy check interval.
		if first == "" {
			for name, s := range states {
				if s.stage.ID != "" {
					first = name
					if err = p.setBudget(0); err != nil {
						return false, err
					}
					p.row("Policy paused", name+" may finish")
					break
				}
			}
		} else if !resumed && done == 1 && disruptive == 0 && states[first].committed {
			if pausedAt.IsZero() {
				pausedAt = time.Now()
			}
			if time.Since(pausedAt) > 150*time.Second {
				if err = p.setBudget(1); err != nil {
					return false, err
				}
				resumed = true
				p.row("Policy resumed", "One available slot")
			}
		}
		return resumed && done == 2 && available == 2 && disruptive == 0, nil
	})
}

func (p *pivotRun) verify() error {
	if !p.server.downloaded.Load() {
		return errors.New("no COSI download observed")
	}
	for _, w := range p.workers {
		name := w.node("local")
		before := p.before[name]
		if err := w.ready("local"); err != nil {
			return err
		}
		after, err := w.bootIdentity()
		if err != nil {
			return err
		}
		if before.uid != after.uid || before.slot != after.slot || before.boot == after.boot || after.hash != p.server.image.usrHash || after.version != p.targetVersion {
			return fmt.Errorf("boot or worker continuity failed on %s", name)
		}
		if _, err = w.tridentVolume("provisioned"); err != nil {
			return err
		}
		if err = w.checkTrident(); err != nil {
			return err
		}
		raw, err := p.kubectl("get", "node", name, "-ojson")
		if err != nil {
			return err
		}
		ann := gjson.Get(raw, "metadata.annotations").Map()
		info := ann[pivotPrefix+"agent-info"].String()
		if ann[requestKey].Exists() || gjson.Get(raw, "spec.unschedulable").Bool() || gjson.Get(info, "currentVersion").String() != p.targetVersion || p.identity[name] != gjson.Get(info, "machineId").String() {
			return fmt.Errorf("stale request, cordon or identity on %s", name)
		}
		for _, key := range []string{pivotPrefix + "do-not-disrupt", pivotPrefix + "scale-down-disabled", "karpenter.sh/do-not-disrupt", "cluster-autoscaler.kubernetes.io/scale-down-disabled"} {
			if ann[key].Exists() {
				return fmt.Errorf("%s still has %s", name, key)
			}
		}
		for _, t := range gjson.Get(raw, "spec.taints").Array() {
			if t.Get("key").String() == pivotPrefix+"updating" {
				return fmt.Errorf("%s still tainted", name)
			}
		}
		if err = w.smoke("local"); err != nil {
			return err
		}
	}
	return p.backend.verify(p.ctx, p.ids, p.targetVersion)
}
