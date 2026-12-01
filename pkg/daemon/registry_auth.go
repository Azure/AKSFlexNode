package daemon

import (
	"context"
	"log/slog"
	"path/filepath"

	"k8s.io/client-go/rest"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/registryauth"
)

const (
	registryAuthControllerName = "aks-flex-node-registry-auth"
	registryAuthStateDirName   = "registry-auth"
)

// runRegistryAuth runs the shared Unbounded registry-auth controller for this
// node until ctx ends. When the Unbounded operator publishes a managed ACR
// policy, the controller configures the kubelet's credential provider, restarts
// only the kubelet within a bounded budget at this node's turn in the fleet's
// restart window, and reports the result in labels on this node's Node. It
// runs in its own manager and waits while the cluster does not grant Flex
// daemons read access to the policy, so clusters without Unbounded never affect
// the daemon. It changes the node only after the startup gate opens.
func runRegistryAuth(ctx context.Context, log *slog.Logger, restCfg *rest.Config, cfg *config.Config, store stateStore, nodeName string, gate *startupGate) {
	err := registryauth.Run(ctx, restCfg, registryauth.Options{
		Name:     registryAuthControllerName,
		Log:      log,
		NodeName: nodeName,
		Active: func(*slog.Logger) (*registryauth.Active, error) {
			return registryAuthActive(context.Background(), cfg, store)
		},
		StateDir: filepath.Join(config.ConfigDir, registryAuthStateDirName),
		Ready:    gate.isOpen,
	})
	if err != nil {
		log.Error("Registry-auth controller not started", "error", err)
	}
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
	}

	return &registryauth.Active{Name: active.Name, Config: agentConfig, Mode: mode}, nil
}
