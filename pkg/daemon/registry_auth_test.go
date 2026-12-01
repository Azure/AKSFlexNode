package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentruntime"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/phases"
	"github.com/Azure/unbounded/pkg/agent/registryauth"
)

// A worker start or restart renders the kubelet's node config without the
// managed provider, so each one starts a registry-auth pass, even when it
// fails. Other runtime work does not.
func TestStackChangeRuntimeReportsStartsAndRestarts(t *testing.T) {
	t.Parallel()

	changes := registryauth.NewChanges()
	inner := &fakeWorkerRuntime{restartErr: errors.New("restart failed")}
	worker := stackChangeRuntime{Runtime: inner, changes: changes}
	log := discardLogger()

	for _, task := range []phases.Task{
		worker.PrepareUpgrade(log, agentruntime.Inputs{}),
		worker.Recover(log, agentruntime.Inputs{}),
		worker.Retire(log, agentruntime.Inputs{}),
	} {
		if err := task.Do(t.Context()); err != nil {
			t.Fatalf("%s: %v", task.Name(), err)
		}
	}
	if len(changes) != 0 {
		t.Fatal("runtime work that starts no worker reported a node-stack change")
	}

	start := worker.Start(log, agentruntime.Inputs{})
	if start.Name() != "start" {
		t.Fatalf("start task name = %q, want the runtime's own", start.Name())
	}
	if err := start.Do(t.Context()); err != nil || !inner.applied {
		t.Fatalf("start = %v, applied=%v", err, inner.applied)
	}
	if len(changes) != 1 {
		t.Fatal("a worker start did not report a node-stack change")
	}
	<-changes

	if err := worker.Restart(log, agentruntime.Inputs{}).Do(t.Context()); err == nil || !inner.restarted {
		t.Fatalf("restart = %v, restarted=%v; want the runtime's failure", err, inner.restarted)
	}
	if len(changes) != 1 {
		t.Fatal("a failed worker restart did not report a node-stack change")
	}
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
