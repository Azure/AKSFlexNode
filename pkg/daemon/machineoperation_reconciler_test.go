package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentdeployment"
	machinav1alpha3 "github.com/Azure/unbounded/api/machina/v1alpha3"
	"github.com/Azure/unbounded/pkg/agent/agentbinary"
	"github.com/Azure/unbounded/pkg/agent/daemon"
)

func TestHasMachineOperationAPI(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		mapper  meta.RESTMapper
		want    bool
		wantErr bool
	}{
		"present": {
			mapper: machineOperationRESTMapper(),
			want:   true,
		},
		"missing mapping": {
			mapper: meta.NewDefaultRESTMapper([]schema.GroupVersion{}),
		},
		"mapper error": {
			mapper:  errorRESTMapper{err: errors.New("boom")},
			wantErr: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := hasMachineOperationAPI(t.Context(), fake.NewClientBuilder().WithRESTMapper(meta.ToRESTMapperWithContext(tt.mapper)).Build())
			if tt.wantErr {
				if err == nil {
					t.Fatal("hasMachineOperationAPI error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("hasMachineOperationAPI: %v", err)
			}
			if got != tt.want {
				t.Fatalf("hasMachineOperationAPI = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasMachineOperationAPICanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	mapper := contextRESTMapper{RESTMapperWithContext: machineOperationRESTMapper()}
	_, err := hasMachineOperationAPI(ctx, fake.NewClientBuilder().WithRESTMapper(mapper).Build())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("hasMachineOperationAPI error = %v, want context.Canceled", err)
	}
}

type contextRESTMapper struct {
	meta.RESTMapperWithContext
}

func (m contextRESTMapper) RESTMappingWithContext(ctx context.Context, _ schema.GroupKind, _ ...string) (*meta.RESTMapping, error) {
	return nil, ctx.Err()
}

func TestMachineOperationReconcilerDisableModeSkipsDiscovery(t *testing.T) {
	t.Parallel()

	result, err := machineOperationReconciler(t.Context(), machineOperationReconcilerOptions{
		Client: fake.NewClientBuilder().WithRESTMapper(
			meta.ToRESTMapperWithContext(errorRESTMapper{err: errors.New("boom")}),
		).Build(),
		Log:                  slog.Default(),
		MachineOperationMode: machineOperationModeDisable,
		Runtime:              &fakeWorkerRuntime{},
		AgentUpgrade:         &fakeAgentUpgradeExecutor{},
	}, &fakeHostRebooter{})
	if err != nil {
		t.Fatalf("machineOperationReconciler: %v", err)
	}
	if result.reconciler == nil {
		t.Fatal("machineOperationReconciler returned nil")
	}
	if err := result.softReboot.PublishStartup(t.Context()); err != nil {
		t.Fatalf("disabled MachineOperations startup: %v", err)
	}
}

func TestMachineOperationReconcilerAbsentAPISkipsHostReboots(t *testing.T) {
	t.Parallel()

	result, err := machineOperationReconciler(t.Context(), machineOperationReconcilerOptions{
		Client:       fake.NewClientBuilder().WithRESTMapper(meta.NewDefaultRESTMapper(nil)).Build(),
		Log:          discardLogger(),
		Runtime:      &fakeWorkerRuntime{},
		AgentUpgrade: &fakeAgentUpgradeExecutor{},
	}, &fakeHostRebooter{})
	if err != nil {
		t.Fatal(err)
	}
	if err := result.softReboot.PublishStartup(t.Context()); err != nil {
		t.Fatalf("startup without MachineOperation API: %v", err)
	}
}

func TestMachineOperationReconcilerRequiresDependencies(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		opts    machineOperationReconcilerOptions
		wantErr string
	}{
		"missing client": {
			opts: machineOperationReconcilerOptions{
				Log:     slog.Default(),
				Runtime: &fakeWorkerRuntime{},
			},
			wantErr: "kubernetes client is nil",
		},
		"missing operator": {
			opts: machineOperationReconcilerOptions{
				Client:       fake.NewClientBuilder().Build(),
				Log:          slog.Default(),
				AgentUpgrade: &fakeAgentUpgradeExecutor{},
			},
			wantErr: "worker runtime is nil",
		},
		"missing agent upgrade executor": {
			opts: machineOperationReconcilerOptions{
				Client:  fake.NewClientBuilder().Build(),
				Log:     slog.Default(),
				Runtime: &fakeWorkerRuntime{},
			},
			wantErr: "agent upgrade executor is nil",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := machineOperationReconciler(t.Context(), tt.opts, &fakeHostRebooter{})
			if err == nil {
				t.Fatal("machineOperationReconciler error = nil, want error")
			}
			if err.Error() != tt.wantErr {
				t.Fatalf("error = %q, want %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestMachineOperationReconcilerEnabledRequiresNames(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		nodeName       string
		aksMachineName string
		wantErr        string
	}{
		"missing node name": {
			aksMachineName: "machine1",
			wantErr:        "node name is empty",
		},
		"missing AKS machine name": {
			nodeName: "node1",
			wantErr:  "AKS machine name is empty",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := machineOperationReconciler(t.Context(), machineOperationReconcilerOptions{
				Client: fake.NewClientBuilder().WithRESTMapper(
					machineOperationRESTMapper(),
				).Build(),
				Log:            slog.Default(),
				NodeName:       tt.nodeName,
				AKSMachineName: tt.aksMachineName,
				Runtime:        &fakeWorkerRuntime{},
				AgentUpgrade:   &fakeAgentUpgradeExecutor{},
			}, &fakeHostRebooter{})
			if err == nil {
				t.Fatal("machineOperationReconciler error = nil, want error")
			}
			if err.Error() != tt.wantErr {
				t.Fatalf("error = %q, want %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func machineOperationRESTMapper() *meta.DefaultRESTMapper {
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{machinav1alpha3.GroupVersion})
	mapper.Add(schema.GroupVersionKind{
		Group:   machinav1alpha3.GroupVersion.Group,
		Version: machinav1alpha3.GroupVersion.Version,
		Kind:    "MachineOperation",
	}, meta.RESTScopeRoot)
	return mapper
}

type errorRESTMapper struct {
	err error
}

func (m errorRESTMapper) KindFor(schema.GroupVersionResource) (schema.GroupVersionKind, error) {
	return schema.GroupVersionKind{}, m.err
}

func (m errorRESTMapper) KindsFor(schema.GroupVersionResource) ([]schema.GroupVersionKind, error) {
	return nil, m.err
}

func (m errorRESTMapper) ResourceFor(schema.GroupVersionResource) (schema.GroupVersionResource, error) {
	return schema.GroupVersionResource{}, m.err
}

func (m errorRESTMapper) ResourcesFor(schema.GroupVersionResource) ([]schema.GroupVersionResource, error) {
	return nil, m.err
}

func (m errorRESTMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func (m errorRESTMapper) RESTMappings(schema.GroupKind, ...string) ([]*meta.RESTMapping, error) {
	return nil, m.err
}

func (m errorRESTMapper) ResourceSingularizer(string) (string, error) {
	return "", m.err
}

func newTestMachineOperationHandlers(worker *fakeWorkerRuntime) *machineOperationHandlers {
	return &machineOperationHandlers{
		log:     slog.Default(),
		runtime: worker,
		state:   worker,
		cfg: &config.Config{
			Bootstrap: config.BootstrapConfig{
				Isolation: config.DefaultIsolationMode,
			},
		},
		resolve:     fakeResolveMachine,
		uninstall:   worker.uninstall,
		clearConfig: testTask{name: "remove-runtime-dirs"},
	}
}

func TestMachineOperationHandlersNodeReboot(t *testing.T) {
	t.Parallel()

	operator := &fakeWorkerRuntime{
		state: &State{
			Isolation:     config.DefaultIsolationMode,
			ActiveMachine: "kube1",
		},
	}
	store := &fakeMachineOperationStore{}
	target := newTestMachineOperationHandlers(operator)

	if _, err := target.reconcileNodeReboot(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationNodeReboot}); err != nil {
		t.Fatalf("reconcileNodeReboot: %v", err)
	}
	if !store.inProgress {
		t.Fatal("MarkInProgress was not called")
	}
	if !operator.restarted {
		t.Fatal("RestartNode was not called")
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseComplete {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseComplete)
	}
}

func TestMachineOperationHandlersNodeRebootFailure(t *testing.T) {
	t.Parallel()

	operator := &fakeWorkerRuntime{
		state: &State{
			Isolation:     config.DefaultIsolationMode,
			ActiveMachine: "kube1",
		},
		restartErr: errors.New("restart failed"),
	}
	store := &fakeMachineOperationStore{}
	target := newTestMachineOperationHandlers(operator)

	if _, err := target.reconcileNodeReboot(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationNodeReboot}); err != nil {
		t.Fatalf("reconcileNodeReboot: %v", err)
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseFailed {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseFailed)
	}
	if store.result.Reason != "ExecutionFailed" {
		t.Fatalf("reason = %s, want ExecutionFailed", store.result.Reason)
	}
	if store.result.Message != "restart failed" {
		t.Fatalf("message = %q, want restart failed", store.result.Message)
	}
}

func TestMachineOperationHandlersNodeRebootStoreFailure(t *testing.T) {
	t.Parallel()

	store := &fakeMachineOperationStore{markErr: errors.New("mark failed")}
	target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}}

	_, err := target.reconcileNodeReboot(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationNodeReboot})
	if err == nil {
		t.Fatal("reconcileNodeReboot error = nil, want error")
	}
	if !strings.Contains(err.Error(), "mark NodeReboot MachineOperation in progress") {
		t.Fatalf("error = %q, want mark context", err.Error())
	}
}

func TestMachineOperationHandlersUnsupportedOperation(t *testing.T) {
	t.Parallel()

	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}}

	if _, err := target.unsupportedOperation(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationAgentReset}); err != nil {
		t.Fatalf("unsupportedOperation: %v", err)
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseFailed {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseFailed)
	}
	if store.result.Reason != "UnsupportedOperation" {
		t.Fatalf("reason = %s, want UnsupportedOperation", store.result.Reason)
	}
}

func TestMachineOperationHandlersAgentUpgrade(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{}
	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{
		log:          slog.Default(),
		runtime:      &fakeWorkerRuntime{},
		agentUpgrade: upgrader,
		gate:         newStartupGate(),
	}
	digest := strings.Repeat("a", 64)
	op := daemon.MachineOperation{
		Name: "upgrade-1",
		Kind: machinav1alpha3.OperationAgentUpgrade,
		Parameters: map[string]string{
			agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz?sig=secret",
			agentdeployment.UpgradeSHA256Parameter:      digest,
		},
	}

	if _, err := target.reconcileAgentUpgrade(t.Context(), store, op); err != nil {
		t.Fatalf("reconcileAgentUpgrade: %v", err)
	}
	if !store.inProgress || !upgrader.pending || !upgrader.staged || !upgrader.restarted {
		t.Fatalf("upgrade calls = inProgress:%v pending:%v staged:%v restarted:%v", store.inProgress, upgrader.pending, upgrader.staged, upgrader.restarted)
	}
	if store.result.Phase != "" {
		t.Fatalf("phase = %s, want non-terminal until daemon restart", store.result.Phase)
	}
	if !target.gate.stopping.Load() {
		t.Fatal("scheduled upgrade did not defer later operations")
	}
}

func TestMachineOperationHandlersAgentUpgradeInvalidParameters(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		parameters  map[string]string
		validateErr error
		wantErr     string
	}{
		"missing URL": {
			wantErr: "downloadURL",
		},
		// Parameters that parse, but that this agent can't act on, such as an archive for the
		// agent in its container.
		"parameters the agent can't carry out": {
			parameters: map[string]string{
				agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz?sig=secret",
				agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
			},
			validateErr: errors.New(`the agent runs in its container, where "downloadURL" names an image`),
			wantErr:     "runs in its container",
		},
		"missing digest": {
			parameters: map[string]string{agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz?sig=secret"},
			wantErr:    "sha256",
		},
		"blank digest": {
			parameters: map[string]string{
				agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz?sig=secret",
				agentdeployment.UpgradeSHA256Parameter:      " \t\n",
			},
			wantErr: "sha256",
		},
		"invalid digest": {
			parameters: map[string]string{
				agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz?sig=secret",
				agentdeployment.UpgradeSHA256Parameter:      "bad",
			},
			wantErr: "64 hexadecimal",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			upgrader := &fakeAgentUpgradeExecutor{
				acquireErr:  errors.New("activation lock must not be acquired"),
				validateErr: tt.validateErr,
			}
			store := &fakeMachineOperationStore{}
			target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}, agentUpgrade: upgrader}
			op := daemon.MachineOperation{Name: "upgrade-1", Kind: machinav1alpha3.OperationAgentUpgrade, Parameters: tt.parameters}

			for range 2 {
				if _, err := target.reconcileAgentUpgrade(t.Context(), store, op); err != nil {
					t.Fatalf("reconcileAgentUpgrade: %v", err)
				}
				if store.result.Phase != machinav1alpha3.OperationPhaseFailed || store.result.Reason != "InvalidParameters" || !strings.Contains(store.result.Message, tt.wantErr) {
					t.Fatalf("result = %#v, want InvalidParameters failure containing %q", store.result, tt.wantErr)
				}
				if strings.Contains(store.result.Message, "secret") {
					t.Fatalf("result exposes URL credentials: %#v", store.result)
				}
				if store.inProgress || upgrader.pending || upgrader.staged || upgrader.restarted || upgrader.aborted {
					t.Fatal("invalid parameters mutated the operation or called the executor")
				}
			}
		})
	}
}

