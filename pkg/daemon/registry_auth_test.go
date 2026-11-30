package daemon

import (
	"context"
	"math"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/Azure/AKSFlexNode/pkg/config"
	machinav1alpha3 "github.com/Azure/unbounded/api/machina/v1alpha3"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

func TestEnsureMachineCreatesOnlyAMissingMachine(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("creates the node's Machine with only its isolation mode", func(t *testing.T) {
		t.Parallel()

		c := fake.NewClientBuilder().WithScheme(newScheme()).Build()
		if err := ensureMachine(ctx, c, "flex-a", isolation.ModeNSpawn); err != nil {
			t.Fatalf("ensureMachine: %v", err)
		}

		var got machinav1alpha3.Machine
		if err := c.Get(ctx, client.ObjectKey{Name: "flex-a"}, &got); err != nil {
			t.Fatalf("get Machine: %v", err)
		}
		if got.Spec.Isolation != machinav1alpha3.IsolationNSpawn || got.Spec.RegistryAuth != nil || got.Spec.SSH != nil || got.Spec.Kubernetes != nil {
			t.Fatalf("Machine spec = %+v, want only isolation %q", got.Spec, machinav1alpha3.IsolationNSpawn)
		}
	})

	t.Run("leaves an existing Machine unchanged", func(t *testing.T) {
		t.Parallel()

		existing := &machinav1alpha3.Machine{}
		existing.Name = "flex-a"
		existing.Spec.RegistryAuth = &machinav1alpha3.RegistryAuthPolicy{Mode: "aks-identity-binding", Registry: "example.azurecr.io"}

		c := fake.NewClientBuilder().WithScheme(newScheme()).WithObjects(existing).Build()
		if err := ensureMachine(ctx, c, "flex-a", isolation.ModeNone); err != nil {
			t.Fatalf("ensureMachine: %v", err)
		}

		var got machinav1alpha3.Machine
		if err := c.Get(ctx, client.ObjectKey{Name: "flex-a"}, &got); err != nil {
			t.Fatalf("get Machine: %v", err)
		}
		if got.Spec.Isolation != "" || got.Spec.RegistryAuth == nil || got.Spec.RegistryAuth.Registry != "example.azurecr.io" {
			t.Fatalf("existing Machine spec changed: %+v", got.Spec)
		}
	})
}

func TestRegistryAuthActive(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := &config.Config{}
	cfg.Bootstrap.Isolation = isolation.ModeNone

	t.Run("uses the applied state", func(t *testing.T) {
		t.Parallel()

		applied := &agentconfig.AgentConfig{MachineName: "applied"}
		store := &testStateStore{state: &State{ActiveMachine: "kube2", Isolation: isolation.ModeNSpawn, NodeConfig: applied}}

		got, err := registryAuthActive(ctx, cfg, store)
		if err != nil {
			t.Fatalf("registryAuthActive: %v", err)
		}
		if got.Name != "kube2" || got.Mode != isolation.ModeNSpawn || got.Config != applied {
			t.Fatalf("active = %+v, want kube2 nspawn with the applied config", got)
		}
	})

	t.Run("falls back to the configured mode and config", func(t *testing.T) {
		t.Parallel()

		store := &testStateStore{state: &State{ActiveMachine: "kube1"}}

		got, err := registryAuthActive(ctx, cfg, store)
		if err != nil {
			t.Fatalf("registryAuthActive: %v", err)
		}
		if got.Name != "kube1" || got.Mode != isolation.ModeNone || got.Config == nil {
			t.Fatalf("active = %+v, want kube1 none with a derived config", got)
		}
	})

	t.Run("requires an active machine", func(t *testing.T) {
		t.Parallel()

		if _, err := registryAuthActive(ctx, cfg, &testStateStore{state: &State{}}); err == nil {
			t.Fatal("registryAuthActive succeeded without an active machine")
		}
	})
}

func TestStartupGateIsOpen(t *testing.T) {
	t.Parallel()

	gate := newStartupGate()
	if gate.isOpen() {
		t.Fatal("gate is open before startup opened it")
	}

	gate.open()
	if !gate.isOpen() {
		t.Fatal("gate is closed after startup opened it")
	}

	gate.stopping.Store(true)
	if gate.isOpen() {
		t.Fatal("gate is open while the daemon is stopping")
	}
}

// machineServedAfter is a RESTMapper that serves the Machine kind only after a
// number of lookups, like a cluster where Unbounded is installed later.
type machineServedAfter struct {
	apimeta.RESTMapper
	lookups, after int
}

func (m *machineServedAfter) RESTMapping(gk schema.GroupKind, versions ...string) (*apimeta.RESTMapping, error) {
	m.lookups++
	if m.lookups <= m.after {
		return nil, &apimeta.NoKindMatchError{GroupKind: gk, SearchedVersions: versions}
	}
	return &apimeta.RESTMapping{}, nil
}

func TestWaitForMachineAPI(t *testing.T) {
	t.Parallel()

	t.Run("starts once the cluster serves the Machine API", func(t *testing.T) {
		t.Parallel()

		mapper := &machineServedAfter{after: 2}
		if !waitForMachineAPI(context.Background(), discardLogger(), mapper, time.Millisecond) {
			t.Fatal("waitForMachineAPI = false, want true once the API is served")
		}
		if mapper.lookups != 3 {
			t.Fatalf("lookups = %d, want 3", mapper.lookups)
		}
	})

	t.Run("gives up when the daemon stops first", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		if waitForMachineAPI(ctx, discardLogger(), &machineServedAfter{after: math.MaxInt}, time.Millisecond) {
			t.Fatal("waitForMachineAPI = true, want false on a cluster that never serves the API")
		}
	})
}
