package config

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"

	"github.com/Azure/AKSFlexNode/pkg/logger"
	agentconfig "github.com/Azure/unbounded/pkg/agent/config"
	"github.com/Azure/unbounded/pkg/agent/hostroot"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/transport"
)

const (
	// ConfigDir is the base directory for AKS Flex Node configuration files
	// installed on the host.
	ConfigDir = "/etc/aks-flex-node"

	// Default configuration values
	DefaultLogDir                   = "/var/log/aks-flex-node"
	defaultLogLevel                 = "info"
	defaultMachineClientMode        = MachineClientModeARM
	defaultMachineOperationMode     = "auto"
	defaultMachineReconcileInterval = 10 * time.Minute
	defaultMaxPods                  = 110
	defaultTargetAgentPoolName      = "aksflexnodes"

	// DefaultIsolationMode preserves nspawn when legacy configuration omits isolation.
	DefaultIsolationMode = isolation.ModeNSpawn

	// Machine client modes.
	MachineClientModeARM       = "arm"
	MachineClientModeInCluster = "in-cluster"

	// DefaultResourceManagerEndpointURL is the public Azure Resource Manager
	// endpoint used when azure.resourceManagerEndpoint is omitted.
	DefaultResourceManagerEndpointURL = "https://management.azure.com"

	// DefaultResourceManagerAudience is the public Azure Resource Manager token
	// audience used by Azure SDK for Go's ARM pipeline.
	DefaultResourceManagerAudience = "https://management.azure.com"

	// DefaultResourceManagerTokenScope is the OAuth scope for public Azure
	// Resource Manager tokens.
	DefaultResourceManagerTokenScope = DefaultResourceManagerAudience + "/.default"
)

// Config represents the complete agent configuration structure.
// It contains Azure-specific settings and agent operational settings.
type Config struct {
	Azure       AzureConfig       `json:"azure"`
	Agent       AgentConfig       `json:"agent"`
	Components  ComponentsConfig  `json:"components"`
	Bootstrap   BootstrapConfig   `json:"bootstrap"`
	Networking  NetworkingConfig  `json:"networking"`
	Node        NodeConfig        `json:"node"`
	Npd         NPDConfig         `json:"npd"`
	HostRouting HostRoutingConfig `json:"hostRouting"`
}

// AzureConfig holds Azure-specific configuration required for connecting to Azure services.
type AzureConfig struct {
	SubscriptionID             string                  `json:"subscriptionId"`                    // Azure subscription ID; defaults from targetCluster.resourceId when omitted
	TenantID                   string                  `json:"tenantId"`                          // Azure tenant ID
	Cloud                      string                  `json:"cloud,omitempty"`                   // Optional Azure cloud label used when resourceManagerEndpoint is omitted
	ResourceManagerEndpointURL string                  `json:"resourceManagerEndpoint,omitempty"` // Azure Resource Manager endpoint; defaults to https://management.azure.com
	ServicePrincipal           *ServicePrincipalConfig `json:"servicePrincipal,omitempty"`        // Optional service principal authentication
	ManagedIdentity            *ManagedIdentityConfig  `json:"managedIdentity,omitempty"`         // Optional managed identity authentication
	BootstrapToken             *BootstrapTokenConfig   `json:"bootstrapToken,omitempty"`          // Optional bootstrap token authentication
	Arc                        *ArcConfig              `json:"arc"`                               // Azure Arc machine configuration
	TargetCluster              *TargetClusterConfig    `json:"targetCluster"`                     // Target AKS cluster configuration
	TargetAgentPoolName        string                  `json:"targetAgentPoolName"`               // Target AKS agent pool for FlexNode machines
}

// ServicePrincipalConfig holds Azure service principal authentication configuration.
// When provided, service principal authentication will be used instead of Azure CLI.
type ServicePrincipalConfig struct {
	TenantID             string `json:"tenantId"`                   // Azure AD tenant ID
	ClientID             string `json:"clientId"`                   // Azure AD application (client) ID
	ClientSecret         string `json:"clientSecret,omitempty"`     // Azure AD application client secret
	ClientSecretFile     string `json:"clientSecretFile,omitempty"` // File containing an Azure AD application client secret or certificate
	clientCertificatePEM string
}

// ManagedIdentityConfig holds managed identity authentication configuration.
// It can only be used when the agent is running on an Azure VM with a managed identity assigned.
type ManagedIdentityConfig struct {
	ClientID string `json:"clientId,omitempty"` // Client ID of the managed identity (optional, for VMs with multiple identities)
}

// BootstrapTokenConfig holds Kubernetes bootstrap token authentication configuration.
// Bootstrap tokens provide a lightweight authentication method for node joining.
type BootstrapTokenConfig struct {
	Token string `json:"token"` // Bootstrap token in format: <token-id>.<token-secret>
}

// TargetClusterConfig holds configuration for the target AKS cluster the ARC machine will connect to.
type TargetClusterConfig struct {
	ResourceID     string `json:"resourceId"` // Full resource ID of the target AKS cluster
	Location       string `json:"location"`   // Azure region of the cluster (e.g., "eastus", "westus2")
	Name           string // will be populated from ResourceID
	ResourceGroup  string // will be populated from ResourceID
	SubscriptionID string // will be populated from ResourceID
}

// ArcConfig selects the system-assigned identity of an externally managed
// Azure Arc-enabled server. Legacy resource fields remain accepted so existing
// configuration can migrate without breaking; Flex Node does not consume them.
type ArcConfig struct {
	Enabled       bool              `json:"enabled"`
	MachineName   string            `json:"machineName,omitempty"`
	Tags          map[string]string `json:"tags,omitempty"`
	ResourceGroup string            `json:"resourceGroup,omitempty"`
	Location      string            `json:"location,omitempty"`
}

// JSONDuration accepts Go duration strings in config JSON while preserving
// compatibility with time.Duration's numeric nanosecond representation.
type JSONDuration time.Duration

func (d *JSONDuration) UnmarshalJSON(data []byte) error {
	var durationString string
	if err := json.Unmarshal(data, &durationString); err == nil {
		duration, err := time.ParseDuration(durationString)
		if err != nil {
			return fmt.Errorf("parse duration: %w", err)
		}
		*d = JSONDuration(duration)
		return nil
	}

	var duration time.Duration
	if err := json.Unmarshal(data, &duration); err != nil {
		return fmt.Errorf("duration must be a string or number")
	}
	*d = JSONDuration(duration)
	return nil
}