func TestMachineOperationHandlersAgentUpgradeDuplicateReconcileIsNoop(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{pendingErr: errAgentUpgradeAlreadyPending}
	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{
		log:          slog.Default(),
		runtime:      &fakeWorkerRuntime{},
		agentUpgrade: upgrader,
		gate:         newStartupGate(),
	}
	op := daemon.MachineOperation{Name: "upgrade-1", Parameters: map[string]string{
		agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
		agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
	}}

	if _, err := target.reconcileAgentUpgrade(t.Context(), store, op); err != nil {
		t.Fatalf("reconcileAgentUpgrade: %v", err)
	}
	if upgrader.staged || upgrader.restarted || upgrader.aborted {
		t.Fatal("duplicate reconciliation executed upgrade actions")
	}
	if target.gate.stopping.Load() {
		t.Fatal("duplicate without a scheduled restart stopped admission")
	}
	if store.result.Phase != "" {
		t.Fatalf("duplicate reconciliation produced terminal phase %s", store.result.Phase)
	}
}

func TestMachineOperationHandlersAgentUpgradeRequeuesWhenDirectActivationHoldsLock(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{acquireErr: agentbinary.ErrActivationInProgress}
	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}, agentUpgrade: upgrader}
	op := daemon.MachineOperation{Name: "upgrade-1", Parameters: map[string]string{
		agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
		agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
	}}
	result, err := target.reconcileAgentUpgrade(t.Context(), store, op)
	if err != nil {
		t.Fatalf("reconcileAgentUpgrade: %v", err)
	}
	if result.RequeueAfter <= 0 {
		t.Fatalf("RequeueAfter = %v, want positive duration", result.RequeueAfter)
	}
	if store.inProgress || upgrader.pending || upgrader.staged || upgrader.restarted {
		t.Fatal("lock contention mutated the operation or staged an upgrade")
	}
}

