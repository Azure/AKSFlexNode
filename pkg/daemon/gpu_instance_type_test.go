package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/aksmachine"
	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/phases/nodestart"
	corev1 "k8s.io/api/core/v1"
)

func gpuWorker(mode isolation.Mode, count int) (*config.Config, config.ResolvedMachineGoal) {
	cfg := &config.Config{
		Bootstrap:  config.BootstrapConfig{Isolation: mode},
		Components: config.ComponentsConfig{Kubernetes: "1.35.0"},
		Azure: config.AzureConfig{
			TargetAgentPoolName: "flexpool",
			BootstrapToken:      &config.BootstrapTokenConfig{Token: "abcdef.0123456789abcdef"},
		},
		Node: config.NodeConfig{Labels: map[string]string{"workload": "edge"}},
	}
	ac := config.ToAgentConfig(cfg, "kube1")
	node := &goalstates.NodeStart{Kubelet: goalstates.Kubelet{NodeLabels: maps.Clone(ac.Kubelet.Labels)}}
	if count > 0 {
		node.Nvidia = goalstates.NvidiaHost{
			Required:       true,
			NvidiaSMIPath:  "/usr/bin/nvidia-smi",
			GPUDevicePaths: []string{"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-caps", "/dev/dri/card0"},
		}
		for i := range count {
			node.Nvidia.GPUDevicePaths = append(node.Nvidia.GPUDevicePaths, fmt.Sprintf("/dev/nvidia%d", i))
		}
	}
	return cfg, config.ResolvedMachineGoal{AgentConfig: ac, GoalState: &goalstates.MachineGoalState{NodeStart: node}}
}

func nonAzureHost(string) ([]byte, error) { return nil, os.ErrNotExist }

type imdsTransport func(*http.Request) (*http.Response, error)

func (f imdsTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAzureGPUWorkerRegistration(t *testing.T) {
	t.Parallel()
	const size = "Standard_NC24ads_A100_v4"
	const a100 = "0, 1, NVIDIA A100 80GB PCIe, 81920, Disabled, Disabled\n"
	for _, tc := range []struct {
		name      string
		cloudInit bool
		inventory string
		status    int
		body      string
		want      string
	}{
		{"Azure A100", false, a100, 200, size + "\n", size},
		{"Azure A10", true, "0, 1, NVIDIA A10-24Q, 24512, [N/A], [N/A]\n", 200, "Standard_NV36ads_A10_v5", "Standard_NV36ads_A10_v5"},
		{"A10 metadata unavailable", false, "0, 1, NVIDIA A10, 23028, N/A, N/A\n", 503, "", ""},
		{"Azure outside Flex catalog", true, "0, 1, NVIDIA H100 NVL, 95830, Disabled, Disabled\n", 200, "Standard_NC40ads_H100_v5", "Standard_NC40ads_H100_v5"},
		{"unavailable", false, a100, 503, "", ""},
		{"redirect", false, a100, 302, "", ""},
		{"empty", true, a100, 200, " ", ""},
		{"invalid label", false, a100, 200, "not/a/size", ""},
		{"oversized", false, a100, 200, size + strings.Repeat(" ", 128), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, resolved := gpuWorker(isolation.ModeNSpawn, 1)
			state := &State{Isolation: isolation.ModeNSpawn}
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			calls := 0
			probe := gpuProbe{
				query: func(context.Context, string) ([]byte, error) { return []byte(tc.inventory), nil },
				readFile: func(path string) ([]byte, error) {
					if path == "/sys/class/dmi/id/chassis_asset_tag" && !tc.cloudInit {
						return []byte("7783-7084-3265-9085-8269-3286-77\n"), nil
					}
					if path == "/run/cloud-init/cloud-id" && tc.cloudInit {
						return []byte("azure\n"), nil
					}
					return nil, os.ErrNotExist
				},
				metadata: imdsTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.Method != "GET" || r.URL.Host != "169.254.169.254" || r.URL.Path != "/metadata/instance/compute/vmSize" ||
						r.Header.Get("Metadata") != "true" || r.URL.Query().Get("format") != "text" || r.URL.Query().Get("api-version") == "" {
						t.Fatalf("unexpected metadata request: %s %s", r.Method, r.URL)
					}
					if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 2*time.Second {
						t.Fatal("unbounded metadata query")
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"Location": {"http://example.invalid/redirect"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				}),
			}
			prepareWorkerConfig(t.Context(), log, state, resolved, false, probe)
			got, set := resolved.GoalState.NodeStart.Kubelet.NodeLabels[corev1.LabelInstanceTypeStable]
			if calls != 1 || got != tc.want || set != (tc.want != "") || state.NSpawnGPUInstanceType != tc.want ||
				resolved.AgentConfig.Kubelet.Labels[corev1.LabelInstanceTypeStable] != tc.want {
				t.Fatalf("calls=%d, label=%q, applied=%q, want %q: %s", calls, got, state.NSpawnGPUInstanceType, tc.want, logs.String())
			}
			if tc.want == "" && !strings.Contains(logs.String(), "skipping GPU instance type") {
				t.Fatalf("missing warning: %s", logs.String())
			}
			goal, err := aksmachine.GoalStateFromConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := goal.NodeLabels[corev1.LabelInstanceTypeStable]; ok {
				t.Fatal("Azure VM size leaked into Machine goal")
			}
		})
	}
}

