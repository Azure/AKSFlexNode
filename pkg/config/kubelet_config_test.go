package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestKubeletConfigJSON(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"imageCredentialProvider": {
			"configPath": "/etc/kubernetes/credential-provider.yaml",
			"binDir": "/usr/local/lib/kubelet-credential-providers"
		}
	}`)
	var config KubeletConfig
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if config.ImageCredentialProvider == nil {
		t.Fatal("ImageCredentialProvider=nil, want provider")
	}
	if config.ImageCredentialProvider.ConfigPath != "/etc/kubernetes/credential-provider.yaml" || config.ImageCredentialProvider.BinDir != "/usr/local/lib/kubelet-credential-providers" {
		t.Fatalf("ImageCredentialProvider=%#v", config.ImageCredentialProvider)
	}
}

func TestKubeletConfigDir(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		json    string
		want    string
		wantErr string
	}{
		{name: "unset", json: `{}`},
		{name: "absolute path", json: `{"node":{"kubelet":{"configDir":"/etc/kubernetes/kubelet.conf.d"}}}`, want: "/etc/kubernetes/kubelet.conf.d"},
		{name: "relative path", json: `{"node":{"kubelet":{"configDir":"kubelet.conf.d"}}}`, wantErr: "must be an absolute path"},
		{name: "unsafe path", json: `{"node":{"kubelet":{"configDir":"/etc/kubernetes/config'prod'.d"}}}`, wantErr: "unsafe in a systemd argument"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config
			if err := json.Unmarshal([]byte(tt.json), &cfg); err != nil {
				t.Fatalf("unmarshal config: %v", err)
			}
			cfg.setNodeDefaults()
			err := cfg.Node.Kubelet.validate()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validate error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
			if got := ToAgentConfig(&cfg, "kube1").Kubelet.ConfigDir; got != tt.want {
				t.Fatalf("Kubelet.ConfigDir = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestKubeletServerTLSBootstrap(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		json string
		want bool
	}{
		{name: "default", json: `{}`, want: true},
		{name: "explicitly enabled", json: `{"node":{"kubelet":{"serverTLSBootstrap":true}}}`, want: true},
		{name: "explicitly disabled", json: `{"node":{"kubelet":{"serverTLSBootstrap":false}}}`, want: false},
		{name: "default overrides extra", json: `{"node":{"kubelet":{"experimentalSettings":{"serverTLSBootstrap":false}}}}`, want: true},
		{name: "explicit setting overrides extra", json: `{"node":{"kubelet":{"serverTLSBootstrap":false,"experimentalSettings":{"serverTLSBootstrap":true}}}}`, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var cfg Config
			if err := json.Unmarshal([]byte(tt.json), &cfg); err != nil {
				t.Fatalf("unmarshal config: %v", err)
			}
			if got := ToAgentConfig(&cfg, "kube1").Kubelet.Configuration["serverTLSBootstrap"]; got != tt.want {
				t.Fatalf("serverTLSBootstrap=%v, want %t", got, tt.want)
			}
		})
	}
}

func TestKubeletConfigValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		config  KubeletConfig
		wantErr string
	}{
		{name: "empty"},
		{
			name: "negative verbosity",
			config: KubeletConfig{
				Verbosity: -1,
			},
			wantErr: "verbosity must be between 0",
		},
		{
			name: "image GC high threshold above 100",
			config: KubeletConfig{
				ImageGCHighThreshold: 101,
			},
			wantErr: "imageGCHighThreshold must be between 0 and 100",
		},
		{
			name: "negative image GC low threshold",
			config: KubeletConfig{
				ImageGCLowThreshold: -1,
			},
			wantErr: "imageGCLowThreshold must be between 0 and 100",
		},
		{
			name: "image GC low threshold equals high threshold",
			config: KubeletConfig{
				ImageGCHighThreshold: 90,
				ImageGCLowThreshold:  90,
			},
			wantErr: "imageGCLowThreshold must be less than node.kubelet.imageGCHighThreshold",
		},
		{
			name: "image GC low threshold above high threshold",
			config: KubeletConfig{
				ImageGCHighThreshold: 80,
				ImageGCLowThreshold:  90,
			},
			wantErr: "imageGCLowThreshold must be less than node.kubelet.imageGCHighThreshold",
		},
		{
			name: "valid reservations",
			config: KubeletConfig{
				SystemReserved: map[string]string{
					"cpu":               "500m",
					"memory":            "1Gi",
					"ephemeral-storage": "2Gi",
					"pid":               "1000",
				},
				KubeReserved: map[string]string{"cpu": "250m", "memory": "512Mi"},
			},
		},
		{
			name: "unsupported system reservation resource",
			config: KubeletConfig{
				SystemReserved: map[string]string{"gpu": "1"},
			},
			wantErr: `systemReserved cannot reserve unsupported resource "gpu"`,
		},
		{
			name: "invalid kube reservation quantity",
			config: KubeletConfig{
				KubeReserved: map[string]string{"memory": "not-a-quantity"},
			},
			wantErr: `kubeReserved has invalid quantity "not-a-quantity"`,
		},
		{
			name: "negative kube reservation quantity",
			config: KubeletConfig{
				KubeReserved: map[string]string{"cpu": "-1"},
			},
			wantErr: `kubeReserved quantity for resource "cpu" cannot be negative`,
		},
		{
			name: "image credential provider",
			config: KubeletConfig{
				ImageCredentialProvider: &ImageCredentialProviderConfig{ConfigPath: "/etc/kubernetes/credential-provider.yaml",
					BinDir: "/usr/local/lib/kubelet-credential-providers",
				},
			},
		},
		{
			name: "missing provider config path",
			config: KubeletConfig{
				ImageCredentialProvider: &ImageCredentialProviderConfig{BinDir: "/usr/bin"},
			},
			wantErr: "ConfigPath",
		},
		{
			name: "relative provider binary directory",
			config: KubeletConfig{
				ImageCredentialProvider: &ImageCredentialProviderConfig{
					ConfigPath: "/etc/kubernetes/credential-provider.yaml",
					BinDir:     "bin",
				},
			},
			wantErr: "absolute path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := Config{Node: NodeConfig{Kubelet: tt.config}}
			cfg.setNodeDefaults()
			err := cfg.Node.Kubelet.validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validate error=%v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestNodeConfigValidateMaxPods(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		maxPods int
		wantErr bool
	}{
		{name: "zero"},
		{name: "positive", maxPods: 110},
		{name: "negative", maxPods: -1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := NodeConfig{
				MaxPods: tt.maxPods,
				Kubelet: KubeletConfig{
					Verbosity:            2,
					ImageGCHighThreshold: 85,
					ImageGCLowThreshold:  80,
				},
			}
			err := cfg.validate()
			if tt.wantErr && err == nil {
				t.Fatal("validate succeeded, want error")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

func TestNodeConfigValidateAKSOwnedLabels(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		labels  map[string]string
		wantErr bool
	}{
		{name: "custom label", labels: map[string]string{"workload": "edge"}},
		{name: "managed", labels: map[string]string{managedNodeLabel: "false"}, wantErr: true},
		{name: "agent pool", labels: map[string]string{agentPoolNodeLabel: "pool"}, wantErr: true},
		{name: "mode", labels: map[string]string{modeNodeLabel: "user"}, wantErr: true},
		{name: "node pool type", labels: map[string]string{nodePoolTypeNodeLabel: "FlexNodes"}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := NodeConfig{
				MaxPods: 110,
				Labels:  tt.labels,
				Kubelet: KubeletConfig{
					Verbosity:            2,
					ImageGCHighThreshold: 85,
					ImageGCLowThreshold:  80,
				},
			}
			err := cfg.validate()
			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "AKS-owned label") {
					t.Fatalf("validate error = %v, want AKS-owned label error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}
