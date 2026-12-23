package config

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"runtime"
	"strings"

	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/hostroot"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	// flexNodeBinaryPath is the path to the aks-flex-node binary inside
	// the nspawn rootfs. The start task copies the binary here before
	// starting the kubelet so that exec credential plugins can invoke it.
	flexNodeBinaryPath = "/usr/local/bin/aks-flex-node"

	// hostBinaryRelativePath is the host's aks-flex-node, relative to the host
	// root; see HostBinaryPath.
	hostBinaryRelativePath = "bin/aks-flex-node"

	// NSpawnPreStartUnit and NSpawnPostStartUnit are the template units that
	// run the agent's nspawn-lifecycle phases for a machine, its name the
	// instance. The machines' hooks start them; see ToAgentConfig.
	NSpawnPreStartUnit  = "aks-flex-node-nspawn-pre-start@.service"
	NSpawnPostStartUnit = "aks-flex-node-nspawn-post-start@.service"

	// aksAADServerID is the Azure AD server application ID for AKS.
	aksAADServerID = "6dae42f8-4368-4678-94ff-3960e28e3630"

	// Mark the node as unmanaged by cloud-controller-manager so it is not
	// deleted when it becomes NotReady. See:
	// https://cloud-provider-azure.sigs.k8s.io/topics/cross-resource-group-nodes/#unmanaged-nodes
	managedNodeLabel      = "kubernetes.azure.com/managed"
	agentPoolNodeLabel    = "kubernetes.azure.com/agentpool"
	modeNodeLabel         = "kubernetes.azure.com/mode"
	nodePoolTypeNodeLabel = "kubernetes.azure.com/nodepool-type"
	flexNodePoolType      = "FlexNodes"
	userNodeMode          = "user"
)

// ToAgentConfig converts a FlexNode Config to the shared agent library's
// AgentConfig. The resulting struct can be passed to goalstates.ResolveMachine
// to produce goal states for the nspawn-based bootstrap phases.
//
// cfg must be validated so the API server and CA include any kubeconfig overrides.
func ToAgentConfig(cfg *Config, machineName string) *agentconfig.AgentConfig {
	kubeletConfig := kubeletConfiguration(cfg)

	ac := &agentconfig.AgentConfig{
		Isolation:             string(cfg.Bootstrap.Isolation),
		MachineName:           machineName,
		NodeName:              cfg.Agent.NodeName,
		OCIImage:              cfg.Bootstrap.OCIImage,
		AdditionalHostDevices: cfg.Bootstrap.AdditionalHostDevices,
		AdditionalHostMounts:  cfg.Bootstrap.AdditionalHostMounts,
		Cluster: agentconfig.AgentClusterConfig{
			CaCertBase64: cfg.Node.Kubelet.CACertData,
			ClusterDNS:   cfg.Networking.DNSServiceIP,
			Version:      cfg.Components.Kubernetes,
		},
		Kubelet: agentconfig.AgentKubeletConfig{
			ApiServer:          cfg.APIServerURL(),
			ConfigDir:          cfg.Node.Kubelet.ConfigDir,
			NodeIP:             cfg.Node.Kubelet.NodeIP,
			Labels:             kubeletNodeLabels(cfg),
			RegisterWithTaints: cfg.Node.Taints,
			Configuration:      kubeletConfig,
		},
		CRI: agentconfig.CRIConfig{
			Containerd: agentconfig.ContainerdConfig{
				Version:      cfg.Components.Containerd,
				SandboxImage: cfg.Components.SandboxImage,
			},
			Runc: agentconfig.RuncConfig{
				Version: cfg.Components.Runc,
			},
		},
		CNI: agentconfig.CNIConfig{
			PluginVersion: cfg.Networking.CNIVersion,
		},
	}

	if experimental := cfg.Bootstrap.Experimental; experimental != nil {
		ac.Experimental = &agentconfig.ExperimentalConfig{
			ContainerIsolation: experimental.ContainerIsolation,
		}
	}

	if profile := cfg.Networking.LocalDNS; profile != nil {
		corefile, _ := profile.CorefileTemplate() // Config validation runs before adaptation.
		ac.LocalDNS = &agentconfig.AgentLocalDNSConfig{
			Enabled:          profile.Enabled(),
			RequiredPlugins:  []string{"log", "nsid"},
			CorefileTemplate: corefile,
		}
	}

	if provider := cfg.Node.Kubelet.ImageCredentialProvider; provider != nil {
		ac.Kubelet.ImageCredentialProvider = &agentconfig.ImageCredentialProvider{
			ConfigPath: provider.ConfigPath,
			BinDir:     provider.BinDir,
		}
	}

	if cfg.Bootstrap.OfflineArtifacts.Source != "" {
		ac.OfflineArtifacts = &agentconfig.AgentOfflineArtifacts{
			Source: cfg.Bootstrap.OfflineArtifacts.Source,
		}
	}

	if cfg.Components.Gantry != nil {
		ac.Gantry = &agentconfig.GantryConfig{
			Disabled: cfg.Components.Gantry.Disabled,
		}
	}

	ac.NSpawnLifecycle = nspawnLifecycleHooks()

	credentialCommand := flexNodeBinaryPath
	if cfg.Bootstrap.Isolation == isolation.ModeNone {
		credentialCommand = filepath.Join(hostroot.Path, hostBinaryRelativePath)
	}

	if cfg.UsesKubeconfigCredentials() {
		ac.Kubelet.KubeconfigData = []byte(cfg.Node.Kubelet.KubeconfigData)
		return ac
	}

	switch {
	case cfg.IsBootstrapTokenConfigured():
		ac.Kubelet.Auth.BootstrapToken = cfg.Azure.BootstrapToken.Token

	case cfg.IsSPConfigured():
		env := map[string]string{
			"AAD_LOGIN_METHOD":                "spn",
			"AAD_SERVICE_PRINCIPAL_CLIENT_ID": cfg.Azure.ServicePrincipal.ClientID,
			"AZURE_TENANT_ID":                 cfg.Azure.ServicePrincipal.TenantID,
		}
		if cfg.Azure.ServicePrincipal.clientCertificateData() != "" {
			ac.Kubelet.Auth.ExecCredential = buildExecCredential(
				credentialCommand, env,
				"--client-certificate-file",
				cfg.Azure.ServicePrincipal.ClientSecretFile,
			)
		} else {
			env["AAD_SERVICE_PRINCIPAL_CLIENT_SECRET"] = cfg.Azure.ServicePrincipal.ClientSecret
			ac.Kubelet.Auth.ExecCredential = buildExecCredential(credentialCommand, env)
		}

	case cfg.IsMIConfigured():
		env := map[string]string{
			"AAD_LOGIN_METHOD": "msi",
		}
		if cfg.Azure.ManagedIdentity != nil && cfg.Azure.ManagedIdentity.ClientID != "" {
			env["AZURE_CLIENT_ID"] = cfg.Azure.ManagedIdentity.ClientID
		}
		ac.Kubelet.Auth.ExecCredential = buildExecCredential(credentialCommand, env)
	}

	return ac
}