func TestMachineOperationHandlersAgentUpgradeMarkFailureClearsPendingSignal(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{}
	store := &fakeMachineOperationStore{markErr: errors.New("status update failed")}
	target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}, agentUpgrade: upgrader}
	op := daemon.MachineOperation{Name: "upgrade-1", Parameters: map[string]string{
		agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
		agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
	}}

	_, err := target.reconcileAgentUpgrade(t.Context(), store, op)
	if err == nil || !strings.Contains(err.Error(), "mark AgentUpgrade MachineOperation in progress") {
		t.Fatalf("reconcileAgentUpgrade error = %v", err)
	}
	if !upgrader.pending || !upgrader.aborted {
		t.Fatalf("pending = %v, aborted = %v; want durable signal followed by cleanup", upgrader.pending, upgrader.aborted)
	}
	if upgrader.staged || upgrader.restarted {
		t.Fatal("status failure staged or restarted the agent")
	}
}

func TestMachineOperationHandlersAgentUpgradeStageFailureRollsBack(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{stageErr: errors.New("bad archive")}
	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{log: slog.Default(), runtime: &fakeWorkerRuntime{}, agentUpgrade: upgrader}
	op := daemon.MachineOperation{Name: "upgrade-1", Parameters: map[string]string{
		agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
		agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
	}}

	if _, err := target.reconcileAgentUpgrade(t.Context(), store, op); err != nil {
		t.Fatalf("reconcileAgentUpgrade: %v", err)
	}
	if !upgrader.aborted {
		t.Fatal("Abort was not called")
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseFailed || store.result.Message != "bad archive" {
		t.Fatalf("result = %#v", store.result)
	}
}

func TestMachineOperationHandlersAgentUpgradeAbortFailureStartsRecovery(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{
		stageErr: errors.New("stage failed"),
		abortErr: errors.New("rollback failed"),
	}
	store := &fakeMachineOperationStore{}
	target := &machineOperationHandlers{
		log:          slog.Default(),
		runtime:      &fakeWorkerRuntime{},
		agentUpgrade: upgrader,
		gate:         newStartupGate(),
	}
	op := daemon.MachineOperation{Name: "upgrade-1", Parameters: map[string]string{
		agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
		agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
	}}

	if _, err := target.reconcileAgentUpgrade(t.Context(), store, op); err != nil {
		t.Fatalf("reconcileAgentUpgrade: %v", err)
	}
	if upgrader.failure == "" || !upgrader.restarted {
		t.Fatalf("recovery failure = %q, restarted = %v", upgrader.failure, upgrader.restarted)
	}
	if store.result.Phase != "" {
		t.Fatalf("phase = %s, want recovery to publish terminal status", store.result.Phase)
	}
}

func TestMachineOperationHandlersAgentUpgradeRecoveryHandoffDefersAfterRecordFailure(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{
		stageErr:  errors.New("stage failed"),
		abortErr:  errors.New("rollback failed"),
		recordErr: errors.New("signal write failed"),
	}
	target := &machineOperationHandlers{
		log:          slog.Default(),
		agentUpgrade: upgrader,
		gate:         newStartupGate(),
	}
	op := daemon.MachineOperation{
		Name: "upgrade-1",
		Parameters: map[string]string{
			agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
			agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
		},
	}

	_, err := target.reconcileAgentUpgrade(t.Context(), &fakeMachineOperationStore{}, op)
	if err == nil {
		t.Fatal("record failure returned no error")
	}
	if !upgrader.restarted {
		t.Fatal("recovery restart was not scheduled")
	}
	if !target.gate.stopping.Load() {
		t.Fatal("scheduled recovery did not stop admission")
	}
}

type recoveryRetryDelegate struct {
	countMachineOperations
	handlers *machineOperationHandlers
	op       daemon.MachineOperation
}

func (r *recoveryRetryDelegate) ReconcileMachineOperation(ctx context.Context, _ string) (ctrl.Result, error) {
	r.calls++
	return r.handlers.reconcileAgentUpgrade(ctx, &fakeMachineOperationStore{}, r.op)
}

func TestMachineOperationHandlersAgentUpgradeRecoveryRestartFailureRequeues(t *testing.T) {
	t.Parallel()

	upgrader := &fakeAgentUpgradeExecutor{
		stageErr:   errors.New("stage failed"),
		abortErr:   errors.New("rollback failed"),
		restartErr: errors.New("restart failed"),
	}
	target := &machineOperationHandlers{
		log:          slog.Default(),
		runtime:      &fakeWorkerRuntime{},
		agentUpgrade: upgrader,
		gate:         newStartupGate(),
	}
	op := daemon.MachineOperation{
		Name: "upgrade-1",
		Parameters: map[string]string{
			agentdeployment.UpgradeDownloadURLParameter: "https://example.com/agent.tar.gz",
			agentdeployment.UpgradeSHA256Parameter:      strings.Repeat("a", 64),
		},
	}

	target.gate.open()
	delegate := &recoveryRetryDelegate{handlers: target, op: op}
	wrapped := gatedMachineOperationReconciler{delegate: delegate, gate: target.gate}

	_, err := wrapped.ReconcileMachineOperation(t.Context(), op.Name)
	if err == nil || !strings.Contains(err.Error(), "restart daemon for AgentUpgrade recovery") {
		t.Fatalf("reconcileAgentUpgrade error = %v, want recovery restart error", err)
	}
	if target.gate.stopping.Load() {
		t.Fatal("failed recovery restart stopped admission")
	}

	upgrader.pendingErr = errAgentUpgradeAlreadyPending
	upgrader.restartErr = nil
	upgrader.restarted = false
	if _, err := wrapped.ReconcileMachineOperation(t.Context(), op.Name); err != nil {
		t.Fatalf("reconcileAgentUpgrade retry: %v", err)
	}
	if delegate.calls != 2 {
		t.Fatalf("recovery dispatches = %d, want 2", delegate.calls)
	}
	if !upgrader.restarted {
		t.Fatal("requeued recovery did not retry the daemon restart")
	}
	if !target.gate.stopping.Load() {
		t.Fatal("scheduled recovery did not defer later operations")
	}

	if _, err := wrapped.ReconcileMachineOperation(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	if delegate.calls != 2 {
		t.Fatalf("operation dispatched after recovery handoff: calls = %d", delegate.calls)
	}
	repave := &countRepave{}
	gatedRepave := gatedRepaveReconciler{delegate: repave, gate: target.gate}
	if _, err := gatedRepave.ReconcileRepave(t.Context(), "later"); err != nil {
		t.Fatal(err)
	}
	if repave.calls != 0 {
		t.Fatal("repave dispatched after recovery handoff")
	}
}

func TestMachineOperationHandlersAgentReset(t *testing.T) {
	t.Parallel()

	operator := &fakeWorkerRuntime{state: &State{ActiveMachine: "kube1"}}
	store := &fakeMachineOperationStore{}
	target := newTestMachineOperationHandlers(operator)

	if _, err := target.reconcileAgentReset(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationAgentReset}); err != nil {
		t.Fatalf("reconcileAgentReset: %v", err)
	}
	if !store.inProgress {
		t.Fatal("MarkInProgress was not called")
	}
	if !operator.reset {
		t.Fatal("ResetNode was not called")
	}
	if !operator.stopped {
		t.Fatal("StopDaemon was not called")
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseComplete {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseComplete)
	}
	if store.result.Reason != "Succeeded" {
		t.Fatalf("reason = %s, want Succeeded", store.result.Reason)
	}
}

func TestMachineOperationHandlersAgentResetFailure(t *testing.T) {
	t.Parallel()

	operator := &fakeWorkerRuntime{resetErr: errors.New("reset failed")}
	store := &fakeMachineOperationStore{}
	target := newTestMachineOperationHandlers(operator)

	if _, err := target.reconcileAgentReset(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationAgentReset}); err != nil {
		t.Fatalf("reconcileAgentReset: %v", err)
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseFailed {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseFailed)
	}
	if store.result.Reason != "ExecutionFailed" {
		t.Fatalf("reason = %s, want ExecutionFailed", store.result.Reason)
	}
}

