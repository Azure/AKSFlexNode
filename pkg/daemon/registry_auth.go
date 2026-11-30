package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/AKSFlexNode/pkg/config"
	machinav1alpha3 "github.com/Azure/unbounded/api/machina/v1alpha3"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/registryauth"
)

const (
	registryAuthControllerName = "aks-flex-node-registry-auth"
	registryAuthStateDirName   = "registry-auth"
	machineRegistrationRetry   = time.Minute
)

// setupRegistryAuth runs the shared Unbounded registry-auth reconciler against
// the Machine this node registers. When the Unbounded operator delivers a
// managed ACR policy, it configures the kubelet's credential provider, restarts
// only the kubelet within a bounded budget, and reports the RegistryAuth
// condition. It mutates the node only after the startup gate opens.
func setupRegistryAuth(mgr ctrl.Manager, log *slog.Logger, cfg *config.Config, store stateStore, nodeName string, gate *startupGate) error {
	return registryauth.SetupWithManager(mgr, registryauth.Options{
		Name:        registryAuthControllerName,
		Log:         log,
		Client:      mgr.GetClient(),
		MachineName: nodeName,
		Active: func(*slog.Logger) (*registryauth.Active, error) {
			return registryAuthActive(context.Background(), cfg, store)
		},
		StateDir: filepath.Join(config.ConfigDir, registryAuthStateDirName),
		Ready:    gate.isOpen,
	})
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

// registerMachine keeps an Unbounded Machine named after this node, so the
// Unbounded operator can deliver the registry-auth policy to it and read back
// the node's condition. It retries until the Machine exists: the Machine API, or
// the access the Unbounded operator grants Flex daemons, may be installed after
// the node joins.
func registerMachine(ctx context.Context, log *slog.Logger, c client.Client, name string, mode isolation.Mode) {
	for {
		err := ensureMachine(ctx, c, name, mode)
		if err == nil {
			return
		}

		log.Info("Unbounded Machine registration pending", "machine", name, "error", err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(machineRegistrationRetry):
		}
	}
}

// ensureMachine creates the Machine with only its isolation mode when it does
// not exist. It never changes an existing Machine: the operator owns its spec.
func ensureMachine(ctx context.Context, c client.Client, name string, mode isolation.Mode) error {
	var existing machinav1alpha3.Machine

	err := c.Get(ctx, client.ObjectKey{Name: name}, &existing)
	switch {
	case err == nil:
		return nil
	case apimeta.IsNoMatchError(err):
		return fmt.Errorf("the Unbounded Machine API is not installed: %w", err)
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("get Machine %s: %w", name, err)
	}

	machine := &machinav1alpha3.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       machinav1alpha3.MachineSpec{Isolation: machinav1alpha3.IsolationMode(mode)},
	}
	if err := c.Create(ctx, machine); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create Machine %s: %w", name, err)
	}

	return nil
}
