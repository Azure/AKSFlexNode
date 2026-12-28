package daemon

import (
	"context"
	"log/slog"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	corev1 "k8s.io/api/core/v1"
)

func TestRestartUsesAppliedMachineVersion(t *testing.T) {
	t.Parallel()

	worker := &fakeWorkerRuntime{
		state: &State{
			Isolation:                config.DefaultIsolationMode,
			ActiveMachine:            goalstates.NSpawnMachineKube2,
			AppliedKubernetesVersion: "1.34.0",
		},
	}
	cfg := &config.Config{
		Bootstrap:  config.BootstrapConfig{Isolation: config.DefaultIsolationMode},
		Components: config.ComponentsConfig{Kubernetes: "1.35.0"},
		Node:       config.NodeConfig{Labels: map[string]string{corev1.LabelInstanceTypeStable: "manual"}},
	}
	var resolvedMachine, resolvedVersion string
	h := &machineOperationHandlers{
		log:     slog.New(slog.DiscardHandler),
		runtime: worker,
		state:   worker,
		cfg:     cfg,
		resolve: func(ctx context.Context, log *slog.Logger, resolved *config.Config, machine string) (config.ResolvedMachineGoal, error) {
			resolvedMachine = machine
			resolvedVersion = resolved.Components.Kubernetes
			return fakeResolveMachine(ctx, log, resolved, machine)
		},
	}

	if err := h.restartNode(t.Context()); err != nil {
		t.Fatalf("restartNode: %v", err)
	}
	if resolvedMachine != goalstates.NSpawnMachineKube2 || resolvedVersion != "1.34.0" || !worker.restarted {
		t.Fatalf("resolved machine %q version %q restarted %v", resolvedMachine, resolvedVersion, worker.restarted)
	}
	if cfg.Components.Kubernetes != "1.35.0" {
		t.Fatal("restart mutated the daemon's startup config")
	}
	if got := worker.restartInput.Node.GoalState.NodeStart.Kubelet.NodeLabels[corev1.LabelInstanceTypeStable]; got != "manual" {
		t.Fatalf("restart of a worker predating input tracking changed the manual label to %q", got)
	}
}
