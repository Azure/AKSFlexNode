package daemon

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"

	"k8s.io/client-go/rest"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentruntime"
	"github.com/Azure/unbounded/pkg/agent/phases"
	"github.com/Azure/unbounded/pkg/agent/registryauth"
)

const (
	registryAuthControllerName = "aks-flex-node-registry-auth"
	registryAuthStateDirName   = "registry-auth"
	// registryAuthLockWait is how long a registry-auth pass waits for
	// node-lifecycle work before it retries later.
	registryAuthLockWait = 30 * time.Second
)

// runRegistryAuth runs the shared Unbounded registry-auth controller for this
// node until ctx ends. When the Unbounded operator publishes a managed ACR
// policy, the controller configures the kubelet's credential provider, restarts
// only the kubelet within a bounded budget at this node's turn in the fleet's
// restart window, and reports the result in labels on this node's Node. It
// runs in its own manager and waits while the cluster does not grant Flex
// daemons read access to the policy, so clusters without Unbounded never affect
// the daemon. It changes the node only after the startup gate opens, never
// while the daemon's lifecycle work holds lifecycle, and checks the node again
// whenever that work reports a change on changes.
func runRegistryAuth(ctx context.Context, log *slog.Logger, restCfg *rest.Config, cfg *config.Config, store stateStore, nodeName string, gate *startupGate, lifecycle lifecycleLock, changes registryauth.Changes) {
	err := registryauth.Run(ctx, restCfg, registryauth.Options{
		Name:     registryAuthControllerName,
		Log:      log,
		NodeName: nodeName,
		Active: func(*slog.Logger) (*registryauth.Active, error) {
			return registryAuthActive(context.Background(), cfg, store)
		},
		StateDir: filepath.Join(config.ConfigDir, registryAuthStateDirName),
		Ready:    gate.isOpen,
		Lock: func(ctx context.Context) (func(), error) {
			return lifecycle.lockWithin(ctx, registryAuthLockWait)
		},
		Changes: changes,
	})
	if err != nil {
		log.Error("Registry-auth controller not started", "error", err)
	}
}

// stackChangeRuntime reports each worker start and restart on changes. Both
// render the kubelet's node config from the goal state, without the managed
// credential provider, so registry auth reapplies it as soon as the lifecycle
// work ends rather than at its next periodic pass.
type stackChangeRuntime struct {
	agentruntime.Runtime
	changes registryauth.Changes
}

func (r stackChangeRuntime) Start(log *slog.Logger, input agentruntime.Inputs) phases.Task {
	return notifyingTask{Task: r.Runtime.Start(log, input), changes: r.changes}
}

func (r stackChangeRuntime) Restart(log *slog.Logger, input agentruntime.Inputs) phases.Task {
	return notifyingTask{Task: r.Runtime.Restart(log, input), changes: r.changes}
}

// notifyingTask reports a node-stack change once its task has run, whether or
// not it succeeded, since a failed start or restart may still have rewritten
// the kubelet's node config.
type notifyingTask struct {
	phases.Task
	changes registryauth.Changes
}

func (t notifyingTask) Do(ctx context.Context) error {
	defer t.changes.Notify()

	return t.Task.Do(ctx)
}

// registryAuthActive reports the node stack the daemon last applied: its slot,
// its applied agent configuration, and its isolation mode.
func registryAuthActive(ctx context.Context, cfg *config.Config, store stateStore) (*registryauth.Active, error) {
	active, err := activeMachineFromStore(ctx, store)
	if err != nil {
		return nil, err
	}

	mode := active.State.Isolation
	if mode == "" {
		mode = cfg.Bootstrap.Isolation
	}

	agentConfig := active.State.NodeConfig
	if agentConfig == nil {
		agentConfig = config.ToAgentConfig(cfg, active.Name)
		active.State.restoreNSpawnInstanceType(agentConfig.Kubelet.Labels)
	}

	return &registryauth.Active{Name: active.Name, Config: agentConfig, Mode: mode}, nil
}