func TestGPUWorkerRestrictedAzureNetwork(t *testing.T) {
	t.Parallel()
	const size = "Standard_NCC40ads_H100_v5"
	for _, tc := range []struct {
		name string
		want string
	}{
		{"host-local IMDS only", size},
		{"IMDS blocked", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.want == "" {
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, size)
			}))
			defer server.Close()

			// Use the real transport, redirecting only the link-local TCP connection
			// to our test server. No DNS, proxy, or external connection is permitted.
			transport := azureMetadataTransport.Clone()
			dial := transport.DialContext
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				if addr != "169.254.169.254:80" {
					t.Errorf("unexpected network destination: %s", addr)
					return nil, errors.New("network unavailable")
				}
				return dial(ctx, network, server.Listener.Addr().String())
			}
			probe := gpuProbe{
				readFile: func(path string) ([]byte, error) {
					if path == "/run/cloud-init/cloud-id" {
						return []byte("azure\n"), nil
					}
					return nil, os.ErrPermission
				},
				query: func(context.Context, string) ([]byte, error) {
					return []byte("0, 1, NVIDIA H100 NVL, 95830, Disabled, Disabled\n"), nil
				},
				metadata: transport,
			}
			_, resolved := gpuWorker(isolation.ModeNone, 1)
			state := &State{Isolation: isolation.ModeNone}
			var logs bytes.Buffer
			prepareWorkerConfig(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), state, resolved, false, probe)
			got, set := state.NodeConfig.Kubelet.Labels[corev1.LabelInstanceTypeStable]
			if got != tc.want || set != (tc.want != "") || !maps.Equal(state.NodeConfig.Kubelet.Labels, resolved.GoalState.NodeStart.Kubelet.NodeLabels) {
				t.Fatalf("applied labels = %v, expected instance type %q: %s", state.NodeConfig.Kubelet.Labels, tc.want, logs.String())
			}
			if tc.want == "" && (!strings.Contains(logs.String(), "host-local IMDS") || !strings.Contains(logs.String(), "deadline exceeded")) {
				t.Fatalf("missing IMDS timeout warning: %s", logs.String())
			}
		})
	}
}