// nspawnLifecycleHooks returns the commands the machines' hooks run at every
// start of a machine, in place of the lifecycle helper unbounded would copy
// onto the host. They start the agent's template units, which run the current
// agent's nspawn-lifecycle phase for the machine, %i, and fail the hook if it
// fails. Starting a unit, rather than running the agent, leaves how the agent
// runs to the units: the agent writes them, and converges them as it changes.
func nspawnLifecycleHooks() *agentconfig.NSpawnLifecycleConfig {
	start := func(template string) string {
		return "/usr/bin/systemctl start " + strings.Replace(template, "@.", "@%i.", 1)
	}

	return &agentconfig.NSpawnLifecycleConfig{
		PreStartCommand:  start(NSpawnPreStartUnit),
		PostStartCommand: start(NSpawnPostStartUnit),
	}
}

func kubeletConfiguration(cfg *Config) map[string]any {
	maxPods := cfg.Node.MaxPods
	if maxPods == 0 {
		maxPods = defaultMaxPods
	}

	serverTLSBootstrap := cfg.Node.Kubelet.ServerTLSBootstrap
	configuration := map[string]any{
		"maxPods":                     maxPods,
		"systemReserved":              systemReservedOrDefault(cfg),
		"kubeReserved":                kubeReservedOrDefault(cfg, maxPods),
		"serverTLSBootstrap":          serverTLSBootstrap == nil || *serverTLSBootstrap,
		"imageGCHighThresholdPercent": cfg.Node.Kubelet.ImageGCHighThreshold,
		"imageGCLowThresholdPercent":  cfg.Node.Kubelet.ImageGCLowThreshold,
		"logging": map[string]any{
			"verbosity": cfg.Node.Kubelet.Verbosity,
		},
	}
	if cfg.Node.Kubelet.ExperimentalSettings == nil {
		return configuration
	}

	// The SDK's JSON-shaped clone keeps the overlay independent of the loaded config.
	extra := (&agentconfig.AgentConfig{Kubelet: agentconfig.AgentKubeletConfig{
		Configuration: cfg.Node.Kubelet.ExperimentalSettings,
	}}).DeepCopy().Kubelet.Configuration
	mergeKubeletConfiguration(extra, configuration)
	return extra
}

// Typed fields take precedence, while untyped sibling fields survive nested merges.
func mergeKubeletConfiguration(extra, typed map[string]any) {
	for key, value := range typed {
		if nested, ok := extra[key].(map[string]any); ok {
			switch fields := value.(type) {
			case map[string]any:
				mergeKubeletConfiguration(nested, fields)
				value = nested
			case map[string]string:
				for name, reservation := range fields {
					nested[name] = reservation
				}
				value = nested
			}
		}
		extra[key] = value
	}
}