func TestMachineOperationHandlersAgentResetStopFailure(t *testing.T) {
	t.Parallel()

	operator := &fakeWorkerRuntime{stopErr: errors.New("stop failed")}
	store := &fakeMachineOperationStore{}
	target := newTestMachineOperationHandlers(operator)

	_, err := target.reconcileAgentReset(t.Context(), store, daemon.MachineOperation{Name: "op1", Kind: machinav1alpha3.OperationAgentReset})
	if err == nil {
		t.Fatal("reconcileAgentReset error = nil, want error")
	}
	if !strings.Contains(err.Error(), "stop daemon after AgentReset MachineOperation") {
		t.Fatalf("error = %q, want stop context", err.Error())
	}
	if store.result.Phase != machinav1alpha3.OperationPhaseComplete {
		t.Fatalf("phase = %s, want %s", store.result.Phase, machinav1alpha3.OperationPhaseComplete)
	}
}

type fakeAgentUpgradeExecutor struct {
	pending     bool
	staged      bool
	aborted     bool
	restarted   bool
	failure     string
	recovering  bool
	acquireErr  error
	pendingErr  error
	stageErr    error
	abortErr    error
	restartErr  error
	validateErr error
	recordErr   error
}

func (f *fakeAgentUpgradeExecutor) Acquire() (io.Closer, error) {
	if f.acquireErr != nil {
		return nil, f.acquireErr
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeAgentUpgradeExecutor) Validate(agentdeployment.UpgradeRequest) error {
	return f.validateErr
}

func (f *fakeAgentUpgradeExecutor) RecordPending(context.Context, string) error {
	f.pending = true
	return f.pendingErr
}

func (f *fakeAgentUpgradeExecutor) RetryRecovery(context.Context) (agentdeployment.RecoveryRetryResult, error) {
	if !f.recovering {
		return agentdeployment.RecoveryRetryResult{}, nil
	}
	f.restarted = true
	return agentdeployment.RecoveryRetryResult{RestartScheduled: f.restartErr == nil}, f.restartErr
}

func (f *fakeAgentUpgradeExecutor) RecordFailure(message string) error {
	f.failure = message
	f.recovering = true
	return f.recordErr
}

func (f *fakeAgentUpgradeExecutor) Stage(context.Context, agentdeployment.UpgradeRequest) error {
	f.staged = true
	return f.stageErr
}

func (f *fakeAgentUpgradeExecutor) Abort(context.Context) error {
	f.aborted = true
	return f.abortErr
}

func (f *fakeAgentUpgradeExecutor) Restart(context.Context) error {
	f.restarted = true
	return f.restartErr
}

var _ agentUpgradeExecutor = (*fakeAgentUpgradeExecutor)(nil)

type fakeMachineOperationStore struct {
	inProgress bool
	operation  daemon.MachineOperation
	result     daemon.MachineOperationResult[int64]
	markErr    error
	finishErr  error
}

func (f *fakeMachineOperationStore) MarkInProgress(_ context.Context, op daemon.MachineOperation, _ string) error {
	f.inProgress = true
	f.operation = op
	return f.markErr
}

func (f *fakeMachineOperationStore) Finish(_ context.Context, op daemon.MachineOperation, result daemon.MachineOperationResult[int64]) error {
	f.operation = op
	f.result = result
	return f.finishErr
}

var _ daemon.MachineOperationStore[int64] = (*fakeMachineOperationStore)(nil)

func TestMachineOperationReconcilerReadsOperationsFromTheAPIServer(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		cached     machinav1alpha3.OperationPhase
		apiServer  machinav1alpha3.OperationPhase
		wantReboot bool
	}{
		"a pending NodeReboot reboots the node": {
			cached:     machinav1alpha3.OperationPhasePending,
			apiServer:  machinav1alpha3.OperationPhasePending,
			wantReboot: true,
		},
		// The reconcile that marking it in progress queued, which runs as soon as the handler
		// returns, before the cache has the operation's end.
		"a finished NodeReboot the cache still has in progress doesn't reboot it again": {
			cached:    machinav1alpha3.OperationPhaseInProgress,
			apiServer: machinav1alpha3.OperationPhaseComplete,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			scheme := runtime.NewScheme()
			if err := machinav1alpha3.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			withOperation := func(phase machinav1alpha3.OperationPhase) client.Client {
				operation := &machinav1alpha3.MachineOperation{
					ObjectMeta: metav1.ObjectMeta{Name: "reboot-1"},
					Spec: machinav1alpha3.MachineOperationSpec{
						MachineRef:    "machine1",
						OperationKind: machinav1alpha3.OperationNodeReboot,
					},
					Status: machinav1alpha3.MachineOperationStatus{Phase: phase},
				}
				return fake.NewClientBuilder().
					WithScheme(scheme).
					WithRESTMapper(machineOperationRESTMapper()).
					WithObjects(operation).
					WithStatusSubresource(operation).
					Build()
			}
			cache, apiServer := withOperation(tc.cached), withOperation(tc.apiServer)
			operator := &fakeWorkerRuntime{
				state: &State{
					Isolation:     config.DefaultIsolationMode,
					ActiveMachine: "kube1",
				},
			}
			result, err := machineOperationReconciler(t.Context(), machineOperationReconcilerOptions{
				Client:         cache,
				Reader:         apiServer,
				Log:            discardLogger(),
				NodeName:       "node1",
				AKSMachineName: "machine1",
				Runtime:        operator,
				State:          operator,
				Config: &config.Config{
					Bootstrap: config.BootstrapConfig{
						Isolation: config.DefaultIsolationMode,
					},
				},
				Resolve:      fakeResolveMachine,
				Uninstall:    operator.uninstall,
				ClearConfig:  testTask{name: "remove-runtime-dirs"},
				AgentUpgrade: &fakeAgentUpgradeExecutor{},
				Gate:         newStartupGate(),
			}, &fakeHostRebooter{})
			if err != nil {
				t.Fatalf("machineOperationReconciler: %v", err)
			}

			if _, err := result.reconciler.ReconcileMachineOperation(t.Context(), "reboot-1"); err != nil {
				t.Fatalf("ReconcileMachineOperation: %v", err)
			}
			if operator.restarted != tc.wantReboot {
				t.Errorf("rebooted = %v, want %v", operator.restarted, tc.wantReboot)
			}
		})
	}
}
