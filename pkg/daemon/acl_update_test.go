package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/Azure/AKSFlexNode/pkg/aksmachine"
	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/api/machina/v1alpha3"
	"github.com/Azure/unbounded/pkg/agent/aclupdate"
	"github.com/Azure/unbounded/pkg/agent/daemon"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/isolation/nspawn"
)

func aclTestConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Agent.EnableACLUpdates = true
	cfg.Agent.NodeName = "node1"
	cfg.Bootstrap.Isolation = isolation.ModeNSpawn
	cfg.Azure.BootstrapToken = &config.BootstrapTokenConfig{Token: "test"}
	cfg.Node.Kubelet.ClusterFQDN = "api.example.org:6443"
	return cfg
}

func TestACLParticipation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		change  func(*config.Config)
		enabled bool
	}{
		{"enabled", func(*config.Config) {}, true},
		{"default off", func(c *config.Config) { c.Agent = config.AgentConfig{} }, false},
		{"native isolation", func(c *config.Config) { c.Bootstrap.Isolation = isolation.ModeNone }, false},
		{"OCI worker", func(c *config.Config) { c.Bootstrap.Isolation = isolation.ModeContainer }, false},
		{"exec credential", func(c *config.Config) {
			c.Azure.BootstrapToken = nil
			c.Azure.ManagedIdentity = &config.ManagedIdentityConfig{}
		}, false},
		{"paired kubeconfigs", func(c *config.Config) {
			c.Node.Kubelet.KubeconfigData = "embedded"
			c.Agent.KubeconfigData = "embedded"
		}, false},
		{"Arc with TLS bootstrap", func(c *config.Config) { c.Azure.Arc = &config.ArcConfig{Enabled: true} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := aclTestConfig()
			tc.change(c)
			if aclEligible(c) != tc.enabled {
				t.Fatal("unexpected ACL enrollment")
			}
		})
	}
}

