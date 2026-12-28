package config

import (
	"fmt"

	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	corev1 "k8s.io/api/core/v1"
)

// InstanceTypeInput records the operator's choice before registration. A nil
// Manual means the key was absent, not that the label had an empty value.
type InstanceTypeInput struct {
	Manual           *string `json:"manual,omitempty"`
	DetectionEnabled bool    `json:"detectionEnabled,omitempty"`
}

// NewInstanceTypeInput snapshots config even before opt-in. Neither a detected
// value nor a live Node edit is evidence of a previous manual setting.
func NewInstanceTypeInput(labels map[string]string, detectionEnabled bool) *InstanceTypeInput {
	input := &InstanceTypeInput{DetectionEnabled: detectionEnabled}
	if manual, ok := labels[corev1.LabelInstanceTypeStable]; ok {
		input.Manual = &manual
	}
	return input
}

// Validate permits unchanged settings so opting in need not interrupt upgrades.
// At the next registration, detection should win with a warning on conflict,
// without forcing a restart or reconciling live labels.
func (input InstanceTypeInput) Validate(legacy func(string) (bool, error)) error {
	if !input.DetectionEnabled || input.Manual == nil {
		return nil
	}
	if legacy != nil {
		allowed, err := legacy(*input.Manual)
		if err != nil {
			return fmt.Errorf("check node.labels[%q] against applied worker: %w", corev1.LabelInstanceTypeStable, err)
		}
		if allowed {
			return nil
		}
	}
	return fmt.Errorf("remove %q from node.labels when bootstrap.experimental.gpuInstanceType is enabled", corev1.LabelInstanceTypeStable)
}

// AllowsManual checks a valid, previously applied worker. A nil receiver means
// the worker predates input tracking, not that the operator removed the key.
func (input *InstanceTypeInput) AllowsManual(value string, mode isolation.Mode, applied *agentconfig.AgentConfig, nspawnGPUInstanceType string) bool {
	if input != nil {
		return input.Manual != nil && *input.Manual == value
	}
	if nspawnGPUInstanceType != "" {
		return false
	}
	if applied != nil {
		previous, ok := applied.Kubelet.Labels[corev1.LabelInstanceTypeStable]
		return ok && previous == value
	}
	// Older nspawn workers retained no kubelet config. Don't block unrelated
	// upgrades on a value we can't verify and won't use for registration.
	return mode == isolation.ModeNSpawn
}