func (d JSONDuration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// AgentConfig holds agent-specific operational configuration.
type AgentConfig struct {
	LogLevel       string `json:"logLevel"`                 // Logging level: debug, info, warning, error
	LogDir         string `json:"logDir"`                   // Directory for log files
	KubeconfigData string `json:"kubeconfigData,omitempty"` // Embedded kubeconfig used by host Kubernetes clients
	// NodeName is resolved from the host hostname when omitted.
	NodeName string `json:"nodeName,omitempty"`

	// MachineClient selects how the agent reads the AKS machine resource.
	MachineClient MachineClientConfig `json:"machineClient,omitempty"`

	// MachineReconcileInterval controls how often the daemon re-reads the AKS
	// machine resource when no Kubernetes Node event wakes the controller.
	MachineReconcileInterval JSONDuration `json:"machineReconcileInterval,omitempty"`

	// RequireMachineRegistration fails bootstrap if the AKS machine resource
	// cannot be read or created. When false, registration is best-effort.
	RequireMachineRegistration *bool `json:"requireMachineRegistration,omitempty"`

	// MachineOperationMode controls MachineOperation handling. Supported values:
	// "auto" detects Machina CRs, "disable" uses a noop reconciler.
	MachineOperationMode string `json:"machineOperationMode,omitempty"`
}

// MachineClientConfig configures the machine resource backend.
type MachineClientConfig struct {
	// Mode selects the machine backend: "arm" or "in-cluster".
	Mode string `json:"mode,omitempty"`

	// EndpointURL optionally points at the selected backend. In arm mode it is a
	// dev-test ARM proxy URL. In in-cluster mode it is an absolute Kubernetes API
	// service-proxy path for the read-only machine endpoint.
	EndpointURL string `json:"endpointUrl,omitempty"`

	// APIVersion overrides the ARM Machine API version; empty uses the SDK default.
	// Disconnect-tolerance intent needs 2026-10-02-preview or later.
	APIVersion string `json:"apiVersion,omitempty"`
}

// ComponentsConfig is the AKS RP component version contract used by the agent
// at runtime.
type ComponentsConfig struct {
	Kubernetes   string        `json:"kubernetes,omitempty"`
	Containerd   string        `json:"containerd,omitempty"`
	Runc         string        `json:"runc,omitempty"`
	SandboxImage string        `json:"sandboxImage,omitempty"`
	Gantry       *GantryConfig `json:"gantry,omitempty"`
}

// GantryConfig holds optional Gantry integration settings.
type GantryConfig struct {
	// Disabled opts out of the Gantry containerd registry routing that the
	// shared agent enables by default.
	Disabled bool `json:"disabled,omitempty"`
}

// BootstrapConfig holds bootstrap settings that are not Kubernetes component
// versions.
type BootstrapConfig struct {
	// Isolation selects the worker runtime independently of agent deployment.
	Isolation isolation.Mode `json:"isolation,omitempty"`

	// Experimental explicitly enables preview worker features.
	Experimental *ExperimentalConfig `json:"experimental,omitempty"`

	// OCIImage is the nspawn rootfs OCI image used by the shared agent library.
	// When empty, the agent uses its built-in default image selection.
	OCIImage string `json:"ociImage,omitempty"`

	// OfflineArtifacts points at a complete offline binary artifact source.
	// When source is set, bootstrap resolves Kubernetes, containerd, runc, CNI,
	// crictl, and optional sandbox image archive artifacts from this source.
	OfflineArtifacts OfflineArtifactsConfig `json:"offlineArtifacts,omitempty"`

	// AdditionalHostDevices lists extra host device nodes under /dev to expose to
	// the nspawn machine in addition to devices discovered by the shared agent.
	AdditionalHostDevices []string `json:"additionalHostDevices,omitempty"`

	// AdditionalHostMounts lists non-device host paths to bind mount into the
	// nspawn machine. Read-only mounts should be preferred unless write access is
	// required.
	AdditionalHostMounts []AdditionalHostMount `json:"additionalHostMounts,omitempty"`

	// AdditionalRequiredServices lists host systemd services that must start
	// successfully before the nspawn machine starts.
	AdditionalRequiredServices []string `json:"additionalRequiredServices,omitempty"`
}

// ExperimentalConfig controls bootstrap opt-ins for preview worker features.
type ExperimentalConfig struct {
	ContainerIsolation bool `json:"containerIsolation,omitempty"`
	GPUInstanceType    bool `json:"gpuInstanceType,omitempty"`
}

// DetectGPUInstanceType reports whether this host reserves the instance-type label.
func (c *Config) DetectGPUInstanceType() bool {
	return c.Bootstrap.Experimental != nil && c.Bootstrap.Experimental.GPUInstanceType
}

// AdditionalHostMount re-exports the shared agent's host bind-mount config.
type AdditionalHostMount = agentconfig.AdditionalHostMount

// OfflineArtifactsConfig mirrors Unbounded's OfflineArtifacts bootstrap
// setting in the AKS Flex public config shape.
type OfflineArtifactsConfig struct {
	// Source is a Go template string that resolves to an absolute filesystem
	// path, file:// URL, or oci:// artifact reference. The template may use
	// .KubernetesVersion and .KubernetesVersionNoV.
	Source string `json:"source,omitempty"`
}

// NodeConfig holds configuration settings for the Kubernetes node.
type NodeConfig struct {
	MaxPods int               `json:"maxPods"`
	Labels  map[string]string `json:"labels"`
	// Taints to apply at node registration time via --register-with-taints.
	// Each entry must use the kubelet taint format: "key=value:Effect" or "key:Effect"
	// (e.g. "dedicated=infra:NoSchedule", "gpu:NoExecute").
	Taints  []string      `json:"taints,omitempty"`
	Kubelet KubeletConfig `json:"kubelet"`
	// DisconnectTolerance is bootstrap-time intent from AKS RP. Kept raw so a
	// malformed value can't fail config loading.
	DisconnectTolerance json.RawMessage `json:"disconnectTolerance,omitempty"`
}

// BootstrapDisconnectToleranceEnabled reports node.disconnectTolerance.enabled from bootstrap data.
// A missing object or "enabled" means false per the agreed RP contract; a malformed value is also treated as false.
func (cfg *Config) BootstrapDisconnectToleranceEnabled() bool {
	if cfg == nil || cfg.Node.DisconnectTolerance == nil {
		return false
	}
	var profile struct {
		Enabled *bool `json:"enabled"`
	}
	return json.Unmarshal(cfg.Node.DisconnectTolerance, &profile) == nil && profile.Enabled != nil && *profile.Enabled
}

// KubeletConfig holds kubelet-specific configuration settings.
type KubeletConfig struct {
	// ExperimentalSettings passes through additional KubeletConfiguration fields.
	// Supported keys and value types depend on the configured Kubernetes version.
	ExperimentalSettings map[string]any `json:"experimentalSettings,omitempty"`

	// ConfigDir is the path in the worker to drop-ins kubelet loads after the generated configuration.
	ConfigDir string `json:"configDir,omitempty"`

	Verbosity            int               `json:"verbosity"`
	ImageGCHighThreshold int               `json:"imageGCHighThreshold"`
	ImageGCLowThreshold  int               `json:"imageGCLowThreshold"`
	KubeconfigData       string            `json:"kubeconfigData,omitempty"` // Embedded kubeconfig installed verbatim inside nspawn
	ClusterFQDN          string            `json:"clusterFQDN,omitempty"`    // Kubernetes API server FQDN from AKS RP bootstrap data
	CACertData           string            `json:"caCertData"`               // Base64-encoded CA certificate data
	NodeIP               string            `json:"nodeIP"`                   // IP address to advertise as the node's primary IP (--node-ip kubelet flag)
	SystemReserved       map[string]string `json:"systemReserved,omitempty"` // Resources reserved for OS system daemons; defaults to zero
	KubeReserved         map[string]string `json:"kubeReserved,omitempty"`   // Resources reserved for Kubernetes daemons; defaults follow AKS guidance

	// ServerTLSBootstrap overrides kubelet serving certificate rotation, which defaults to enabled.
	ServerTLSBootstrap *bool `json:"serverTLSBootstrap,omitempty"`

	// ImageCredentialProvider configures kubelet's exec image credential
	// provider. The referenced paths are inside the nspawn machine.
	ImageCredentialProvider *ImageCredentialProviderConfig `json:"imageCredentialProvider,omitempty"`
}

// ImageCredentialProviderConfig identifies the exec image credential provider
// configuration and binary directory inside the nspawn machine.
type ImageCredentialProviderConfig struct {
	ConfigPath string `json:"configPath"`
	BinDir     string `json:"binDir"`
}

// NetworkingConfig is the AKS RP networking contract used by the agent at runtime.
type NetworkingConfig struct {
	DNSServiceIP string           `json:"dnsServiceIP,omitempty"` // Cluster DNS service IP (default: 10.0.0.10 for AKS)
	CNIVersion   string           `json:"cniVersion,omitempty"`
	LocalDNS     *LocalDNSProfile `json:"localDNS,omitempty"`
}

// NPDConfig holds configuration settings for the Node Problem Detector (NPD).
type NPDConfig struct {
	Version string `json:"version"`
}

// IsARCEnabled checks if Azure Arc identity authentication is enabled.
func (cfg *Config) IsARCEnabled() bool {
	return cfg.Azure.Arc != nil && cfg.Azure.Arc.Enabled
}

// IsSPConfigured checks if service principal authentication is selected.
func (cfg *Config) IsSPConfigured() bool {
	return cfg.Azure.ServicePrincipal != nil
}

// IsMIConfigured checks if managed identity configuration is provided in the configuration.
func (cfg *Config) IsMIConfigured() bool {
	return cfg.Azure.ManagedIdentity != nil
}

// UsesManagedIdentityCredential reports whether Azure authentication is backed
// by a managed identity endpoint. Arc exposes its system-assigned identity
// through the same Azure Identity credential contract as Azure VM identity.
func (cfg *Config) UsesManagedIdentityCredential() bool {
	return cfg.IsMIConfigured() || cfg.IsARCEnabled()
}

// IsBootstrapTokenConfigured checks if bootstrap token authentication is selected.
func (cfg *Config) IsBootstrapTokenConfigured() bool {
	return cfg.Azure.BootstrapToken != nil
}

// UsesKubeconfigCredentials reports whether both host-agent and kubelet
// Kubernetes credentials are supplied as embedded kubeconfigs.
func (cfg *Config) UsesKubeconfigCredentials() bool {
	return cfg != nil &&
		strings.TrimSpace(cfg.Agent.KubeconfigData) != "" &&
		strings.TrimSpace(cfg.Node.Kubelet.KubeconfigData) != ""
}

// NeedsBootstrapDataRefresh reports whether repave can replace the short-lived
// bootstrap token by authenticating to AKS RP with a durable Azure credential.
func (cfg *Config) NeedsBootstrapDataRefresh() bool {
	return cfg != nil &&
		!cfg.UsesKubeconfigCredentials() &&
		cfg.IsBootstrapTokenConfigured() &&
		(cfg.UsesManagedIdentityCredential() || cfg.IsSPConfigured())
}

// resolveNodeName resolves the Kubernetes Node name once and stores it on the
// config so bootstrap, daemon watches, and lifecycle operations use one value.
func (cfg *Config) resolveNodeName(hostnameFunc func() (string, error)) (string, error) {
	if nodeName := strings.TrimSpace(cfg.Agent.NodeName); nodeName != "" {
		if err := validateNodeName(nodeName); err != nil {
			return "", err
		}
		cfg.Agent.NodeName = nodeName
		return nodeName, nil
	}
	hostname, err := hostnameFunc()
	if err != nil {
		return "", fmt.Errorf("get host hostname for node name: %w", err)
	}
	hostname = strings.ToLower(strings.TrimSpace(hostname))
	if hostname == "" {
		return "", fmt.Errorf("host hostname is empty")
	}
	if err := validateNodeName(hostname); err != nil {
		return "", fmt.Errorf("host hostname: %w; set agent.nodeName to a valid lowercase Kubernetes node name", err)
	}
	cfg.Agent.NodeName = hostname
	return hostname, nil
}

func validateNodeName(name string) error {
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("node name %q is not a valid Kubernetes DNS subdomain: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// LoadConfig validates a JSON configuration for a fresh worker.
func LoadConfig(configPath string) (*Config, error) {
	return LoadConfigForWorker(configPath, nil)
}

// LoadConfigForWorker consults applied state only for a manual label on an opted-in host.
func LoadConfigForWorker(configPath string, legacyInstanceType func(string) (bool, error)) (*Config, error) {
	if configPath == "" {
		return nil, fmt.Errorf("config file path is required")
	}

	data, err := os.ReadFile(filepath.Clean(configPath))
	if err != nil {
		return nil, fmt.Errorf("failed to read config file at %s: %w", configPath, err)
	}

	config := &Config{}
	if err := json.Unmarshal(data, config); err != nil {
		return nil, fmt.Errorf("error unmarshaling config: %w", err)
	}
	if err := adaptLegacyConfigData(data, config); err != nil {
		return nil, fmt.Errorf("adapt legacy config data: %w", err)
	}
	input := NewInstanceTypeInput(config.Node.Labels, config.DetectGPUInstanceType())
	if err := input.Validate(legacyInstanceType); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}
	if err := config.validate(); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}

	return config, nil
}

// DeepCopy returns a copy of the config that does not share mutable sub-objects (maps/pointers)
// with the original.
func (cfg *Config) DeepCopy() *Config {
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil
	}
	var out Config
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	if cfg.Azure.ServicePrincipal != nil && out.Azure.ServicePrincipal != nil {
		out.Azure.ServicePrincipal.clientCertificatePEM = cfg.Azure.ServicePrincipal.clientCertificatePEM
	}
	// JSON omitempty collapses empty maps to nil. Preserve that distinction
	// because nil selects reservation defaults while an empty map disables them.
	out.Node.Kubelet.SystemReserved = maps.Clone(cfg.Node.Kubelet.SystemReserved)
	out.Node.Kubelet.KubeReserved = maps.Clone(cfg.Node.Kubelet.KubeReserved)
	return &out
}