func TestACLHostConvergence(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	h := &aclHost{cfg: aclTestConfig(), log: discardLogger(), root: func(slot string) isolation.NodeRoot { return nspawn.RootAt(slot, filepath.Join(base, slot)) }}
	var calls []string
	h.apply = func(_ context.Context, _ *slog.Logger, gs *goalstates.NodeStart, c aclupdate.Config) error {
		if c.AnnotationPrefix != "acl.azure.com" || c.ConfigDir != "/etc/aks-flex-node/trident-acl-agent" || c.DropInName != "zz-aks-flex-node.conf" {
			t.Fatal("wrong host contract")
		}
		if !c.Enabled {
			calls = append(calls, "disable")
			return nil
		}
		if gs.Kubelet.APIServer != "https://api.example.org:6443" || string(gs.Kubelet.CACertData) != gs.MachineName || gs.Root().Path("/") != filepath.Join(base, gs.MachineName) {
			t.Fatal("incorrect worker binding")
		}
		calls = append(calls, gs.MachineName)
		if len(calls) == 1 {
			return errors.New("transient reload failure")
		}
		return nil
	}
	for _, slot := range []string{"kube1", "kube2"} {
		root := h.root(slot)
		for _, path := range []string{goalstates.KubeletAPIServerCACertPath, "var/lib/kubelet/pki/kubelet-client-current.pem"} {
			if err := os.MkdirAll(filepath.Dir(root.Path(path)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(root.Path(path), []byte(slot), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	state := &State{ActiveMachine: "kube1", Isolation: isolation.ModeNSpawn}
	node := &corev1.Node{}
	node.Annotations = map[string]string{aclPrefix + "/update-request": "pending"}
	h.reconcile(t.Context(), state, node)
	node.Annotations = nil
	h.reconcile(t.Context(), state, node)
	h.reconcile(t.Context(), state, node)
	h.next = time.Time{}
	h.reconcile(t.Context(), state, node)
	state.ActiveMachine = "kube2"
	h.reconcile(t.Context(), state, nil)
	h.cfg.Agent.EnableACLUpdates = false
	h.next = time.Time{}
	h.reconcile(t.Context(), state, node)
	if !slices.Equal(calls, []string{"kube1", "kube1", "kube2", "disable"}) {
		t.Fatalf("calls: %v", calls)
	}
}

func TestACLRepaveRecovery(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"repair with unanswered request", "block slot reuse", "confirmed deletion"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			base := t.TempDir()
			store, err := newFileStateStore(filepath.Join(base, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err = store.Save(ctx, &State{ActiveMachine: "kube1", Isolation: isolation.ModeNSpawn, AppliedSettingsVersion: "41"}); err != nil {
				t.Fatal(err)
			}
			root := func(slot string) isolation.NodeRoot { return nspawn.RootAt(slot, filepath.Join(base, slot)) }
			for _, name := range []string{goalstates.KubeletAPIServerCACertPath, "var/lib/kubelet/pki/kubelet-client-current.pem"} {
				path := root("kube2").Path(name)
				if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var events []string
			runtime := &recordingRuntime{events: &events}
			machines := &fakeMachineClient{machine: &aksmachine.Machine{Goal: aksmachine.GoalState{KubernetesVersion: "1.34.0", SettingsVersion: "42"}}}
			fail := true
			newReconciler := func() *repaveReconciler {
				r := newTestRepaveReconciler(t, machines, fakeClient(), &runtime.fakeWorkerRuntime)
				r.cfg = aclTestConfig()
				r.state = store
				r.runtime = runtime
				r.acl = &aclHost{cfg: r.cfg, log: r.log, root: root, apply: func(_ context.Context, _ *slog.Logger, gs *goalstates.NodeStart, _ aclupdate.Config) error {
					if gs.MachineName != "kube2" {
						t.Fatal("wrong slot")
					}
					events = append(events, "rebind")
					if fail {
						return errors.New("systemd unavailable")
					}
					return nil
				}}
				return r
			}
			r := newReconciler()
			result, err := r.ReconcileRepave(ctx, repaveByNode)
			if err != nil || result.RequeueAfter != 0 || machines.status.ProvisioningState != aksmachine.ProvisioningStateSucceeded || !slices.Equal(events, []string{"stop", "network", "start", "rebind"}) {
				t.Fatalf("first pass: %v %v %v", events, result, err)
			}
			select {
			case retry := <-r.machineEvents:
				if retry.Object != repaveByACL {
					t.Fatal("expected a local retry")
				}
				r.machines = nil // No ARM read or status patch during a local retry.
				result, err = r.ReconcileRepave(ctx, retry.Object)
				if err != nil || result.RequeueAfter != aclRetry {
					t.Fatalf("retry: %+v %v", result, err)
				}
			default:
				t.Fatal("no retry queued")
			}
			state, err := store.Load(ctx)
			if err != nil || !state.ACLHandoffPending || state.ActiveMachine != "kube2" {
				t.Fatalf("missing durable handoff: %v", err)
			}
			// Reconstruct the daemon using only the saved worker state.
			r = newReconciler()
			events = nil
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{aclPrefix + "/update-request": "{}"}}}
			switch action {
			case "confirmed deletion":
				node.Spec.Taints = []corev1.Taint{deletionTaint()}
				machines.notFound = true
				r.client = fakeClient(node)
				if err = r.reconcileOnce(ctx); err != nil || !runtime.reset || !runtime.stopped || len(events) != 0 {
					t.Fatalf("deletion blocked: %v %v", events, err)
				}
			case "block slot reuse":
				machines.machine.Goal.SettingsVersion = "43"
				if err = r.reconcileOnce(ctx); err != nil || machines.status.ProvisioningState != aksmachine.ProvisioningStateReconciling || !slices.Equal(events, []string{"rebind"}) {
					t.Fatalf("stopped slot reused: %v %v", events, err)
				}
			case "repair with unanswered request":
				fail = false
				r.client = fakeClient(node)
				for range 2 {
					if err = r.reconcileOnce(ctx); err != nil {
						t.Fatal(err)
					}
				}
				state, err = store.Load(ctx)
				if err != nil || state.ACLHandoffPending || !slices.Equal(events, []string{"rebind", "retire"}) {
					t.Fatalf("recovery: %v %v", events, err)
				}
			}
		})
	}
}

func TestACLMaintenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, operation, code, commit string
		busy                          bool
	}{
		{"no request", "", "", "", false}, {"no reply", "stage", "", "", true}, {"staging", "stage", "InProgress", "", true},
		{"stage complete", "stage", "Success", "", false}, {"failed stage", "stage", "OperationFailed", "", false},
		{"awaiting commit", "finalize", "Success", "", true}, {"rollback boot", "rollback", "Success", "InProgress", true},
		{"no reboot", "finalize", "AlreadyAtTarget", "", false}, {"rejected", "finalize", "NotStaged", "", false},
		{"committed", "finalize", "Success", "Success", false}, {"failed boot", "finalize", "Success", "TargetBootFailed", false},
		{"commit arrived first", "rollback", "", "Success", false}, {"unknown code", "stage", "unknown", "", true},
		{"malformed", "bad", "", "", true}, {"stale commit", "finalize", "Success", "stale", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := map[string]string{}
			write := func(key, op, code string) {
				s := aclStep{Schema: "1.0", ID: "step", Update: "update", Operation: op, Code: code}
				if code == "stale" {
					s.ID = "older"
					s.Code = "Success"
				}
				data, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				a[aclPrefix+"/"+key] = string(data)
			}
			if tc.operation != "" {
				write("update-request", tc.operation, "")
			}
			if tc.operation == "bad" {
				a[aclPrefix+"/update-request"] = "{"
			}
			if tc.code != "" {
				write("update-status", tc.operation, tc.code)
			}
			if tc.commit != "" {
				write("update-commit-status", "commit", tc.commit)
			}
			if got := aclBusy(a); got != tc.busy {
				t.Fatalf("busy=%t", got)
			}
		})
	}
}

