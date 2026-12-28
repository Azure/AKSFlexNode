package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/aksmachine"
	"github.com/Azure/AKSFlexNode/pkg/config"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	corev1 "k8s.io/api/core/v1"
)

func TestLoadWorkerConfigInstanceType(t *testing.T) {
	t.Parallel()

	const key = corev1.LabelInstanceTypeStable
	const enabled = `{"experimental":{"gpuInstanceType":true}}`
	const manual = `{"workload":"edge","node.kubernetes.io/instance-type":"manual"}`
	const removed = `{"workload":"edge"}`
	previous := config.NewInstanceTypeInput(map[string]string{key: "manual"}, false)
	for _, tc := range []struct {
		name      string
		bootstrap string
		labels    string
		state     *State
		reject    bool
	}{
		{"default template", `{}`, manual, nil, false},
		{"disabled template", `{"experimental":{"gpuInstanceType":false}}`, manual, nil, false},
		{"new override", enabled, manual, nil, true},
		{"incomplete worker", enabled, manual, &State{InstanceTypeInput: previous}, true},
		{"legacy nspawn", enabled, manual, &State{ActiveMachine: "kube1"}, false},
		{"detected only", enabled, manual, &State{ActiveMachine: "kube1", NSpawnGPUInstanceType: "manual"}, true},
		{"opt in", enabled, manual, &State{ActiveMachine: "kube1", InstanceTypeInput: previous}, false},
		{"changed override", enabled, `{"node.kubernetes.io/instance-type":"other"}`, &State{ActiveMachine: "kube1", InstanceTypeInput: previous}, true},
		{"removal", enabled, removed, &State{ActiveMachine: "kube1", InstanceTypeInput: previous}, false},
		{"reintroduced", enabled, manual, &State{ActiveMachine: "kube1", InstanceTypeInput: config.NewInstanceTypeInput(nil, true)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			writeActivationConfig(t, path, `{"bootstrap":`+tc.bootstrap+`,"components":{"kubernetes":"1.35.0"},"node":{"labels":`+tc.labels+`}}`)
			store, err := newFileStateStore(filepath.Join(dir, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.state != nil {
				if err := store.Save(t.Context(), tc.state); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := loadWorkerConfig(t.Context(), path, store)
			if tc.reject {
				if err == nil || !strings.Contains(err.Error(), `remove "`+key+`" from node.labels`) {
					t.Fatalf("expected removal guidance, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			goal, err := aksmachine.GoalStateFromConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"workload": "edge"}
			if tc.bootstrap != enabled {
				want[key] = "manual"
			}
			if !maps.Equal(goal.NodeLabels, want) || cfg.DetectGPUInstanceType() != (tc.bootstrap == enabled) {
				t.Fatalf("Machine labels = %v, detection = %t", goal.NodeLabels, cfg.DetectGPUInstanceType())
			}
			if tc.labels == manual && cfg.Node.Labels[key] != "manual" {
				t.Fatal("Machine goal mutated the manual registration input")
			}
		})
	}
}

func TestInstanceTypeLookupRequiresValidStateOnlyForOverrides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	statePath := filepath.Join(dir, "state.json")
	store, err := newFileStateStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const labels = `"node":{"labels":{"node.kubernetes.io/instance-type":""}}`
	const optIn = `"bootstrap":{"experimental":{"gpuInstanceType":true}}`
	for _, data := range []string{`{` + labels + `}`, `{` + optIn + `}`} {
		writeActivationConfig(t, path, data)
		if _, err := loadWorkerConfig(t.Context(), path, store); err != nil {
			t.Fatal(err)
		}
	}
	writeActivationConfig(t, path, `{`+optIn+`,`+labels+`}`)
	if _, err := loadWorkerConfig(t.Context(), path, store); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing checksum, got %v", err)
	}
}

func TestWorkerInstanceTypeLifecycle(t *testing.T) {
	t.Parallel()

	const key = corev1.LabelInstanceTypeStable
	const sku = "flex-h100-80gb-8x"
	for _, tc := range []struct {
		name    string
		mode    isolation.Mode
		enabled bool
		manual  string
		want    string
	}{
		{"manual by default", isolation.ModeNSpawn, false, "manual", "manual"},
		{"no label by default", isolation.ModeNSpawn, false, "", ""},
		{"no manual input", isolation.ModeNone, true, "", sku},
		{"conflicting manual input", isolation.ModeNSpawn, true, "manual", sku},
		{"matching manual input", isolation.ModeContainer, true, sku, sku},
		{"failed probe", isolation.ModeNSpawn, true, "manual", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			cfg := &config.Config{Bootstrap: config.BootstrapConfig{Isolation: tc.mode}}
			cfg.Bootstrap.Experimental = &config.ExperimentalConfig{GPUInstanceType: tc.enabled}
			cfg.Node.Labels = map[string]string{"workload": "edge"}
			if tc.manual != "" {
				cfg.Node.Labels[key] = tc.manual
			}
			state := SeededState(aksmachine.GoalState{})
			if tc.mode == isolation.ModeNSpawn && tc.enabled {
				previous := &State{InstanceTypeInput: config.NewInstanceTypeInput(nil, true), NSpawnGPUInstanceType: "previous"}
				state = nextAppliedState(previous, aksmachine.GoalState{}, &activeMachine{Name: "kube2"})
			}
			state.Isolation = tc.mode
			resolved, err := fakeResolveMachine(ctx, log, cfg, state.ActiveMachine)
			if err != nil {
				t.Fatal(err)
			}
			node := resolved.GoalState.NodeStart
			node.Nvidia.Required = true
			want := maps.Clone(node.Kubelet.NodeLabels)
			if tc.want == "" {
				delete(want, key)
			} else {
				want[key] = tc.want
			}
			probed := false
			detect := func(context.Context, goalstates.NvidiaHost) (string, error) {
				if probed || !tc.enabled {
					t.Fatal("unexpected probe")
				}
				probed = true
				if tc.want == "" {
					return "", errors.New("no inventory")
				}
				return sku, nil
			}
			state.prepareWorkerConfig(ctx, log, resolved, detect)
			state.prepareWorkerConfig(ctx, log, resolved, detect)
			if probed != tc.enabled || strings.Contains(logs.String(), "no inventory") != (tc.enabled && tc.want == "") {
				t.Fatalf("probed = %t, logs = %s", probed, logs.String())
			}
			if !maps.Equal(node.Kubelet.NodeLabels, want) || !maps.Equal(resolved.AgentConfig.Kubelet.Labels, want) || cfg.Node.Labels[key] != tc.manual {
				t.Fatalf("registration labels = %v, SDK labels = %v, config = %v", node.Kubelet.NodeLabels, resolved.AgentConfig.Kubelet.Labels, cfg.Node.Labels)
			}
			if strings.Contains(logs.String(), "ignoring legacy") != (tc.enabled && tc.manual != "" && tc.manual != tc.want) {
				t.Fatalf("unexpected conflict warnings: %s", logs.String())
			}
			store, err := newFileStateStore(filepath.Join(t.TempDir(), "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Save(ctx, state); err != nil {
				t.Fatal(err)
			}
			applied, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(applied.InstanceTypeInput, config.NewInstanceTypeInput(cfg.Node.Labels, tc.enabled)) {
				t.Fatalf("saved input = %+v", applied.InstanceTypeInput)
			}
			active, err := registryAuthActive(ctx, cfg, store)
			if err != nil || !maps.Equal(active.Config.Kubelet.Labels, want) {
				t.Fatalf("registry auth lost registration labels: %v", err)
			}
			worker := &fakeWorkerRuntime{}
			h := machineOperationHandlers{cfg: cfg, state: store, runtime: worker, log: log, resolve: fakeResolveMachine}
			if err := h.restartNode(ctx); err != nil {
				t.Fatal(err)
			}
			restarted := worker.restartInput.Node
			if tc.mode == isolation.ModeNSpawn {
				if applied.NodeConfig != nil || !maps.Equal(restarted.GoalState.NodeStart.Kubelet.NodeLabels, want) {
					t.Fatal("nspawn restart did not rebuild the applied labels")
				}
			} else if !maps.Equal(restarted.Config.Kubelet.Labels, want) {
				t.Fatal("restart lost applied labels")
			}
		})
	}
}

func TestContainerizedAgentModeValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		mode          isolation.Mode
		containerized bool
		wantErr       bool
	}{
		{
			name:          "containerized nspawn",
			mode:          isolation.ModeNSpawn,
			containerized: true,
		},
		{
			name:          "containerized none",
			mode:          isolation.ModeNone,
			containerized: true,
			wantErr:       true,
		},
		{
			name:          "containerized OCI",
			mode:          isolation.ModeContainer,
			containerized: true,
			wantErr:       true,
		},
		{
			name: "host OCI",
			mode: isolation.ModeContainer,
		},
		{
			name: "host none",
			mode: isolation.ModeNone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if err := ValidateAgentDeployment(tc.mode, tc.containerized); (err != nil) != tc.wantErr {
				t.Fatalf("validation = %v", err)
			}
		})
	}
}

func TestValidateWorkerBootstrapRejectsIncompatibleDeployment(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		mode          isolation.Mode
		applied       *State
		containerized bool
		want          string
	}{
		{
			name:    "wrong applied mode",
			mode:    isolation.ModeContainer,
			applied: &State{Isolation: isolation.ModeNSpawn},
			want:    "isolation change requires reset",
		},
		{
			name:          "containerized agent",
			mode:          isolation.ModeContainer,
			containerized: true,
			want:          "containerized agent does not yet support",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &config.Config{
				Bootstrap: config.BootstrapConfig{
					Isolation: tc.mode,
				},
			}
			err := ValidateWorkerBootstrap(cfg, tc.applied, tc.containerized)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validation error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOCIStateLoadRejectsInvalidAppliedConfiguration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		slot   string
		config *agentconfig.AgentConfig
	}{
		{
			name: "invalid slot",
			slot: "kube3",
			config: &agentconfig.AgentConfig{
				Isolation: string(isolation.ModeContainer),
			},
		},
		{
			name: "missing config",
			slot: "kube1",
		},
		{
			name: "wrong config mode",
			slot: "kube2",
			config: &agentconfig.AgentConfig{
				Isolation: string(isolation.ModeNone),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store, err := newFileStateStore(filepath.Join(t.TempDir(), "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			applied := &State{
				Isolation:     isolation.ModeContainer,
				ActiveMachine: tc.slot,
				NodeConfig:    tc.config,
			}
			if err := store.Save(t.Context(), applied); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Load(t.Context()); err == nil || !strings.Contains(err.Error(), "applied OCI worker has invalid slot or runtime configuration") {
				t.Fatalf("load error = %v", err)
			}
		})
	}
}

func TestBootstrapStateSelectsInstalledWorker(t *testing.T) {
	t.Parallel()

	seed := &State{ActiveMachine: "kube1"}
	cfg := &config.Config{
		Agent: config.AgentConfig{NodeName: "node1"},
		Azure: config.AzureConfig{
			BootstrapToken: &config.BootstrapTokenConfig{Token: "abcdef.0123456789abcdef"},
		},
	}
	installed := &State{ActiveMachine: "kube1", NodeConfig: config.ToAgentConfig(cfg, "kube1")}
	alternate := &State{ActiveMachine: "kube2", NodeConfig: config.ToAgentConfig(cfg, "kube2")}
	for _, tc := range []struct {
		name    string
		mode    isolation.Mode
		applied *State
		want    *State
		reapply bool
		wantErr bool
	}{
		{
			name: "first install",
			mode: isolation.ModeNone,
			want: seed,
		},
		{
			name:    "none reapply",
			mode:    isolation.ModeNone,
			applied: installed,
			want:    installed,
			reapply: true,
		},
		{
			name:    "OCI alternate slot",
			mode:    isolation.ModeContainer,
			applied: alternate,
			want:    alternate,
			reapply: true,
		},
		{
			name:    "nspawn keeps bootstrap behavior",
			mode:    isolation.ModeNSpawn,
			applied: installed,
			want:    seed,
		},
		{
			name:    "missing applied config",
			mode:    isolation.ModeNone,
			applied: &State{ActiveMachine: "kube1"},
			wantErr: true,
		},
		{
			name:    "unknown isolation",
			mode:    "unknown",
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			candidate := cfg.DeepCopy()
			candidate.Bootstrap.Isolation = tc.mode
			got, reapply, err := BootstrapState(tc.applied, seed, candidate)
			if (err != nil) != tc.wantErr || got != tc.want || reapply != tc.reapply {
				t.Fatalf("selection = %p, %t, %v; want %p, %t", got, reapply, err, tc.want, tc.reapply)
			}
		})
	}
}

func TestNoneRestartUsesAppliedConfigurationWithoutResolvingDrift(t *testing.T) {
	t.Parallel()

	applied := &agentconfig.AgentConfig{
		Isolation: string(isolation.ModeNone),
		Cluster:   agentconfig.AgentClusterConfig{Version: "1.34.0"},
	}
	worker := &fakeWorkerRuntime{}
	h := &machineOperationHandlers{
		log:     slog.New(slog.DiscardHandler),
		runtime: worker,
		state: &testStateStore{
			state: &State{
				Isolation:     isolation.ModeNone,
				ActiveMachine: "kube1",
				NodeConfig:    applied,
			},
		},
		cfg: &config.Config{
			Components: config.ComponentsConfig{Kubernetes: "1.35.0"},
		},
		resolve: func(context.Context, *slog.Logger, *config.Config, string) (config.ResolvedMachineGoal, error) {
			t.Fatal("resolved caller configuration for none restart")
			return config.ResolvedMachineGoal{}, nil
		},
	}
	if err := h.restartNode(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !worker.restarted || worker.restartInput.Node.Config != applied {
		t.Fatal("restart did not use the installed SDK configuration")
	}
}