func (c *Config) setDefaults() {
	c.setBootstrapDefaults()
	c.setAzureDefaults()
	c.setAgentDefaults()
	c.setNodeDefaults()
	c.setRuncDefaults()
	c.setNpdDefaults()
}

func (c *Config) setBootstrapDefaults() {
	if c.Bootstrap.Isolation == "" {
		c.Bootstrap.Isolation = DefaultIsolationMode
	}
}

func (c *Config) setAzureDefaults() {
	if endpoint := strings.TrimSpace(c.Azure.ResourceManagerEndpointURL); endpoint == "" {
		c.Azure.ResourceManagerEndpointURL = resourceManagerEndpointFromCloud(c.Azure.Cloud)
	} else {
		c.Azure.ResourceManagerEndpointURL = strings.TrimRight(endpoint, "/")
	}
	c.Azure.TargetAgentPoolName = strings.TrimSpace(c.Azure.TargetAgentPoolName)
	if c.Azure.TargetAgentPoolName == "" {
		c.Azure.TargetAgentPoolName = defaultTargetAgentPoolName
	}
}

func resourceManagerEndpointFromCloud(cloud string) string {
	switch strings.TrimSpace(cloud) {
	case "AzureUSGovernment", "AzureGovernmentCloud":
		return "https://management.usgovcloudapi.net"
	case "AzureChinaCloud":
		return "https://management.chinacloudapi.cn"
	case "", "AzurePublicCloud":
		return DefaultResourceManagerEndpointURL
	default:
		return DefaultResourceManagerEndpointURL
	}
}

