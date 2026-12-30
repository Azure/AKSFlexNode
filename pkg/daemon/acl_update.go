package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilexec"
	"github.com/Azure/unbounded/api/machina/v1alpha3"
	"github.com/Azure/unbounded/pkg/agent/aclupdate"
	"github.com/Azure/unbounded/pkg/agent/daemon"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/isolation/nspawn"
)

const (
	// The host protocol stays fixed across changes of orchestrator. Only the
	// cluster-side writer owns enrollment, image selection and draining.
	aclPrefix    = "acl.azure.com"
	aclWaitLimit = aclupdate.StageTimeout + aclupdate.FinalizeTimeout + 5*time.Minute
	aclRetry     = 30 * time.Second
	aclWaiting   = "WaitingForACLUpdate"
)

func aclConfig(enabled bool) aclupdate.Config {
	return aclupdate.Config{
		Enabled:          enabled,
		AnnotationPrefix: aclPrefix,
		ConfigDir:        config.ConfigDir + "/trident-acl-agent",
		DropInName:       "zz-aks-flex-node.conf",
	}
}

func aclEligible(cfg *config.Config) bool {
	return cfg.Agent.EnableACLUpdates && cfg.Bootstrap.Isolation == isolation.ModeNSpawn &&
		cfg.IsBootstrapTokenConfigured() && cfg.Azure.BootstrapToken.Token != "" && cfg.Node.Kubelet.KubeconfigData == ""
}