func TestACLDefersMachineOperation(t *testing.T) {
	t.Parallel()
	for _, expire := range []bool{false, true} {
		name := "resumes"
		if expire {
			name = "expires"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{aclPrefix + "/update-request": `{"schemaVersion":"1.0","nodeUpdateId":"one","operationId":"two","operation":"stage"}`}}}
			obj := softOperation("reboot")
			obj.Status.Phase = v1alpha3.OperationPhasePending
			c := softClient(node, obj)
			opts := machineOperationReconcilerOptions{NodeName: node.Name, AKSMachineName: obj.Spec.MachineRef, Client: c, Reader: c}
			store := &fakeMachineOperationStore{}
			op := daemon.MachineOperation{Name: obj.Name, Kind: obj.Spec.OperationKind}
			runs := 0
			run := func(context.Context, daemon.MachineOperationStore[int64], daemon.MachineOperation) (ctrl.Result, error) {
				runs++
				return ctrl.Result{}, nil
			}
			for range 2 {
				res, err := guardACLUpdate(opts, run)(t.Context(), store, op)
				if err != nil || res.RequeueAfter == 0 || runs != 0 {
					t.Fatalf("expected deferred operation: %v %v", res, err)
				}
			}
			current := getSoftOperation(t, c, obj.Name)
			condition := meta.FindStatusCondition(current.Status.Conditions, "Completed")
			if current.Status.Phase != v1alpha3.OperationPhasePending || condition == nil || condition.Reason != aclWaiting {
				t.Fatal("missing persisted wait")
			}
			if expire {
				condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-aclWaitLimit - time.Second))
				if err := c.Status().Update(t.Context(), current); err != nil {
					t.Fatal(err)
				}
			} else {
				node.Annotations = nil
				if err := c.Update(t.Context(), node); err != nil {
					t.Fatal(err)
				}
			}
			_, err := guardACLUpdate(opts, run)(t.Context(), store, op)
			if err != nil {
				t.Fatal(err)
			}
			if expire {
				if runs != 0 || store.result.Reason != "ACLUpdateInProgress" || store.result.Phase != v1alpha3.OperationPhaseFailed {
					t.Fatal("timed out operation did not fail closed")
				}
			} else {
				if runs != 1 {
					t.Fatal("did not resume")
				}
				latest := getSoftOperation(t, c, obj.Name)
				if meta.FindStatusCondition(latest.Status.Conditions, "Completed") != nil || latest.Status.Message != "" {
					t.Fatal("resumed operation kept an old ACL wait")
				}
			}
		})
	}
}