func (c *Config) setAgentDefaults() {
	// Set default agent configuration if not provided
	if c.Agent.LogLevel == "" {
		c.Agent.LogLevel = defaultLogLevel
	}
	if c.Agent.LogDir == "" {
		c.Agent.LogDir = DefaultLogDir
	}
	if c.Agent.MachineClient.Mode == "" {
		c.Agent.MachineClient.Mode = defaultMachineClientMode
	}
	if c.Agent.MachineReconcileInterval == 0 {
		c.Agent.MachineReconcileInterval = JSONDuration(defaultMachineReconcileInterval)
	}
	if c.Agent.MachineOperationMode == "" {
		c.Agent.MachineOperationMode = defaultMachineOperationMode
	}
	if c.Agent.RequireMachineRegistration == nil {
		requireMachineRegistration := c.IsARCEnabled() || c.IsSPConfigured() || c.IsMIConfigured()
		c.Agent.RequireMachineRegistration = &requireMachineRegistration
	}
}

func (c *Config) setNodeDefaults() {
	// Set default node configuration if not provided
	if c.Node.MaxPods == 0 {
		c.Node.MaxPods = defaultMaxPods
	}

	// set default node labels if not provided
	if c.Node.Labels == nil {
		c.Node.Labels = make(map[string]string)
	}

	// Set default kubelet configuration if not provided
	if c.Node.Kubelet.Verbosity == 0 {
		c.Node.Kubelet.Verbosity = 2
	}
	if c.Node.Kubelet.ImageGCHighThreshold == 0 {
		c.Node.Kubelet.ImageGCHighThreshold = 85 // start GC when disk usage > 85%
	}
	if c.Node.Kubelet.ImageGCLowThreshold == 0 {
		c.Node.Kubelet.ImageGCLowThreshold = 80 // stop GC when disk usage < 80%
	}
	// Set default DNS service IP if not provided
	// Note: This default assumes the standard AKS service CIDR (10.0.0.0/16)
	// Clusters with custom service CIDRs should specify this value explicitly
	if c.Networking.DNSServiceIP == "" {
		c.Networking.DNSServiceIP = "10.0.0.10"
	}
}

func (c *Config) setRuncDefaults() {
	// Offline artifact manifests are the source of truth for runtime versions.
	// Do not synthesize a runc version that would conflict with the manifest.
	if c.Bootstrap.OfflineArtifacts.Source != "" {
		return
	}
	if c.Components.Runc == "" {
		c.Components.Runc = "1.1.12"
	}
}

func (c *Config) setNpdDefaults() {
	// Set default NPD configuration if not provided
	if c.Npd.Version == "" {
		c.Npd.Version = "v1.35.1"
	}
}

// AKSClusterResourceIDPattern is AKS cluster resource ID regex pattern with capture groups
// Format: /subscriptions/{subscription-id}/resourceGroups/{resource-group}/providers/Microsoft.ContainerService/managedClusters/{cluster-name}
// Pattern is case insensitive to handle variations in Azure resource path casing
var AKSClusterResourceIDPattern = regexp.MustCompile(`(?i)^/subscriptions/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})/resourcegroups/([a-zA-Z0-9_\-\.]+)/providers/microsoft\.containerservice/managedclusters/([a-zA-Z0-9_\-\.]+)$`)

// BootstrapTokenPattern is the regex pattern for Kubernetes bootstrap tokens
// Format: <token-id>.<token-secret> where token-id is 6 chars [a-z0-9] and token-secret is 16 chars [a-z0-9]
var BootstrapTokenPattern = regexp.MustCompile(`^[a-z0-9]{6}\.[a-z0-9]{16}$`)

var systemdServiceNamePattern = regexp.MustCompile(`^[A-Za-z0-9:_.@-]+\.service$`)

// KubeconfigValidationError identifies inputs that cannot be repaired by retrying bootstrap.
type KubeconfigValidationError struct {
	err error
}

func (e *KubeconfigValidationError) Error() string { return e.err.Error() }

func (e *KubeconfigValidationError) Unwrap() error { return e.err }

// validateAzureResourceID validates the format of an AKS cluster resource ID using regex pattern matching
func validateAzureResourceID(resourceID string) error {
	// Check AKS cluster resource ID format
	if !AKSClusterResourceIDPattern.MatchString(resourceID) {
		return fmt.Errorf("invalid AKS cluster resource ID format. Expected format:" +
			"/subscriptions/{subscription-id}/resourceGroups/{resource-group}/providers/Microsoft.ContainerService/managedClusters/{cluster-name}")
	}

	return nil
}

