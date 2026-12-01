package daemon

import (
	"context"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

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