func TestGPUWorkerRegistration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		model string
		mib   int
		mig   string
		count int
		mode  isolation.Mode
		want  string
	}{
		{"NVIDIA H100 80GB HBM3", 81559, "Disabled", 8, isolation.ModeNSpawn, "flex-h100-80gb-8x"},
		{"NVIDIA H100 PCIe", 81494, "Disabled", 2, isolation.ModeContainer, "flex-h100-80gb-2x"},
		{"NVIDIA A100 80GB PCIe", 81920, "Disabled", 1, isolation.ModeNone, "flex-a100-80gb-1x"},
		{"NVIDIA A100-SXM4-80GB", 81159, "Disabled", 4, isolation.ModeNSpawn, "flex-a100-80gb-4x"},
		{"NVIDIA A10-24Q", 24512, "[N/A]", 1, isolation.ModeNSpawn, "flex-a10-24gb-1x"},
		{"NVIDIA A10", 23028, "N/A", 2, isolation.ModeContainer, "flex-a10-24gb-2x"},
		{"NVIDIA A10-24C", 24576, "Disabled", 4, isolation.ModeNone, "flex-a10-24gb-4x"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()

			cfg, resolved := gpuWorker(tc.mode, tc.count)
			node := resolved.GoalState.NodeStart
			want := maps.Clone(node.Kubelet.NodeLabels)
			want[corev1.LabelInstanceTypeStable] = tc.want
			var script strings.Builder
			script.WriteString(`#!/bin/sh
test "$#" = 2 &&
test "$1" = '--query-gpu=index,count,name,memory.total,mig.mode.current,mig.mode.pending' &&
test "$2" = '--format=csv,noheader,nounits' || exit 1
`)
			for i := range tc.count {
				fmt.Fprintf(&script, "echo '%d, %d, %s, %d, %s, %s'\n", i, tc.count, tc.model, tc.mib, tc.mig, tc.mig)
			}
			node.Nvidia.NvidiaSMIPath = filepath.Join(t.TempDir(), "nvidia-smi")
			if err := os.WriteFile(node.Nvidia.NvidiaSMIPath, []byte(script.String()), 0o700); err != nil {
				t.Fatal(err)
			}
			state := &State{Isolation: tc.mode, ActiveMachine: "kube1"}
			probe := gpuProbe{
				query:    queryNvidiaSMI,
				readFile: nonAzureHost,
				metadata: imdsTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("unexpected Azure metadata request on a third-party host")
					return nil, nil
				}),
			}
			prepareWorkerConfig(t.Context(), discardLogger(), state, resolved, false, probe)
			prepareWorkerConfig(t.Context(), discardLogger(), state, resolved, false, probe)
			if !maps.Equal(node.Kubelet.NodeLabels, want) || !maps.Equal(resolved.AgentConfig.Kubelet.Labels, want) {
				t.Fatalf("registration labels = %v, SDK labels = %v, want %v", node.Kubelet.NodeLabels, resolved.AgentConfig.Kubelet.Labels, want)
			}
			dropIn, err := nodestart.RenderNodeConfigDropIn(&node.Kubelet, "node1")
			if err != nil {
				t.Fatal(err)
			}
			for _, flag := range []string{
				"--node-labels=",
				"node.kubernetes.io/instance-type=" + tc.want,
				"kubernetes.azure.com/nodepool-type=FlexNodes",
				"kubernetes.azure.com/agentpool=flexpool",
				"workload=edge",
			} {
				if !bytes.Contains(dropIn, []byte(flag)) {
					t.Fatalf("missing %q from kubelet drop-in:\n%s", flag, dropIn)
				}
			}
			goal, err := aksmachine.GoalStateFromConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			custom := map[string]string{"workload": "edge"}
			if !maps.Equal(cfg.Node.Labels, custom) || !maps.Equal(goal.NodeLabels, custom) {
				t.Fatalf("registration labels leaked into config %v or Machine goal %v", cfg.Node.Labels, goal.NodeLabels)
			}
			active, err := registryAuthActive(t.Context(), cfg, &testStateStore{state: state})
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(active.Config.Kubelet.Labels, want) {
				t.Fatalf("registry-auth would rewrite labels as %v", active.Config.Kubelet.Labels)
			}
			if tc.mode == isolation.ModeNSpawn {
				if state.NodeConfig != nil {
					t.Fatal("nspawn must not retain the full runtime config")
				}
				return
			}
			applied, reapply, err := BootstrapState(state, &State{}, cfg)
			if err != nil || !reapply || !maps.Equal(applied.NodeConfig.Kubelet.Labels, want) {
				t.Fatalf("installed worker did not retain registration labels: reapply=%v, err=%v", reapply, err)
			}
		})
	}
}