func validateEmbeddedKubeconfig(data string) error {
	kubeconfig, err := clientcmd.Load([]byte(data))
	if err != nil {
		return fmt.Errorf("parse kubeconfig: %w", err)
	}
	if kubeconfig.CurrentContext == "" {
		return fmt.Errorf("current context is empty")
	}
	contextConfig, ok := kubeconfig.Contexts[kubeconfig.CurrentContext]
	if !ok || contextConfig == nil {
		return fmt.Errorf("current context does not reference an existing context")
	}
	for name, cluster := range kubeconfig.Clusters {
		if cluster == nil {
			return fmt.Errorf("kubeconfig cluster %q is empty", name)
		}
		if err := validateAbsoluteHTTPSURL(cluster.Server, httpsURLValidationOptions{
			fieldName:     fmt.Sprintf("kubeconfig cluster %q server", name),
			allowPort:     true,
			allowRootPath: true,
		}); err != nil {
			return err
		}
		if cluster.CertificateAuthority != "" {
			return fmt.Errorf("certificate-authority file references are not supported for cluster %q", name)
		}
	}
	for name, authInfo := range kubeconfig.AuthInfos {
		if authInfo == nil {
			return fmt.Errorf("kubeconfig user %q is empty", name)
		}
		switch {
		case authInfo.ClientCertificate != "":
			return fmt.Errorf("client-certificate file references are not supported for user %q", name)
		case authInfo.ClientKey != "":
			return fmt.Errorf("client-key file references are not supported for user %q", name)
		case authInfo.TokenFile != "":
			return fmt.Errorf("token-file references are not supported for user %q", name)
		case authInfo.Exec != nil && !filepath.IsAbs(authInfo.Exec.Command):
			return fmt.Errorf("exec command must be an absolute path for user %q", name)
		}
	}
	if cluster, ok := kubeconfig.Clusters[contextConfig.Cluster]; !ok || cluster == nil {
		return fmt.Errorf("current context does not reference an existing cluster")
	}
	authInfo, ok := kubeconfig.AuthInfos[contextConfig.AuthInfo]
	if !ok || authInfo == nil {
		return fmt.Errorf("current context does not reference an existing user")
	}
	if authInfo.Token == "" &&
		(len(authInfo.ClientCertificateData) == 0 || len(authInfo.ClientKeyData) == 0) &&
		(authInfo.Username == "" || authInfo.Password == "") &&
		authInfo.Exec == nil &&
		authInfo.AuthProvider == nil {
		return fmt.Errorf("current context must provide authentication credentials")
	}
	if err := clientcmd.Validate(*kubeconfig); err != nil {
		return fmt.Errorf("validate kubeconfig: %w", err)
	}
	restConfig, err := clientcmd.RESTConfigFromKubeConfig([]byte(data))
	if err != nil {
		return fmt.Errorf("validate active kubeconfig context: %w", err)
	}
	transportConfig, err := restConfig.TransportConfig()
	if err != nil {
		return fmt.Errorf("validate kubeconfig transport: %w", err)
	}
	if _, err := transport.TLSConfigFor(transportConfig); err != nil {
		return fmt.Errorf("validate kubeconfig TLS material: %w", err)
	}
	return nil
}

func (c *Config) validateBootstrapToken() error {
	if !c.IsBootstrapTokenConfigured() || c.UsesKubeconfigCredentials() {
		return nil
	}
	if err := c.Azure.BootstrapToken.validate(); err != nil {
		return err
	}

	// When using bootstrap token, clusterFQDN and caCertData are required in kubelet config
	// because there's no Azure authentication to fetch them
	if c.APIServerURL() == "" {
		return fmt.Errorf("node.kubelet.clusterFQDN is required when using bootstrap token authentication")
	}
	if err := validateAbsoluteHTTPSURL(c.APIServerURL(), httpsURLValidationOptions{
		fieldName: "kube-apiserver URL",
		allowPort: true,
	}); err != nil {
		return fmt.Errorf("node.kubelet.clusterFQDN must resolve to a valid kube-apiserver URL: %w", err)
	}
	if c.Node.Kubelet.CACertData == "" {
		return fmt.Errorf("node.kubelet.caCertData is required when using bootstrap token authentication")
	}

	return nil
}

// APIServerURL returns the kube-apiserver URL from the validated kubeconfig or RP cluster FQDN.
func (c *Config) APIServerURL() string {
	if c == nil {
		return ""
	}
	return serverURLFromClusterFQDN(c.Node.Kubelet.ClusterFQDN)
}

func (c *AzureConfig) validate() error {
	if c.TargetCluster == nil {
		return fmt.Errorf("azure.targetCluster is required")
	}
	if err := c.TargetCluster.validate(); err != nil {
		return err
	}
	if strings.TrimSpace(c.TargetAgentPoolName) == "" {
		return fmt.Errorf("azure.targetAgentPoolName is required")
	}
	if c.SubscriptionID == "" {
		return fmt.Errorf("azure.subscriptionId is required")
	}
	if err := c.validateResourceManagerEndpointURL(); err != nil {
		return err
	}
	if err := c.ServicePrincipal.validate(); err != nil {
		return err
	}
	if err := c.ManagedIdentity.validate(); err != nil {
		return err
	}
	if err := c.BootstrapToken.validate(); err != nil {
		return err
	}
	if err := c.Arc.validate(); err != nil {
		return err
	}
	return nil
}

func (c *AzureConfig) validateResourceManagerEndpointURL() error {
	endpoint := strings.TrimSpace(c.ResourceManagerEndpointURL)
	if endpoint == "" {
		return fmt.Errorf("azure.resourceManagerEndpoint is required")
	}
	return validateAbsoluteHTTPSURL(endpoint, httpsURLValidationOptions{
		fieldName: "azure.resourceManagerEndpoint",
		allowPort: false,
	})
}

type httpsURLValidationOptions struct {
	fieldName     string
	allowPort     bool
	allowRootPath bool
}

func validateAbsoluteHTTPSURL(rawURL string, opts httpsURLValidationOptions) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("%s must be an absolute https URL", opts.fieldName)
	}
	if parsed.Scheme != "https" {
		return fmt.Errorf("%s must use https", opts.fieldName)
	}
	if parsed.User != nil {
		if opts.allowPort {
			return fmt.Errorf("%s must not include user info", opts.fieldName)
		}
		return fmt.Errorf("%s must not include user info or port", opts.fieldName)
	}
	if !opts.allowPort && parsed.Port() != "" {
		return fmt.Errorf("%s must not include user info or port", opts.fieldName)
	}
	if (parsed.Path != "" && (!opts.allowRootPath || parsed.EscapedPath() != "/")) ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%s must not include a path, query, or fragment", opts.fieldName)
	}
	return nil
}

func (c *ServicePrincipalConfig) validate() error {
	if c == nil {
		return nil
	}
	if c.TenantID == "" {
		return fmt.Errorf("azure.servicePrincipal.tenantId is required when service principal is configured")
	}
	if c.ClientID == "" {
		return fmt.Errorf("azure.servicePrincipal.clientId is required when service principal is configured")
	}
	if c.ClientSecret != "" && c.ClientSecretFile != "" {
		return fmt.Errorf("only one of azure.servicePrincipal.clientSecret or azure.servicePrincipal.clientSecretFile can be configured")
	}
	if c.ClientSecret == "" && c.ClientSecretFile == "" {
		return fmt.Errorf("one of azure.servicePrincipal.clientSecret or azure.servicePrincipal.clientSecretFile is required when service principal is configured")
	}
	if c.ClientSecretFile != "" {
		absolutePath, err := filepath.Abs(c.ClientSecretFile)
		if err != nil {
			return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: resolve absolute path: %w", err)
		}
		c.ClientSecretFile = absolutePath
		data, err := LoadServicePrincipalCredentialFile(c.ClientSecretFile)
		if err != nil {
			return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: %w", err)
		}
		certificates, privateKey, certificateErr := azidentity.ParseCertificates(data, nil)
		if certificateErr == nil {
			if err := validatePKCS12FileSuffix(c.ClientSecretFile, data); err != nil {
				return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: %w", err)
			}
			clientCertificatePEM, err := MarshalClientCertificatePEM(certificates, privateKey)
			if err != nil {
				return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: %w", err)
			}
			c.clientCertificatePEM = clientCertificatePEM
		} else {
			if credentialLooksLikeCertificate(data) {
				return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: parse service principal client certificate file: %w", certificateErr)
			}
			c.ClientSecret = strings.TrimRight(string(data), "\r\n")
			if c.ClientSecret == "" {
				return fmt.Errorf("invalid azure.servicePrincipal.clientSecretFile: service principal credential file is empty")
			}
			c.ClientSecretFile = ""
		}
	}
	return nil
}

