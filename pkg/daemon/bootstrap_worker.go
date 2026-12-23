package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentdeployment"
	"github.com/Azure/AKSFlexNode/pkg/internal/gpu"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	corev1 "k8s.io/api/core/v1"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// PrepareWorkerConfig captures a fresh bootstrap or repave after host discovery.
// Detection affects kubelet registration only, not the earlier Machine PUT.
func (s *State) PrepareWorkerConfig(ctx context.Context, log *slog.Logger, resolved config.ResolvedMachineGoal) {
	s.prepareWorkerConfig(ctx, log, resolved, detectGPUInstanceType)
}

func detectGPUInstanceType(ctx context.Context, host goalstates.NvidiaHost) (string, error) {
	if agentdeployment.Containerized() {
		return "", fmt.Errorf("agent container may only see a subset of host GPUs")
	}
	inventory, err := gpu.Query(ctx, host.NvidiaSMIPath, host.GPUDevicePaths)
	if err != nil {
		return "", err
	}
	return inventory.InstanceType(ctx)
}

func (s *State) prepareWorkerConfig(ctx context.Context, log *slog.Logger, resolved config.ResolvedMachineGoal, detect func(context.Context, goalstates.NvidiaHost) (string, error)) {
	// A retry must not mistake detected output for manual input. Each repave
	// starts with a new State, so it always gets a fresh probe.
	if s.InstanceTypeInput != nil {
		return
	}
	labels := resolved.AgentConfig.Kubelet.Labels
	s.InstanceTypeInput = config.NewInstanceTypeInput(labels, resolved.DetectGPUInstanceType)
	if resolved.DetectGPUInstanceType {
		node := resolved.GoalState.NodeStart
		var sku string
		if node.Nvidia.Required {
			detected, err := detect(ctx, node.Nvidia)
			if err != nil {
				log.Warn("skipping GPU instance type", "error", err)
			} else {
				sku = detected
			}
		}
		if manual := s.InstanceTypeInput.Manual; manual != nil && (sku == "" || *manual != sku) {
			log.Warn("ignoring legacy instance type at registration; remove it from node.labels",
				"label", corev1.LabelInstanceTypeStable, "detectedInstanceType", sku)
		}
		setDetectedInstanceType(labels, sku)
		setDetectedInstanceType(node.Kubelet.NodeLabels, sku)
		if s.Isolation == isolation.ModeNSpawn {
			s.NSpawnGPUInstanceType = sku
		}
	}
	if s.Isolation == isolation.ModeNone || s.Isolation == isolation.ModeContainer {
		s.NodeConfig = resolved.AgentConfig.DeepCopy()
	}
}

func (s *State) restoreNSpawnInstanceType(labels map[string]string) {
	if s.NSpawnGPUInstanceType != "" || (s.InstanceTypeInput != nil && s.InstanceTypeInput.DetectionEnabled) {
		setDetectedInstanceType(labels, s.NSpawnGPUInstanceType)
	}
}

func setDetectedInstanceType(labels map[string]string, sku string) {
	// Failed detection must not fall back to a potentially misleading label.
	if sku == "" {
		delete(labels, corev1.LabelInstanceTypeStable)
	} else {
		labels[corev1.LabelInstanceTypeStable] = sku
	}
}

// ValidateAgentDeployment checks the worker and agent deployment combination.
func ValidateAgentDeployment(mode isolation.Mode, containerized bool) error {
	if containerized && mode != isolation.ModeNSpawn {
		return fmt.Errorf("containerized agent does not yet support %s workers; use a host-installed agent", mode)
	}
	return nil
}

// ValidateWorkerBootstrap checks deployment compatibility and applied isolation.
func ValidateWorkerBootstrap(cfg *config.Config, applied *State, containerized bool) error {
	if err := ValidateAgentDeployment(cfg.Bootstrap.Isolation, containerized); err != nil {
		return err
	}
	if applied != nil && applied.Isolation != cfg.Bootstrap.Isolation {
		return fmt.Errorf("worker isolation change requires reset")
	}

	return nil
}

// BootstrapState selects the installed worker for a none/OCI reapply.
// Nspawn retains its existing bootstrap behavior.
func BootstrapState(applied, seeded *State, cfg *config.Config) (*State, bool, error) {
	switch cfg.Bootstrap.Isolation {
	case isolation.ModeNSpawn, isolation.ModeNone, isolation.ModeContainer:
	default:
		return nil, false, fmt.Errorf("unsupported worker isolation %q", cfg.Bootstrap.Isolation)
	}
	if applied == nil || cfg.Bootstrap.Isolation == isolation.ModeNSpawn {
		return seeded, false, nil
	}
	if !validActiveMachine(applied.ActiveMachine) || applied.NodeConfig == nil {
		return nil, false, fmt.Errorf("applied worker configuration is incomplete")
	}
	if err := validateReapplyIdentity(cfg, applied); err != nil {
		return nil, false, err
	}
	return applied, true, nil
}

func validateReapplyIdentity(cfg *config.Config, applied *State) error {
	installed := applied.NodeConfig
	candidate := config.ToAgentConfig(cfg, applied.ActiveMachine)
	if installed.NodeName != candidate.NodeName {
		return fmt.Errorf("reapply node name differs from the installed worker; reset is required")
	}
	if strings.TrimRight(installed.Kubelet.ApiServer, "/") != strings.TrimRight(candidate.Kubelet.ApiServer, "/") ||
		installed.Cluster.CaCertBase64 != candidate.Cluster.CaCertBase64 {
		return fmt.Errorf("reapply cluster endpoint or CA differs from the installed worker; reset is required")
	}
	if !sameWorkerAuth(installed.Kubelet, candidate.Kubelet) {
		return fmt.Errorf("reapply worker authentication differs from the installed worker; reset is required")
	}
	return nil
}

func sameWorkerAuth(installed, candidate agentconfig.AgentKubeletConfig) bool {
	switch {
	case len(installed.KubeconfigData) > 0:
		return bytes.Equal(installed.KubeconfigData, candidate.KubeconfigData)
	case installed.Auth.BootstrapToken != "":
		// Bootstrap tokens are short-lived and may have been refreshed on repave.
		return candidate.Auth.BootstrapToken != "" && len(candidate.KubeconfigData) == 0
	case installed.Auth.ExecCredential != nil && candidate.Auth.ExecCredential != nil:
		old, next := installed.Auth.ExecCredential, candidate.Auth.ExecCredential
		return old.Command == next.Command && slices.Equal(old.Args, next.Args) && maps.Equal(execIdentity(old.Env), execIdentity(next.Env))
	default:
		return false
	}
}

func execIdentity(env []clientcmdapi.ExecEnvVar) map[string]string {
	identity := make(map[string]string)
	for _, entry := range env {
		switch entry.Name {
		case "AAD_LOGIN_METHOD", "AAD_SERVICE_PRINCIPAL_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_CLIENT_ID":
			identity[entry.Name] = entry.Value
		}
	}
	return identity
}