func TestRejectPartialOrAmbiguousA10BeforeLabelSelection(t *testing.T) {
	t.Parallel()

	for _, row := range []string{
		"NVIDIA A10-4Q, 4096, [N/A], [N/A]",
		"NVIDIA A10-8Q, 8192, Disabled, Disabled",
		"NVIDIA A10, 12288, N/A, N/A",
		"NVIDIA A10-12Q, 24576, Disabled, Disabled",
		"NVIDIA A10-24Q, 12288, Disabled, Disabled",
		"NVIDIA A10, 81920, Disabled, Disabled",
		"NVIDIA A10, 24576, N/A, Enabled",
		"NVIDIA A10, 24576, [N/A], Disabled",
		"NVIDIA A10, 24576, Unknown, Unknown",
		"NVIDIA A100 80GB PCIe, 81920, [N/A], [N/A]",
	} {
		t.Run(row, func(t *testing.T) {
			t.Parallel()

			_, resolved := gpuWorker(isolation.ModeNSpawn, 1)
			probe := gpuProbe{
				readFile: func(string) ([]byte, error) { return []byte("azure"), nil },
				query: func(context.Context, string) ([]byte, error) {
					return []byte("0, 1, " + row), nil
				},
				metadata: imdsTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("unexpected VM size lookup for an ineligible GPU")
					return nil, nil
				}),
			}
			if sku, err := probe.instanceType(t.Context(), resolved.GoalState.NodeStart, false); err == nil || sku != "" {
				t.Fatalf("accepted invalid inventory: sku=%q, err=%v", sku, err)
			}
		})
	}
}

func TestGPUQueryLimits(t *testing.T) {
	t.Parallel()

	const row = "echo '0, 1, NVIDIA H100 PCIe, 81494, Disabled, Disabled'"
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"blocked", row + "\nexec sleep 30"},
		{"oversized", "printf '%5000s' ''\n" + row},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, resolved := gpuWorker(isolation.ModeNSpawn, 1)
			node := resolved.GoalState.NodeStart
			node.Nvidia.NvidiaSMIPath = filepath.Join(t.TempDir(), "nvidia-smi")
			script := "#!/bin/sh\n" + tc.script + "\n"
			if err := os.WriteFile(node.Nvidia.NvidiaSMIPath, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			probe := gpuProbe{query: queryNvidiaSMI, readFile: nonAzureHost}
			sku, err := probe.instanceType(ctx, node, false)
			if err == nil || sku != "" {
				t.Fatalf("accepted partial inventory: sku=%q, err=%v", sku, err)
			}
			if tc.name == "blocked" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("query did not honor parent deadline: %v", err)
			}
		})
	}
}

func TestGPUWorkerSkipsDetection(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		count         int
		containerized bool
		instanceType  string
		wantWarning   string
	}{
		{name: "no GPU"},
		{name: "explicit type", count: 1, instanceType: "Standard_NC24ads_A100_v4"},
		{name: "agent container", count: 1, containerized: true, wantWarning: "subset of host GPUs"},
		{name: "unsupported count", count: 3, wantWarning: "device count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, resolved := gpuWorker(isolation.ModeNSpawn, tc.count)
			labels := resolved.GoalState.NodeStart.Kubelet.NodeLabels
			if tc.instanceType != "" {
				labels[corev1.LabelInstanceTypeStable] = tc.instanceType
				resolved.AgentConfig.Kubelet.Labels[corev1.LabelInstanceTypeStable] = tc.instanceType
			}
			want := maps.Clone(labels)
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			state := &State{Isolation: isolation.ModeNSpawn}
			probe := gpuProbe{readFile: nonAzureHost, query: func(context.Context, string) ([]byte, error) {
				t.Fatal("unexpected NVIDIA query")
				return nil, nil
			}}
			prepareWorkerConfig(t.Context(), log, state, resolved, tc.containerized, probe)
			if !maps.Equal(labels, want) || !maps.Equal(resolved.AgentConfig.Kubelet.Labels, want) || state.NSpawnGPUInstanceType != "" {
				t.Fatalf("unexpected label change: %v", labels)
			}
			if !strings.Contains(buf.String(), tc.wantWarning) || (tc.wantWarning == "" && buf.Len() != 0) {
				t.Fatalf("unexpected log: %s", buf.String())
			}
		})
	}
}

