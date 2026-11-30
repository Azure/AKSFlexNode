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
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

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

// runRegistryAuth runs managed registry auth once the cluster serves the
// Unbounded Machine API: the shared registry-auth controller, in a manager whose
// cache holds only this node's Machine, and this node's Machine registration.
// The daemon's own manager never depends on that API, because a cache setting or
// watch for a kind the cluster does not serve stops a manager, and clusters
// without Unbounded never serve it.
func runRegistryAuth(ctx context.Context, log *slog.Logger, restCfg *rest.Config, mapper apimeta.RESTMapper, c client.Client, cfg *config.Config, store stateStore, nodeName string, gate *startupGate) {
	if !waitForMachineAPI(ctx, log, mapper, machineRegistrationRetry) {
		return
	}

	mgr, err := ctrl.NewManager(restCfg, manager.Options{
		Scheme: newScheme(),
		Metrics: metricsserver.Options{
			BindAddress: "0",
		},
		Cache: ctrlcache.Options{
			ByObject: map[client.Object]ctrlcache.ByObject{
				&machinav1alpha3.Machine{}: {
					Field: fields.OneTermEqualSelector("metadata.name", nodeName),
				},
			},
		},
	})
	if err != nil {
		log.Error("Registry-auth manager setup failed", "error", err)
		return
	}
	if err := setupRegistryAuth(mgr, log, cfg, store, nodeName, gate); err != nil {
		log.Error("Registry-auth controller setup failed", "error", err)
		return
	}

	go registerMachine(ctx, log, c, nodeName, cfg.Bootstrap.Isolation)

	if err := mgr.Start(ctx); err != nil {
		log.Error("Registry-auth manager stopped", "error", err)
	}
}

// waitForMachineAPI reports whether the cluster serves the Unbounded Machine
// API, checking every interval until it does or ctx ends.
func waitForMachineAPI(ctx context.Context, log *slog.Logger, mapper apimeta.RESTMapper, interval time.Duration) bool {
	gvk := machinav1alpha3.GroupVersion.WithKind("Machine")
	logged := false

	for {
		_, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err == nil {
			return true
		}
		if !logged {
			log.Info("Unbounded Machine API is not served; managed registry auth starts when it is", "error", err)
			logged = true
		}

		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
		}
	}
}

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
// the node's condition. It retries until the Machine exists: the access the
// Unbounded operator grants Flex daemons may be installed after the node joins.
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
