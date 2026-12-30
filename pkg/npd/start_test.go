package npd

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/isolation/container"
	"github.com/Azure/unbounded/pkg/agent/isolation/none"
)

// wantKubeconfigPath is the path the kubelet actually writes its kubeconfig to.
// The historical bug used a doubled segment ("/var/lib/kubelet/kubelet/kubeconfig"),
// which made node-problem-detector panic on startup and crash-loop forever:
//
//	panic: stat /var/lib/kubelet/kubelet/kubeconfig: no such file or directory
const wantKubeconfigPath = "/var/lib/kubelet/kubeconfig"

// TestCanonicalKubeletKubeconfigPath guards the value of the shared library
// constant so the doubled-segment typo cannot reappear from a dependency bump.
func TestCanonicalKubeletKubeconfigPath(t *testing.T) {
	t.Parallel()
	if goalstates.KubeletKubeconfigPath != wantKubeconfigPath {
		t.Fatalf("goalstates.KubeletKubeconfigPath = %q, want %q",
			goalstates.KubeletKubeconfigPath, wantKubeconfigPath)
	}
}

// TestRenderedNPDUnitUsesCanonicalKubeconfig drives Start() through the real
// service-file rendering and asserts on the kubeconfig path that ends up in the
// node-problem-detector systemd unit's ExecStart. Asserting on the rendered unit
// (the externally observable artifact) rather than internal fields keeps the
// test stable across refactors while still exercising the Start() wiring.
func TestRenderedNPDUnitUsesCanonicalKubeconfig(t *testing.T) {
	t.Parallel()
	for _, mode := range []isolation.Mode{isolation.ModeNSpawn, isolation.ModeContainer, isolation.ModeNone} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			machineDir := t.TempDir()
			var root isolation.NodeRoot = isolation.DirRoot{Dir: machineDir}
			binaryPath := filepath.Join("/", npdBinaryPath)
			switch mode {
			case isolation.ModeContainer:
				root = container.Root{SlotName: "kube1", Dir: machineDir, HostRoot: t.TempDir()}
			case isolation.ModeNone:
				root = none.Root{HostRoot: machineDir, Layout: none.Layout{Base: t.TempDir()}, Version: "v1"}
				binaryPath = filepath.Join(machineDir, npdBinaryPath)
			}

			nodeStart := &goalstates.NodeStart{
				MachineDir:  t.TempDir(),
				MachineName: "kube1",
				NodeName:    "vm-e2e-token-1781659839",
				Kubelet: goalstates.Kubelet{
					APIServer: "https://example.hcp.westus.azmk8s.io:443",
				},
			}
			task, ok := Start(slog.Default(), &config.Config{}, root, nodeStart, mode).(*startTask)
			if !ok {
				t.Fatal("Start did not return *startTask")
			}
			if _, err := task.ensureServiceFile(); err != nil {
				t.Fatalf("ensureServiceFile: %v", err)
			}

			unitPath := filepath.Join(machineDir, "etc/systemd/system", systemdUnitNPD)
			data, err := os.ReadFile(unitPath) //nolint:gosec // path built from test TempDir
			if err != nil {
				t.Fatalf("read rendered unit: %v", err)
			}
			rendered := string(data)

			if !strings.Contains(rendered, "ExecStart="+binaryPath+" ") {
				t.Fatalf("rendered unit missing executable path %s:\n%s", binaryPath, rendered)
			}
			if !strings.Contains(rendered, "auth="+wantKubeconfigPath) {
				t.Fatalf("rendered unit missing auth=%s:\n%s", wantKubeconfigPath, rendered)
			}
			if strings.Contains(rendered, "kubelet/kubelet") {
				t.Fatalf("rendered unit contains doubled 'kubelet' segment:\n%s", rendered)
			}
			if !strings.Contains(rendered, "--hostname-override=vm-e2e-token-1781659839") {
				t.Fatalf("rendered unit missing hostname override:\n%s", rendered)
			}
		})
	}
}

func TestNPDUnitCannotEscapeWorkerRoot(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"parent symlink", "unit symlink"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, outside := t.TempDir(), t.TempDir()
			unit := filepath.Join(outside, systemdUnitNPD)
			if err := os.WriteFile(unit, []byte("host unit"), 0o644); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "parent symlink":
				if err := os.MkdirAll(filepath.Join(dir, "etc/systemd"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dir, "etc/systemd/system")); err != nil {
					t.Fatal(err)
				}
			case "unit symlink":
				target := filepath.Join(dir, "etc/systemd/system")
				if err := os.MkdirAll(target, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(unit, filepath.Join(target, systemdUnitNPD)); err != nil {
					t.Fatal(err)
				}
			}
			task := &startTask{root: isolation.DirRoot{Dir: dir}}
			if _, err := task.ensureServiceFile(); err == nil {
				t.Fatal("accepted escaping worker unit path")
			}
			content, err := os.ReadFile(unit)
			if err != nil || string(content) != "host unit" {
				t.Fatalf("host unit = %q, %v", content, err)
			}
		})
	}
}