func TestGPUWorkerRejectsUncertainInventory(t *testing.T) {
	t.Parallel()

	const first = "0, 2, NVIDIA H100 80GB HBM3, 81559, Disabled, Disabled\n"
	const second = "1, 2, NVIDIA H100 80GB HBM3, 81559, Disabled, Disabled\n"
	for _, tc := range []struct {
		name   string
		output string
		err    error
		reason string
	}{
		{"query failure with output", first + second, errors.New("driver error"), "query failed"},
		{"no output", "", nil, "rows"},
		{"truncated", first, nil, "rows"},
		{"extra row", first + second + second, nil, "rows"},
		{"duplicate index", first + first, nil, "index"},
		{"count mismatch", first + strings.Replace(second, "1, 2", "1, 4", 1), nil, "count"},
		{"missing field", first + "1, 2, NVIDIA H100 PCIe, 81559, Disabled", nil, "invalid"},
		{"unknown GPU", strings.ReplaceAll(first+second, "H100 80GB HBM3", "H100 unreleased"), nil, "unsupported NVIDIA GPU model"},
		{"A100 40GB", "0, 2, NVIDIA A100-SXM4-40GB, 40536, Disabled, Disabled\n" + second, nil, "memory"},
		{"H100 94GB", first + "1, 2, NVIDIA H100 NVL, 95830, Disabled, Disabled", nil, "memory"},
		{"invalid MiB", first + strings.Replace(second, "81559", "N/A", 1), nil, "memory"},
		{"MIG active", first + strings.Replace(second, "Disabled", "Enabled", 1), nil, "MIG"},
		{"MIG pending", first + strings.TrimSuffix(second, "Disabled\n") + "Enabled", nil, "MIG"},
		{"MIG unknown", first + strings.Replace(second, "Disabled", "[N/A]", 1), nil, "MIG"},
		{"mixed family", first + strings.Replace(second, "H100 80GB HBM3", "A100-SXM4-80GB", 1), nil, "mixed"},
		{"mixed variant", first + strings.Replace(second, "H100 80GB HBM3", "H100 PCIe", 1), nil, "mixed"},
		{"different totals", first + strings.Replace(second, "81559", "81051", 1), nil, "mixed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, resolved := gpuWorker(isolation.ModeNone, 2)
			want := maps.Clone(resolved.AgentConfig.Kubelet.Labels)
			state := &State{Isolation: isolation.ModeNone}
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			probe := gpuProbe{readFile: nonAzureHost, query: func(ctx context.Context, path string) ([]byte, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 5*time.Second || path != "/usr/bin/nvidia-smi" {
					t.Fatalf("unexpected query: deadline=%v path=%q", deadline, path)
				}
				return []byte(tc.output), tc.err
			}}
			prepareWorkerConfig(t.Context(), log, state, resolved, false, probe)
			if !strings.Contains(buf.String(), tc.reason) {
				t.Fatalf("expected warning containing %q, got %q", tc.reason, buf.String())
			}
			if !maps.Equal(resolved.GoalState.NodeStart.Kubelet.NodeLabels, want) || !maps.Equal(state.NodeConfig.Kubelet.Labels, want) {
				t.Fatal("uncertain inventory changed registration or applied labels")
			}
		})
	}
}