func TestACLConfirmedDeletion(t *testing.T) {
	t.Parallel()
	const finalize = `{"schemaVersion":"1.0","nodeUpdateId":"one","operationId":"two","operation":"finalize"}`
	for _, tc := range []struct {
		name, request               string
		tainted, missing, wantReset bool
	}{
		{"awaiting commit", finalize, true, true, true},
		{"unparseable request", "{", true, true, true},
		{"taint alone", finalize, true, false, false},
		{"missing Machine alone", finalize, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Annotations: map[string]string{
				aclPrefix + "/update-request": tc.request,
				aclPrefix + "/update-status":  `{"schemaVersion":"1.0","nodeUpdateId":"one","operationId":"two","operation":"finalize","code":"Success"}`,
			}}}
			if tc.tainted {
				node.Spec.Taints = []corev1.Taint{deletionTaint()}
			}
			worker := &fakeWorkerRuntime{state: &State{ActiveMachine: "kube1"}}
			machines := &fakeMachineClient{notFound: tc.missing, machine: &aksmachine.Machine{Goal: aksmachine.GoalState{KubernetesVersion: "1.36.2", SettingsVersion: "1"}}}
			r := newTestRepaveReconciler(t, machines, fakeClient(node), worker)
			r.cfg = aclTestConfig()
			r.acl = &aclHost{cfg: r.cfg}
			if err := r.reconcileOnce(t.Context()); err != nil || worker.reset != tc.wantReset || worker.stopped != tc.wantReset || (worker.state == nil) != tc.wantReset {
				t.Fatalf("reset=%v stopped=%v err=%v", worker.reset, worker.stopped, err)
			}
		})
	}
}

func TestACLStatusCompatibility(t *testing.T) {
	t.Parallel()
	req := aclStep{ID: "two", Update: "one"}
	for _, tc := range []struct {
		schema   string
		accepted bool
	}{{"1.0", true}, {"1.12", true}, {"1.", false}, {"1.a", false}, {"2.0", false}} {
		t.Run(tc.schema, func(t *testing.T) {
			t.Parallel()
			_, ok := req.terminal(`{"schemaVersion":"`+tc.schema+`","nodeUpdateId":"one","operationId":"two","operation":"stage","code":"Success","extra":true}`, "stage")
			if ok != tc.accepted {
				t.Fatalf("accepted=%v", ok)
			}
		})
	}
}

func TestACLAbsentNodeDoesNotBlockOperation(t *testing.T) {
	t.Parallel()
	obj := softOperation("reboot")
	c := softClient(obj)
	run := false
	guard := guardACLUpdate(machineOperationReconcilerOptions{NodeName: "deleted", AKSMachineName: obj.Spec.MachineRef, Client: c, Reader: c}, func(context.Context, daemon.MachineOperationStore[int64], daemon.MachineOperation) (ctrl.Result, error) {
		run = true
		return ctrl.Result{}, nil
	})
	_, err := guard(t.Context(), &fakeMachineOperationStore{}, daemon.MachineOperation{Name: obj.Name, Kind: obj.Spec.OperationKind})
	if err != nil || !run {
		t.Fatalf("ran=%t, err=%v", run, err)
	}
}