// systemReservedOrDefault returns the configured system reservation, or the
// AKS default of zero CPU and memory when it is not overridden.
func systemReservedOrDefault(cfg *Config) map[string]string {
	if systemReserved := maps.Clone(cfg.Node.Kubelet.SystemReserved); systemReserved != nil {
		return systemReserved
	}

	return map[string]string{"cpu": "0", "memory": "0"}
}

// kubeReservedOrDefault returns the configured kube reservation, or the AKS
// defaults computed from the host resources and pod density.
func kubeReservedOrDefault(cfg *Config, maxPods int) map[string]string {
	if kubeReserved := maps.Clone(cfg.Node.Kubelet.KubeReserved); kubeReserved != nil {
		return kubeReserved
	}

	return defaultKubeReserved(runtime.NumCPU(), hostTotalMemoryMi(), maxPods)
}

func kubeletNodeLabels(cfg *Config) map[string]string {
	labels := maps.Clone(cfg.Node.Labels)
	if labels == nil {
		labels = make(map[string]string)
	}

	// Keep AKS-owned labels out of the custom labels sent in the Machine goal.
	labels[managedNodeLabel] = "false"
	labels[agentPoolNodeLabel] = cfg.Azure.TargetAgentPoolName
	labels[modeNodeLabel] = userNodeMode
	labels[nodePoolTypeNodeLabel] = flexNodePoolType
	return labels
}

// ResolvedMachineGoal keeps the SDK configuration, execution goal, and image
// staging from the same resolution together.
type ResolvedMachineGoal struct {
	AgentConfig            *agentconfig.AgentConfig
	GoalState              *goalstates.MachineGoalState
	ContainerImageArchives *goalstates.ContainerImageArchiveStaging
	DetectGPUInstanceType  bool
}

// ResolveMachineGoalState converts FlexNode config to the shared agent config
// and resolves the nspawn machine goal state. Bootstrap and preflight both use
// this helper so preflight validates the same sources that bootstrap consumes.
func ResolveMachineGoalState(ctx context.Context, log *slog.Logger, cfg *Config, machineName string) (ResolvedMachineGoal, error) {
	agentCfg := ToAgentConfig(cfg, machineName)
	downloads, containerImageArchives, err := goalstates.ResolveDownloadOverridesWithOfflineArtifacts(ctx, agentCfg, nil)
	if err != nil {
		return ResolvedMachineGoal{}, fmt.Errorf("resolve download overrides: %w", err)
	}
	gs, err := goalstates.ResolveMachine(log, agentCfg, machineName, downloads)
	if err != nil {
		return ResolvedMachineGoal{}, fmt.Errorf("resolve machine goal state: %w", err)
	}

	return ResolvedMachineGoal{
		AgentConfig:            agentCfg,
		GoalState:              gs,
		ContainerImageArchives: containerImageArchives,
		DetectGPUInstanceType:  cfg.DetectGPUInstanceType(),
	}, nil
}

// HostBinaryPath returns the host's aks-flex-node, under the resolved host
// root: on an installed host, the managed link to aks-flex-node-current, and
// before the binary layout exists, the plain copy start makes. Clients that run
// on the host, rather than the kubelet inside the machine, invoke the exec
// credential plugin through it.
func HostBinaryPath() string {
	return filepath.Join(hostroot.Resolve(), hostBinaryRelativePath)
}

// IsHostBinaryPath reports whether path names the host's aks-flex-node: as HostBinaryPath
// resolves it, or as an operator writes it, under hostroot.Path, such as in an embedded
// kubeconfig's exec command.
func IsHostBinaryPath(path string) bool {
	path = filepath.Clean(path)
	return path == HostBinaryPath() || path == filepath.Join(hostroot.Path, hostBinaryRelativePath)
}

// buildExecCredential creates an ExecConfig that invokes the aks-flex-node
// binary as a credential plugin. The binary's `token kubelogin` subcommand
// uses kubelogin to obtain an Azure AD token for the AKS API server.
func buildExecCredential(command string, env map[string]string, args ...string) *clientcmdapi.ExecConfig {
	execEnv := make([]clientcmdapi.ExecEnvVar, 0, len(env))
	for k, v := range env {
		execEnv = append(execEnv, clientcmdapi.ExecEnvVar{Name: k, Value: v})
	}
	execArgs := append([]string{"token", "kubelogin", "--server-id", aksAADServerID}, args...)

	return &clientcmdapi.ExecConfig{
		APIVersion:         "client.authentication.k8s.io/v1",
		Command:            command,
		Args:               execArgs,
		Env:                execEnv,
		InteractiveMode:    clientcmdapi.NeverExecInteractiveMode,
		ProvideClusterInfo: false,
	}
}
