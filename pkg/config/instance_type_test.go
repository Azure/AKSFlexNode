package config

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	corev1 "k8s.io/api/core/v1"
)

func TestInstanceTypeValidation(t *testing.T) {
	t.Parallel()

	const key = corev1.LabelInstanceTypeStable
	for _, tc := range []struct {
		name    string
		enabled bool
		labels  map[string]string
		fresh   bool
		wantErr bool
	}{
		{name: "default on fresh install", labels: map[string]string{key: "manual"}, fresh: true},
		{name: "disabled on repave", labels: map[string]string{key: "changed"}},
		{name: "removal", enabled: true, labels: map[string]string{"workload": "edge"}},
		{name: "new manual value", enabled: true, labels: map[string]string{key: "manual"}, fresh: true, wantErr: true},
		{name: "new empty value", enabled: true, labels: map[string]string{key: ""}, fresh: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			original := maps.Clone(tc.labels)
			var lookup func(string) (bool, error)
			if !tc.fresh {
				lookup = func(string) (bool, error) {
					t.Fatal("unexpected worker state lookup")
					return false, nil
				}
			}
			input := NewInstanceTypeInput(tc.labels, tc.enabled)
			err := input.Validate(lookup)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), `remove "node.kubernetes.io/instance-type" from node.labels`) {
					t.Fatalf("expected removal guidance, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(tc.labels, original) {
				t.Fatalf("labels changed from %v to %v", original, tc.labels)
			}
		})
	}
}

func TestInstanceTypeLookupError(t *testing.T) {
	t.Parallel()

	input := NewInstanceTypeInput(map[string]string{corev1.LabelInstanceTypeStable: "manual"}, true)
	want := errors.New("worker state checksum mismatch")
	err := input.Validate(func(string) (bool, error) { return false, want })
	if !errors.Is(err, want) {
		t.Fatalf("expected state error, got %v", err)
	}
}

func TestInstanceTypeMigration(t *testing.T) {
	t.Parallel()

	const key = corev1.LabelInstanceTypeStable
	const manual, detected = "flex-h100-80gb-1x", "flex-a100-80gb-1x"
	labels := map[string]string{key: manual}
	beforeOptIn := NewInstanceTypeInput(labels, false)
	afterOptIn := NewInstanceTypeInput(labels, true)
	delete(labels, key)
	removed := NewInstanceTypeInput(labels, true)
	labels[key] = detected
	registered := &agentconfig.AgentConfig{}
	registered.Kubelet.Labels = labels
	legacy := &agentconfig.AgentConfig{}
	legacy.Kubelet.Labels = map[string]string{key: manual}
	empty := NewInstanceTypeInput(map[string]string{key: ""}, false)

	for _, tc := range []struct {
		name    string
		input   *InstanceTypeInput
		mode    isolation.Mode
		applied *agentconfig.AgentConfig
		nspawn  string
		value   string
		allowed bool
	}{
		{"opting in", beforeOptIn, isolation.ModeNone, legacy, "", manual, true},
		{"changed while opting in", beforeOptIn, isolation.ModeNSpawn, nil, "", "changed", false},
		{"unchanged despite detection", afterOptIn, isolation.ModeContainer, registered, "", manual, true},
		{"changed to detected value", afterOptIn, isolation.ModeContainer, registered, "", detected, false},
		{"unchanged on nspawn", afterOptIn, isolation.ModeNSpawn, nil, detected, manual, true},
		{"removed then reintroduced", removed, isolation.ModeNSpawn, nil, "", manual, false},
		{"detected only", removed, isolation.ModeNone, registered, "", detected, false},
		{"unchanged empty value", empty, isolation.ModeNSpawn, nil, "", "", true},
		{"legacy nspawn without history", nil, isolation.ModeNSpawn, nil, "", manual, true},
		{"legacy nspawn detected only", nil, isolation.ModeNSpawn, nil, detected, detected, false},
		{"legacy native unchanged", nil, isolation.ModeNone, legacy, "", manual, true},
		{"legacy container changed", nil, isolation.ModeContainer, legacy, "", "changed", false},
		{"legacy native absent key", nil, isolation.ModeNone, &agentconfig.AgentConfig{}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			data, err := json.Marshal(tc.input)
			if err != nil {
				t.Fatal(err)
			}
			var previous *InstanceTypeInput
			if err := json.Unmarshal(data, &previous); err != nil {
				t.Fatal(err)
			}
			current := NewInstanceTypeInput(map[string]string{key: tc.value, "workload": "updated"}, true)
			err = current.Validate(func(value string) (bool, error) {
				return previous.AllowsManual(value, tc.mode, tc.applied, tc.nspawn), nil
			})
			if (err == nil) != tc.allowed {
				t.Fatalf("Validate = %v, want allowed=%t", err, tc.allowed)
			}
		})
	}
}