// ValidateServicePrincipalCertificateFile verifies that a certificate credential
// file is protected, well-formed, and compatible with service principal auth.
func ValidateServicePrincipalCertificateFile(path string) error {
	data, err := LoadServicePrincipalCredentialFile(path)
	if err != nil {
		return err
	}
	if err := validatePKCS12FileSuffix(path, data); err != nil {
		return err
	}
	certificates, privateKey, err := azidentity.ParseCertificates(data, nil)
	if err != nil {
		return fmt.Errorf("parse service principal client certificate file: %w", err)
	}
	if _, err := MarshalClientCertificatePEM(certificates, privateKey); err != nil {
		return err
	}
	return nil
}

// LoadServicePrincipalCredentialFile reads a service principal credential file
// after verifying it is a protected regular file.
func LoadServicePrincipalCredentialFile(path string) ([]byte, error) {
	cleanPath := filepath.Clean(path)
	info, err := os.Lstat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat service principal credential file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("service principal credential file must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("service principal credential file must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("service principal credential file must not be accessible by group or other users")
	}
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("read service principal credential file: %w", err)
	}
	return data, nil
}

func validatePKCS12FileSuffix(path string, data []byte) error {
	if utf8.Valid(data) {
		return nil
	}
	if !strings.EqualFold(filepath.Ext(path), ".pfx") {
		return fmt.Errorf("PFX service principal credential files must use a .pfx suffix")
	}
	return nil
}

func credentialLooksLikeCertificate(data []byte) bool {
	return bytes.Contains(data, []byte("-----BEGIN CERTIFICATE-----")) ||
		bytes.Contains(data, []byte("-----BEGIN PRIVATE KEY-----")) ||
		bytes.Contains(data, []byte("-----BEGIN RSA PRIVATE KEY-----")) ||
		!utf8.Valid(data)
}

// LoadClientCertificate loads the service principal certificate and private key
// from ClientSecretFile.
func (c *ServicePrincipalConfig) LoadClientCertificate() ([]*x509.Certificate, crypto.PrivateKey, error) {
	data := []byte(c.clientCertificatePEM)
	if len(data) == 0 {
		var err error
		data, err = LoadServicePrincipalCredentialFile(c.ClientSecretFile)
		if err != nil {
			return nil, nil, err
		}
	}
	certificates, privateKey, err := azidentity.ParseCertificates(data, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("parse service principal client certificate file: %w", err)
	}
	return certificates, privateKey, nil
}

// MarshalClientCertificatePEM converts a client certificate chain and private
// key into PKCS#8 PEM form for consumers that require PEM files.
func MarshalClientCertificatePEM(certificates []*x509.Certificate, privateKey crypto.PrivateKey) (string, error) {
	if _, ok := privateKey.(*rsa.PrivateKey); !ok {
		return "", fmt.Errorf("service principal client certificate private key must be RSA")
	}
	privateKeyData, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return "", fmt.Errorf("marshal service principal client certificate private key: %w", err)
	}
	var data []byte
	for _, certificate := range certificates {
		data = append(data, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})...)
	}
	data = append(data, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyData})...)
	return string(data), nil
}

func (c *ServicePrincipalConfig) clientCertificateData() string {
	return c.clientCertificatePEM
}

func (c *ManagedIdentityConfig) validate() error {
	return nil
}

func (c *TargetClusterConfig) validate() error {
	if c.ResourceID == "" {
		return fmt.Errorf("azure.targetCluster.resourceId is required")
	}
	if err := validateAzureResourceID(c.ResourceID); err != nil {
		return fmt.Errorf("invalid azure.targetCluster.resourceId: %w", err)
	}
	return nil
}

func (c *ArcConfig) validate() error {
	// The Connected Machine lifecycle is externally managed. Enabling Arc only
	// selects its local system-assigned identity endpoint, so no Arc resource
	// coordinates are required by Flex Node.
	return nil
}

func (c *BootstrapTokenConfig) validate() error {
	if c == nil {
		return nil
	}
	if !BootstrapTokenPattern.MatchString(c.Token) {
		return fmt.Errorf("invalid bootstrap token format. Expected format: <token-id>.<token-secret> " +
			"where token-id is 6 lowercase alphanumeric characters and token-secret is 16 lowercase alphanumeric characters")
	}
	return nil
}

// ValidateIsolation checks the worker modes this agent implements.
func ValidateIsolation(mode isolation.Mode) error {
	switch mode {
	case isolation.ModeNSpawn, isolation.ModeNone, isolation.ModeContainer:
		return nil
	default:
		return fmt.Errorf("unsupported worker isolation %q", mode)
	}
}

func (c *BootstrapConfig) validate() error {
	if err := ValidateIsolation(c.Isolation); err != nil {
		return fmt.Errorf("invalid bootstrap.isolation: %w", err)
	}
	if c.Isolation == isolation.ModeContainer && (c.Experimental == nil || !c.Experimental.ContainerIsolation) {
		return fmt.Errorf("bootstrap.experimental.containerIsolation must be true for container isolation")
	}

	if err := agentconfig.ValidateAdditionalHostDevices(c.AdditionalHostDevices); err != nil {
		return fmt.Errorf("invalid bootstrap.additionalHostDevices: %w", err)
	}
	if err := agentconfig.ValidateAdditionalHostMounts(c.AdditionalHostMounts); err != nil {
		return fmt.Errorf("invalid bootstrap.additionalHostMounts: %w", err)
	}
	for _, service := range c.AdditionalRequiredServices {
		if len(service) > 255 || !systemdServiceNamePattern.MatchString(service) {
			return fmt.Errorf("invalid bootstrap.additionalRequiredServices entry %q: must be a valid systemd .service unit name", service)
		}
	}

	return nil
}

func (c *AgentConfig) validate() error {
	if _, err := logger.ParseLogLevel(c.LogLevel); err != nil {
		return fmt.Errorf("invalid agent.logLevel: %w", err)
	}
	if err := c.MachineClient.validate(); err != nil {
		return err
	}
	if c.MachineReconcileInterval < 0 {
		return fmt.Errorf("agent.machineReconcileInterval must be non-negative")
	}
	if c.MachineOperationMode != "" && !validMachineOperationModes[c.MachineOperationMode] {
		return fmt.Errorf("invalid agent.machineOperationMode: %s. Valid values are: auto, disable", c.MachineOperationMode)
	}
	if c.KubeconfigData != "" {
		if err := validateEmbeddedKubeconfig(c.KubeconfigData); err != nil {
			return &KubeconfigValidationError{err: fmt.Errorf("invalid agent.kubeconfigData: %w", err)}
		}
	}
	return nil
}