// Read the CA actually installed in this slot: repave may have refreshed it
// without rewriting the bootstrap configuration. Never read the private key.
func aclGoal(cfg *config.Config, root isolation.NodeRoot) (*goalstates.NodeStart, error) {
	gs := &goalstates.NodeStart{MachineName: root.Slot(), MachineDir: root.Path("/"), NodeName: cfg.Agent.NodeName}
	dir, err := os.OpenRoot(gs.MachineDir)
	if err != nil {
		return nil, fmt.Errorf("open active worker root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	ca, err := dir.ReadFile(strings.TrimPrefix(goalstates.KubeletAPIServerCACertPath, "/"))
	if err != nil {
		return nil, fmt.Errorf("read active worker CA: %w", err)
	}
	if len(ca) == 0 || cfg.APIServerURL() == "" {
		return nil, fmt.Errorf("missing cluster endpoint or worker CA")
	}
	if _, err = dir.Lstat("var/lib/kubelet/pki/kubelet-client-current.pem"); err != nil {
		return nil, fmt.Errorf("waiting for kubelet client certificate: %w", err)
	}
	gs.Kubelet.CACertData = ca
	gs.Kubelet.APIServer = cfg.APIServerURL()
	gs.Kubelet.BootstrapToken = cfg.Azure.BootstrapToken.Token
	return gs, nil
}

// Run under the existing lifecycle lock after startup/upgrade judgment. A
// failed optional service must not fail a join or trigger agent rollback.
type aclHost struct {
	cfg      *config.Config
	log      *slog.Logger
	apply    func(context.Context, *slog.Logger, *goalstates.NodeStart, aclupdate.Config) error
	root     func(string) isolation.NodeRoot
	lastSlot string
	next     time.Time
}

func newACLHost(cfg *config.Config, log *slog.Logger) *aclHost {
	isACL := goalstates.HostIsAzureContainerLinux()
	if cfg.Agent.EnableACLUpdates && (!isACL || !aclEligible(cfg)) {
		log.Warn("ACL updates require an Azure Container Linux host and an nspawn worker using kubelet TLS bootstrap")
	}
	if !isACL {
		return nil
	}
	return &aclHost{cfg: cfg, log: log, apply: applyACLConfig, root: func(slot string) isolation.NodeRoot { return nspawn.Root(slot) }}
}

func applyACLConfig(ctx context.Context, log *slog.Logger, gs *goalstates.NodeStart, cfg aclupdate.Config) error {
	if err := aclupdate.Reconcile(ctx, log, gs, cfg); err != nil || !cfg.Enabled {
		return err
	}
	// The shared reconciler also returns nil when unit discovery fails. An
	// unmanaged host has no binding to protect; otherwise verify the live
	// mount rather than trusting a drop-in written before a failed restart.
	if _, err := os.Lstat(goalstates.SystemdSystemDir + "/trident-acl-agent.service.d/" + cfg.DropInName); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	out, err := utilexec.OutputCmd(ctx, log, "systemctl", "show", "--property", "MainPID", "--value", "trident-acl-agent.service")
	if err != nil {
		return fmt.Errorf("get Trident PID: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || pid < 0 || pid == 1 {
		return fmt.Errorf("no active Trident process")
	}
	const pki = "/var/lib/kubelet/pki"
	if pid == 0 {
		// No process holds the old mount. Confirm the next start cannot
		// bind it either, even if unit discovery skipped configuration.
		data, err := os.ReadFile(goalstates.SystemdSystemDir + "/trident-acl-agent.service.d/" + cfg.DropInName)
		if err != nil || !strings.Contains(string(data), "\nBindReadOnlyPaths="+gs.Root().Path(pki)+":"+pki+"\n") {
			return fmt.Errorf("cannot confirm Trident's next PKI binding")
		}
		return nil
	}
	dir, err := os.Stat(gs.Root().Path(pki))
	if err != nil {
		return fmt.Errorf("stat worker PKI: %w", err)
	}
	mounted, err := os.Stat(fmt.Sprintf("/proc/%d/root%s", pid, pki))
	if err != nil {
		return fmt.Errorf("stat Trident PKI: %w", err)
	}
	if !os.SameFile(dir, mounted) {
		return fmt.Errorf("unexpected Trident binding: active worker PKI not mounted")
	}
	return nil
}

func (h *aclHost) reconcile(ctx context.Context, state *State, node *corev1.Node) bool {
	if h == nil || state == nil || !validActiveMachine(state.ActiveMachine) {
		return false
	}
	slot := state.ActiveMachine
	if slot == h.lastSlot && time.Now().Before(h.next) {
		return false
	}
	enabled := aclEligible(h.cfg) && (state.Isolation == "" || state.Isolation == isolation.ModeNSpawn)
	// An unanswered request on the replacement Node must not deadlock the
	// repair of the very credentials needed to process it.
	if !state.ACLHandoffPending && node != nil && aclBusy(node.Annotations) {
		return false
	}
	h.lastSlot = slot
	h.next = time.Now().Add(aclRetry)
	var gs *goalstates.NodeStart
	if enabled {
		var err error
		gs, err = aclGoal(h.cfg, h.root(slot))
		if err != nil {
			h.log.Warn("Cannot prepare Trident configuration", "error", err)
			return false
		}
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := h.apply(ctx, h.log, gs, aclConfig(enabled)); err != nil {
		h.log.Error("Failed to reconcile trident-acl-agent; will retry", "error", err)
		return false
	}
	h.next = time.Now().Add(time.Minute)
	return true
}

// Decode only correlation and phase fields. Request URLs and status messages
// can contain credentials and must never appear in errors or logs.
type aclStep struct {
	Schema    string `json:"schemaVersion"`
	Update    string `json:"nodeUpdateId"`
	ID        string `json:"operationId"`
	Operation string `json:"operation"`
	Code      string `json:"code"`
}

// The request contract is 1.0. Statuses can gain fields within major version 1.
var aclStatusVersion = regexp.MustCompile(`^1\.[0-9]+$`)

func (request aclStep) terminal(raw, operation string) (string, bool) {
	var status aclStep
	if json.Unmarshal([]byte(raw), &status) != nil || !aclStatusVersion.MatchString(status.Schema) || status.ID != request.ID || status.Update != request.Update || status.Operation != operation {
		return "", false
	}
	switch status.Code {
	case "Success", "AlreadyAtTarget", "NotStaged", "OperationFailed", "TargetBootFailed", "AgentInternalError", "InvalidRequest":
		return status.Code, true
	default:
		return "", false
	}
}

func aclBusy(annotations map[string]string) bool {
	raw, ok := annotations[aclPrefix+"/update-request"]
	if !ok {
		return false
	}
	var req aclStep
	if json.Unmarshal([]byte(raw), &req) != nil || req.Schema != "1.0" || req.ID == "" || req.Update == "" {
		return true
	}
	// A reboot can race publication of the finalize status. A matching
	// terminal commit is authoritative even when that first status is stale.
	if req.Operation == "finalize" || req.Operation == "rollback" {
		if _, done := req.terminal(annotations[aclPrefix+"/update-commit-status"], "commit"); done {
			return false
		}
	}
	code, done := req.terminal(annotations[aclPrefix+"/update-status"], req.Operation)
	if !done {
		return true
	}
	switch req.Operation {
	case "stage":
		return false
	case "finalize", "rollback":
		// Success arms a reboot; only the matching commit finishes the step.
		return code == "Success"
	default:
		return true
	}
}

// The SDK has already filtered held, foreign and completed operations. Keep
// waiting operations Pending so the SDK re-enqueues them after a daemon restart.
func guardACLUpdate(opts machineOperationReconcilerOptions, run daemon.MachineOperationHandler[int64]) daemon.MachineOperationHandler[int64] {
	return func(ctx context.Context, store daemon.MachineOperationStore[int64], op daemon.MachineOperation) (ctrl.Result, error) {
		var node corev1.Node
		if err := opts.Reader.Get(ctx, client.ObjectKey{Name: opts.NodeName}, &node); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("check ACL maintenance: %w", err)
		}
		var current v1alpha3.MachineOperation
		if err := opts.Reader.Get(ctx, client.ObjectKey{Name: op.Name}, &current); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if current.Status.IsTerminal() || current.IsHeld() || current.Spec.MachineRef != opts.AKSMachineName || current.Spec.OperationKind != op.Kind {
			return ctrl.Result{}, nil
		}
		const message = "waiting for the active Azure Container Linux update to finish"
		waiting := meta.FindStatusCondition(current.Status.Conditions, "Completed")
		if !aclBusy(node.Annotations) {
			// The handler can itself requeue while still Pending. A subsequent
			// OS update must not inherit this wait's deadline.
			if waiting != nil && waiting.Reason == aclWaiting {
				meta.RemoveStatusCondition(&current.Status.Conditions, "Completed")
				if current.Status.Message == message {
					current.Status.Message = ""
				}
				if err := opts.Client.Status().Update(ctx, &current); err != nil {
					return ctrl.Result{}, fmt.Errorf("clear ACL maintenance wait: %w", err)
				}
			}
			return run(ctx, store, op)
		}
		if current.Status.Phase == v1alpha3.OperationPhaseInProgress {
			return ctrl.Result{}, nil
		}
		if waiting == nil || waiting.Reason != aclWaiting {
			meta.RemoveStatusCondition(&current.Status.Conditions, "Completed")
			meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: "Completed", Status: metav1.ConditionFalse, Reason: aclWaiting, Message: message, ObservedGeneration: current.Generation})
			current.Status.Message = message
			if err := opts.Client.Status().Update(ctx, &current); err != nil {
				return ctrl.Result{}, fmt.Errorf("record ACL maintenance wait: %w", err)
			}
		} else if time.Since(waiting.LastTransitionTime.Time) >= aclWaitLimit {
			return ctrl.Result{}, store.Finish(ctx, op, daemon.MachineOperationResult[int64]{Phase: v1alpha3.OperationPhaseFailed, Reason: "ACLUpdateInProgress", Message: "timed out waiting for Azure Container Linux maintenance; retry after the OS update completes"})
		}
		return ctrl.Result{RequeueAfter: aclRetry}, nil
	}
}
