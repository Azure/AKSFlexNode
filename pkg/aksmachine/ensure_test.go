package aksmachine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
)

func TestEnsureMachineCreateFailure(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		require bool
		wantErr string
	}{
		"best effort ignores create failure": {},
		"required returns create failure": {
			require: true,
			wantErr: "ensure-machine: create machine: boom",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &ensureMachineClient{createErr: errors.New("boom")}
			goal := GoalState{KubernetesVersion: "1.35.1"}
			task := EnsureMachine(client, &goal, tt.require, slog.New(slog.NewTextHandler(io.Discard, nil)))

			err := task.Do(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Do() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Do() error = %v", err)
			}
		})
	}
}

func TestEnsureMachineGetFailure(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		require bool
		wantErr string
	}{
		"best effort ignores get failure": {},
		"required returns get failure": {
			require: true,
			wantErr: "ensure-machine: get machine: boom",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := &ensureMachineClient{getErr: errors.New("boom")}
			goal := GoalState{KubernetesVersion: "1.35.1"}
			task := EnsureMachine(client, &goal, tt.require, slog.New(slog.NewTextHandler(io.Discard, nil)))

			err := task.Do(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Do() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Do() error = %v", err)
			}
		})
	}
}

func TestEnsureMachineCreatesAndAdoptsSettingsVersion(t *testing.T) {
	t.Parallel()

	goal := GoalState{KubernetesVersion: "1.35.1"}
	client := &ensureMachineClient{createResult: &Machine{Goal: GoalState{
		KubernetesVersion: "1.35.1",
		SettingsVersion:   "etag-created",
	}}}
	task := EnsureMachine(client, &goal, true, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := task.Do(context.Background()); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if client.createCalls != 1 {
		t.Fatalf("Create() calls = %d, want 1", client.createCalls)
	}
	if goal.SettingsVersion != "etag-created" {
		t.Fatalf("SettingsVersion = %q, want etag-created", goal.SettingsVersion)
	}
}

func TestEnsureMachineAdoptsExistingSettingsVersionWithoutReplacingLocalGoal(t *testing.T) {
	t.Parallel()

	goal := GoalState{
		KubernetesVersion: "1.35.1",
		MaxPods:           30,
		NodeLabels:        map[string]string{"source": "local"},
		NodeTaints:        []string{"local=true:NoSchedule"},
		KubeletConfig: KubeletConfig{
			ImageGCHighThreshold: 85,
			ImageGCLowThreshold:  80,
		},
	}
	client := &ensureMachineClient{machine: &Machine{Goal: GoalState{
		KubernetesVersion: "1.35.1",
		SettingsVersion:   "etag-42",
		MaxPods:           110,
		NodeLabels:        map[string]string{"source": "remote"},
		NodeTaints:        []string{"remote=true:NoSchedule"},
		KubeletConfig: KubeletConfig{
			ImageGCHighThreshold: 70,
			ImageGCLowThreshold:  60,
		},
	}}}
	task := EnsureMachine(client, &goal, true, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := task.Do(context.Background()); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if client.createCalls != 0 {
		t.Fatalf("Create() calls = %d, want 0", client.createCalls)
	}
	if goal.SettingsVersion != "etag-42" {
		t.Fatalf("SettingsVersion = %q, want etag-42", goal.SettingsVersion)
	}
	if goal.MaxPods != 30 || goal.NodeLabels["source"] != "local" || goal.NodeTaints[0] != "local=true:NoSchedule" {
		t.Fatalf("local goal was replaced by remote settings: %#v", goal)
	}
	if goal.KubeletConfig.ImageGCHighThreshold != 85 || goal.KubeletConfig.ImageGCLowThreshold != 80 {
		t.Fatalf("local kubelet config was replaced by remote settings: %#v", goal.KubeletConfig)
	}
}

func TestEnsureMachineUpdatesMismatchedVersion(t *testing.T) {
	t.Parallel()

	goal := GoalState{KubernetesVersion: "1.35.1"}
	client := &ensureMachineClient{
		machine: &Machine{Goal: GoalState{KubernetesVersion: "1.34.0", SettingsVersion: "etag-old"}},
		createResult: &Machine{Goal: GoalState{
			KubernetesVersion: "1.35.1",
			SettingsVersion:   "etag-new",
		}},
	}
	task := EnsureMachine(client, &goal, true, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := task.Do(context.Background()); err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if client.createCalls != 1 {
		t.Fatalf("Create() calls = %d, want 1", client.createCalls)
	}
	if client.createdGoal.KubernetesVersion != "1.35.1" {
		t.Fatalf("Create() goal = %#v", client.createdGoal)
	}
	if goal.SettingsVersion != "etag-new" {
		t.Fatalf("SettingsVersion = %q, want etag-new", goal.SettingsVersion)
	}
}

func TestEnsureMachineRejectsUnchangedRemoteVersionAfterUpdate(t *testing.T) {
	t.Parallel()

	goal := GoalState{KubernetesVersion: "1.35.1"}
	client := &ensureMachineClient{
		machine: &Machine{Goal: GoalState{KubernetesVersion: "1.34.0", SettingsVersion: "etag-old"}},
		createResult: &Machine{Goal: GoalState{
			KubernetesVersion: "1.34.0",
			SettingsVersion:   "etag-old",
		}},
	}
	task := EnsureMachine(client, &goal, true, slog.New(slog.NewTextHandler(io.Discard, nil)))

	err := task.Do(context.Background())
	if err == nil || !strings.Contains(err.Error(), `AKS machine Kubernetes version "1.34.0" does not match local bootstrap version "1.35.1"`) {
		t.Fatalf("Do() error = %v, want version mismatch", err)
	}
	if goal.SettingsVersion != "" {
		t.Fatalf("SettingsVersion = %q, want empty before a valid Machine response", goal.SettingsVersion)
	}
}

func TestEnsureMachineSKUConflictPrecedesVersionUpdate(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		require bool
		version string
	}{
		{"required", true, "1.35.1"},
		{"required with version drift", true, "1.34.0"},
		{"best effort with version drift", false, "1.34.0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			goal := GoalState{KubernetesVersion: "1.35.1", SKUName: "Edge"}
			client := &ensureMachineClient{machine: &Machine{Goal: GoalState{
				KubernetesVersion: tt.version, SettingsVersion: "original", SKUName: "Edge ",
			}}}
			err := EnsureMachine(client, &goal, tt.require, slog.New(slog.NewTextHandler(&logs, nil))).Do(t.Context())
			if tt.require && (err == nil || !strings.Contains(err.Error(), "vmSize")) {
				t.Fatalf("expected SKU conflict, got %v", err)
			}
			if !tt.require && (err != nil || !strings.Contains(logs.String(), "vmSize")) {
				t.Fatalf("expected logged conflict, got err=%v logs=%s", err, &logs)
			}
			if client.createCalls != 0 || client.skuWrites != 0 || goal.SettingsVersion != "" {
				t.Fatalf("conflict wrote a Machine or adopted settings: creates=%d skuWrites=%d goal=%#v", client.createCalls, client.skuWrites, goal)
			}
		})
	}
}

func TestInstalledMachineSKU(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name        string
		configured  string
		remote      string
		missing     bool
		wantUpdates int
	}{
		{name: "set missing SKU once", configured: "Edge", wantUpdates: 1},
		{name: "equal", configured: "Edge", remote: "Edge"},
		{name: "omitted keeps remote", remote: "Edge"},
		{name: "do not recreate deleted machine", configured: "Edge", missing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := &ensureMachineClient{}
			if !tt.missing {
				client.machine = &Machine{Goal: GoalState{KubernetesVersion: "1.36.0", SettingsVersion: "pending", SKUName: tt.remote}}
			}
			cfg := &config.Config{
				Node: config.NodeConfig{SKUName: tt.configured}, Agent: config.AgentConfig{RequireMachineRegistration: ptr(true)},
			}
			for range 2 {
				if err := EnsureMachineSKU(client, cfg, slog.Default(), nil).Do(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if client.skuWrites != tt.wantUpdates || client.createCalls != 0 {
				t.Fatalf("skuWrites=%d creates=%d; want %d metadata-only updates", client.skuWrites, client.createCalls, tt.wantUpdates)
			}
		})
	}
}

func TestEnsureMachineVerifiesReturnedSKU(t *testing.T) {
	t.Parallel()
	for _, returned := range []string{"", "different"} {
		t.Run("returned="+returned, func(t *testing.T) {
			t.Parallel()
			goal := GoalState{KubernetesVersion: "1.35.1", SKUName: "Edge"}
			client := &ensureMachineClient{createResult: &Machine{Goal: GoalState{
				KubernetesVersion: goal.KubernetesVersion, SettingsVersion: "new", SKUName: returned,
			}}}
			err := EnsureMachine(client, &goal, true, slog.Default()).Do(t.Context())
			if err == nil || !strings.Contains(err.Error(), "vmSize") || goal.SettingsVersion != "" {
				t.Fatalf("accepted unconfirmed SKU: goal=%#v err=%v", goal, err)
			}
		})
	}
}

func TestEnsureMachineRejectsInvalidExistingMachine(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		machine *Machine
		require bool
		wantErr string
	}{
		"best effort preserves local goal after missing settings version": {
			machine: &Machine{Goal: GoalState{KubernetesVersion: "1.35.1"}},
		},
		"required rejects missing settings version": {
			machine: &Machine{Goal: GoalState{KubernetesVersion: "1.35.1"}},
			require: true,
			wantErr: "goal settings version is empty",
		},
		"best effort preserves local goal after nil response": {},
		"required rejects nil response": {
			require: true,
			wantErr: "machine is nil",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			goal := GoalState{KubernetesVersion: "1.35.1", NodeLabels: map[string]string{"source": "local"}}
			client := &ensureMachineClient{machine: tt.machine, getResultSet: true}
			task := EnsureMachine(client, &goal, tt.require, slog.New(slog.NewTextHandler(io.Discard, nil)))

			err := task.Do(t.Context())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Do() error = %v, want containing %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatalf("Do() error = %v", err)
			}
			if goal.SettingsVersion != "" || goal.NodeLabels["source"] != "local" {
				t.Fatalf("local goal changed after invalid response: %#v", goal)
			}
			if client.createCalls != 0 {
				t.Fatalf("Create() calls = %d, want 0", client.createCalls)
			}
		})
	}
}

type ensureMachineClient struct {
	machine      *Machine
	getResultSet bool
	createResult *Machine
	getErr       error
	createErr    error
	createCalls  int
	skuWrites    int
	createdGoal  GoalState
}

func (c *ensureMachineClient) Get(context.Context) (*Machine, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	if c.getResultSet || c.machine != nil {
		return c.machine, nil
	}
	return nil, &NotFoundError{Resource: "machine"}
}

func (c *ensureMachineClient) Create(_ context.Context, goal GoalState) (*Machine, error) {
	c.createCalls++
	c.createdGoal = goal
	if c.createErr != nil {
		return nil, c.createErr
	}
	if c.createResult != nil {
		return c.createResult, nil
	}
	return &Machine{Goal: goal}, nil
}

func (c *ensureMachineClient) PatchStatus(context.Context, Status) error {
	return nil
}

func (c *ensureMachineClient) EnsureSKU(_ context.Context, skuName, _ string) (*Machine, error) {
	c.skuWrites++
	c.machine.Goal.SKUName = skuName
	return c.machine, nil
}

var _ MachineClient = (*ensureMachineClient)(nil)