var validMachineClientModes = map[string]bool{
	MachineClientModeARM:       true,
	MachineClientModeInCluster: true,
}

var validMachineOperationModes = map[string]bool{
	"auto":    true,
	"disable": true,
}

var machineAPIVersionPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}(-preview)?$`)

func (c MachineClientConfig) validate() error {
	if c.Mode != "" && !validMachineClientModes[c.Mode] {
		return fmt.Errorf("invalid agent.machineClient.mode: %s. Valid values are: arm, in-cluster", c.Mode)
	}
	if c.APIVersion != "" && !machineAPIVersionPattern.MatchString(c.APIVersion) {
		return fmt.Errorf("invalid agent.machineClient.apiVersion: %q", c.APIVersion)
	}
	endpointURL := strings.TrimSpace(c.EndpointURL)
	if c.Mode == MachineClientModeInCluster && endpointURL == "" {
		return fmt.Errorf("invalid agent.machineClient.endpointUrl: in-cluster mode requires endpointUrl")
	}
	if endpointURL == "" {
		return nil
	}
	parsed, err := url.Parse(endpointURL)
	if err != nil {
		return fmt.Errorf("invalid agent.machineClient.endpointUrl: %w", err)
	}
	switch c.Mode {
	case MachineClientModeARM:
		if parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("invalid agent.machineClient.endpointUrl: arm mode requires an absolute URL")
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return fmt.Errorf("invalid agent.machineClient.endpointUrl: scheme must be http or https")
		}
	case MachineClientModeInCluster:
		if parsed.Scheme != "" || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || parsed.Fragment != "" {
			return fmt.Errorf("invalid agent.machineClient.endpointUrl: in-cluster mode requires an absolute Kubernetes API path")
		}
	}
	return nil
}

func (c *Config) validate() error {
	c.setDefaults()

	if _, err := c.resolveNodeName(os.Hostname); err != nil {
		return fmt.Errorf("resolve node name: %w", err)
	}

	populateTargetClusterInfoFromConfig(c)

	if err := c.Azure.validate(); err != nil {
		return err
	}
	if err := c.Agent.validate(); err != nil {
		return err
	}
	if err := c.Bootstrap.validate(); err != nil {
		return err
	}
	if err := c.Node.validate(); err != nil {
		return err
	}
	if err := c.Networking.LocalDNS.Validate(); err != nil {
		return fmt.Errorf("invalid networking.localDNS: %w", err)
	}

	if err := c.validateAuthSettings(); err != nil {
		return err
	}
	if c.UsesKubeconfigCredentials() {
		if err := c.validateKubeconfigPair(); err != nil {
			return &KubeconfigValidationError{err: fmt.Errorf("invalid paired kubeconfigs: %w", err)}
		}
	}
	if c.IsARCEnabled() && !c.IsBootstrapTokenConfigured() && !c.UsesKubeconfigCredentials() {
		return fmt.Errorf("azure.bootstrapToken is required with Arc authentication; fetch fresh bootstrap data before loading the runtime config")
	}
	if err := c.validateBootstrapToken(); err != nil {
		return fmt.Errorf("invalid bootstrap token configuration: %w", err)
	}

	return nil
}

func (c *NodeConfig) validate() error {
	if c.MaxPods < 0 || int64(c.MaxPods) > math.MaxInt32 {
		return fmt.Errorf("node.maxPods must be between 0 and %d, inclusive", math.MaxInt32)
	}
	for _, label := range []string{managedNodeLabel, agentPoolNodeLabel, modeNodeLabel, nodePoolTypeNodeLabel} {
		if _, configured := c.Labels[label]; configured {
			return fmt.Errorf("node.labels cannot configure AKS-owned label %q", label)
		}
	}
	return c.Kubelet.validate()
}

func (c *KubeletConfig) validate() error {
	if c.Verbosity < 0 || int64(c.Verbosity) > math.MaxInt32 {
		return fmt.Errorf("node.kubelet.verbosity must be between 0 and %d, inclusive", math.MaxInt32)
	}
	if c.ImageGCHighThreshold < 0 || c.ImageGCHighThreshold > 100 {
		return fmt.Errorf("node.kubelet.imageGCHighThreshold must be between 0 and 100, inclusive")
	}
	if c.ImageGCLowThreshold < 0 || c.ImageGCLowThreshold > 100 {
		return fmt.Errorf("node.kubelet.imageGCLowThreshold must be between 0 and 100, inclusive")
	}
	if c.ImageGCLowThreshold >= c.ImageGCHighThreshold {
		return fmt.Errorf("node.kubelet.imageGCLowThreshold must be less than node.kubelet.imageGCHighThreshold")
	}
	if err := validateReservedResources("systemReserved", c.SystemReserved); err != nil {
		return err
	}
	if err := validateReservedResources("kubeReserved", c.KubeReserved); err != nil {
		return err
	}
	if c.KubeconfigData != "" {
		if err := validateEmbeddedKubeconfig(c.KubeconfigData); err != nil {
			return &KubeconfigValidationError{err: fmt.Errorf("invalid node.kubelet.kubeconfigData: %w", err)}
		}
		kubeconfig, err := clientcmd.Load([]byte(c.KubeconfigData))
		if err != nil {
			return fmt.Errorf("parse node.kubelet.kubeconfigData: %w", err)
		}
		contextConfig := kubeconfig.Contexts[kubeconfig.CurrentContext]
		cluster := kubeconfig.Clusters[contextConfig.Cluster]
		if len(cluster.CertificateAuthorityData) == 0 {
			return &KubeconfigValidationError{err: fmt.Errorf("invalid node.kubelet.kubeconfigData: certificate-authority-data is required for the active cluster")}
		}
		c.ClusterFQDN = strings.TrimSuffix(cluster.Server, "/")
		c.CACertData = base64.StdEncoding.EncodeToString(cluster.CertificateAuthorityData)
	}

	kubelet := agentconfig.AgentKubeletConfig{
		ConfigDir:      c.ConfigDir,
		KubeconfigData: []byte(c.KubeconfigData),
		Configuration:  maps.Clone(c.ExperimentalSettings),
	}
	if c.ImageCredentialProvider != nil {
		kubelet.ImageCredentialProvider = &agentconfig.ImageCredentialProvider{
			ConfigPath: c.ImageCredentialProvider.ConfigPath,
			BinDir:     c.ImageCredentialProvider.BinDir,
		}
	}
	if err := kubelet.Validate(); err != nil {
		return fmt.Errorf("invalid node.kubelet configuration: %w", err)
	}
	return nil
}

func validateReservedResources(field string, reservations map[string]string) error {
	for name, value := range reservations {
		switch corev1.ResourceName(name) {
		case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage, corev1.ResourceName("pid"):
		default:
			return fmt.Errorf("node.kubelet.%s cannot reserve unsupported resource %q", field, name)
		}

		quantity, err := resource.ParseQuantity(value)
		if err != nil {
			return fmt.Errorf("node.kubelet.%s has invalid quantity %q for resource %q: %w", field, value, name, err)
		}
		if quantity.Sign() < 0 {
			return fmt.Errorf("node.kubelet.%s quantity for resource %q cannot be negative: %s", field, name, value)
		}
	}
	return nil
}

func (c *Config) validateKubeconfigPair() error {
	agent, err := clientcmd.RESTConfigFromKubeConfig([]byte(c.Agent.KubeconfigData))
	if err != nil {
		return fmt.Errorf("load agent kubeconfig: %w", err)
	}
	if agent.ExecProvider != nil && filepath.Clean(agent.ExecProvider.Command) == filepath.Join(hostroot.LegacyPath, hostBinaryRelativePath) {
		return fmt.Errorf("agent kubeconfig exec command %q is retired during host startup; use %s instead",
			agent.ExecProvider.Command, filepath.Join(hostroot.Path, hostBinaryRelativePath))
	}
	kubelet, err := clientcmd.RESTConfigFromKubeConfig([]byte(c.Node.Kubelet.KubeconfigData))
	if err != nil {
		return fmt.Errorf("load kubelet kubeconfig: %w", err)
	}
	if kubelet.Impersonate.UserName != "" && kubelet.Impersonate.UserName != "system:node:"+c.Agent.NodeName {
		return fmt.Errorf("kubelet impersonation user must match system:node:%s for agent.nodeName", c.Agent.NodeName)
	}
	if strings.TrimSuffix(agent.Host, "/") != strings.TrimSuffix(kubelet.Host, "/") {
		return fmt.Errorf("agent and kubelet active contexts must use the same API server")
	}
	agentCA, kubeletCA := x509.NewCertPool(), x509.NewCertPool()
	// Compare trust anchors, not PEM formatting or certificate order.
	if !agentCA.AppendCertsFromPEM(agent.CAData) ||
		!kubeletCA.AppendCertsFromPEM(kubelet.CAData) || !agentCA.Equal(kubeletCA) {
		return fmt.Errorf("agent and kubelet active contexts must use the same certificate authority")
	}
	return nil
}

func (c *Config) validateAuthSettings() error {
	agentKubeconfig := strings.TrimSpace(c.Agent.KubeconfigData) != ""
	kubeletKubeconfig := strings.TrimSpace(c.Node.Kubelet.KubeconfigData) != ""
	if agentKubeconfig != kubeletKubeconfig {
		return &KubeconfigValidationError{err: fmt.Errorf("agent.kubeconfigData and node.kubelet.kubeconfigData must be configured together")}
	}

	armAuthMethodCount := 0
	for _, m := range []bool{c.IsARCEnabled(), c.IsSPConfigured(), c.IsMIConfigured()} {
		if m {
			armAuthMethodCount++
		}
	}
	if armAuthMethodCount == 0 && !c.IsBootstrapTokenConfigured() && !c.UsesKubeconfigCredentials() {
		return fmt.Errorf("at least one authentication method must be configured: Arc, Service Principal, Managed Identity, Bootstrap Token, or paired kubeconfigs")
	}
	if armAuthMethodCount > 1 {
		return fmt.Errorf("only one Azure authentication method can be enabled at a time: Arc, Service Principal, or Managed Identity")
	}

	return nil
}

// populateTargetClusterInfoFromConfig extracts cluster information from the resource ID.
// Invalid or absent resource IDs are ignored so validation can return the canonical error.
// TODO: Deprecate this helper; use explicit config fields or an Azure lookup instead.
func populateTargetClusterInfoFromConfig(cfg *Config) {
	if cfg == nil || cfg.Azure.TargetCluster == nil {
		return
	}
	matches := AKSClusterResourceIDPattern.FindStringSubmatch(cfg.Azure.TargetCluster.ResourceID)
	if len(matches) < 4 {
		return
	}

	subscriptionID := matches[1]
	resourceGroupName := matches[2]
	clusterName := matches[3]

	cfg.Azure.TargetCluster.Name = clusterName
	cfg.Azure.TargetCluster.ResourceGroup = resourceGroupName
	cfg.Azure.TargetCluster.SubscriptionID = subscriptionID
	if cfg.Azure.SubscriptionID == "" {
		cfg.Azure.SubscriptionID = subscriptionID
	}
}

// HostRoutingConfig groups host-level routing tasks that run before the nspawn
// machine starts.
type HostRoutingConfig struct {
	// StaticRoutes installs explicit IPv4 routes to prevent provider-installed
	// connected routes (e.g. Azure IB /16 on ND-isr SKUs) from shadowing
	// cluster CIDRs.
	StaticRoutes StaticRoutesConfig `json:"staticRoutes"`

	// RouteOverlap checks that the expected CIDRs all route via the default
	// outbound interface. Use this to catch unmitigated routing overlaps at
	// boot time instead of hours after a node silently misbehaves.
	RouteOverlap RouteOverlapConfig `json:"routeOverlap"`
}

// StaticRoutesConfig holds the spec for the static-routes systemd oneshot.
type StaticRoutesConfig struct {
	// Enabled must be set to true when routes are provided. This explicit
	// opt-in prevents accidental route injection.
	Enabled bool `json:"enabled"`

	// Routes is the list of IPv4 static routes to install before kubelet starts.
	Routes []StaticRoute `json:"routes,omitempty"`
}

// StaticRoute describes a single IPv4 route to install via `ip -4 route replace`.
type StaticRoute struct {
	// Destination is an IPv4 CIDR, e.g. "172.16.1.0/24". Required.
	Destination string `json:"destination"`

	// Gateway is the next-hop IPv4 address. When empty the script resolves the
	// default gateway on Dev at boot time (with a bounded retry for DHCP races).
	Gateway string `json:"gateway,omitempty"`

	// Dev is the outbound interface (e.g. "eth0"). When empty the script
	// resolves the IPv4 default route's outbound interface at boot time.
	Dev string `json:"dev,omitempty"`

	// Metric sets the route metric for tie-breaking. 0 means use kernel default.
	Metric uint32 `json:"metric,omitempty"`
}

// RouteOverlapConfig holds the spec for the check-route-overlap systemd oneshot.
type RouteOverlapConfig struct {
	// ExpectedCIDRs is the list of IPv4 CIDRs that must route via the default
	// outbound interface. Typically pod CIDR + service CIDR + API server prefix.
	ExpectedCIDRs []string `json:"expectedCidrs,omitempty"`

	// Mode controls behaviour on overlap detection.
	// "WARN" (default): log the overlap and let kubelet start.
	// "STRICT": log the overlap and prevent kubelet from starting.
	Mode string `json:"mode,omitempty"`
}
