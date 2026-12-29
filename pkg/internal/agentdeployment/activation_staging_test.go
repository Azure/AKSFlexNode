package agentdeployment

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/agentbinary"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

func TestFlexActivationStaging(t *testing.T) {
	t.Parallel()

	const childRoot = "FLEX_ACTIVATION_TEST_ROOT"
	if root := os.Getenv(childRoot); root != "" {
		runFlexActivationStaging(t, root, os.Getenv("FLEX_ACTIVATION_TEST_MODE"))
		return
	}

	for _, mode := range []string{"direct", "managed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			temp := filepath.Join(root, "system-temp")
			if mode == "direct" {
				if err := os.WriteFile(temp, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(temp, 0o750); err != nil {
				t.Fatal(err)
			}
			// Isolate the temp environment in a child, not in this process or
			// in the activation implementation.
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFlexActivationStaging$", "-test.v")
			cmd.Env = append(os.Environ(), childRoot+"="+root, "FLEX_ACTIVATION_TEST_MODE="+mode, "TMPDIR="+temp)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("activation child: %v\n%s", err, output)
			}
		})
	}
}

func runFlexActivationStaging(t *testing.T, root, mode string) {
	t.Helper()

	paths := UpgradePathsUnder(filepath.Join(root, "host"))
	paths.SignalPath = filepath.Join(root, "signal.json")
	if err := os.MkdirAll(filepath.Dir(paths.BinaryPath), 0o750); err != nil {
		t.Fatal(err)
	}
	legacy := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(paths.BinaryPath, legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(root, "executed")
	candidate := []byte("#!/bin/sh\nprintf '%s\\n' \"$0\" >> '" + trace + "'\n[ \"$1\" = version ]\n")

	switch mode {
	case "direct":
		candidatePath := filepath.Join(root, "candidate")
		if err := os.WriteFile(candidatePath, candidate, 0o755); err != nil {
			t.Fatal(err)
		}
		opts := HostAgentActivationOptions(paths, candidatePath)
		opts.LockPath = filepath.Join(root, "activation.lock")
		service := &stagingDaemonService{}
		if _, err := agentbinary.PreflightHostDaemonActivation(t.Context(), opts, service); err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if _, err := os.Stat(filepath.Dir(paths.BluePath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight created layout: %v", err)
		}
		result, err := agentbinary.ActivateHostDaemon(t.Context(), discardLogger(), opts, service)
		if err != nil {
			t.Fatalf("ActivateHostDaemon with Flex options: %v", err)
		}
		if !result.Initialized || !result.Changed || service.restarts != 1 || service.healthy != paths.GreenPath {
			t.Fatalf("activation result = %+v, service = %+v", result, service)
		}
	case "managed":
		member, err := config.AgentBinaryArchiveMember(runtime.GOOS, runtime.GOARCH)
		if err != nil {
			t.Fatal(err)
		}
		var archive bytes.Buffer
		gz := gzip.NewWriter(&archive)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: member, Mode: 0o755, Size: int64(len(candidate))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(candidate); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, err := w.Write(archive.Bytes()); err != nil {
				t.Errorf("serve archive: %v", err)
			}
		}))
		defer server.Close()
		if err := ensureUpgradeLayout(t.Context(), discardLogger(), paths); err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(archive.Bytes()))
		if err := installAndSwitchBinary(t.Context(), discardLogger(), server.URL+"/agent.tar.gz", digest, paths, isolation.ModeNSpawn); err != nil {
			t.Fatalf("managed archive activation: %v", err)
		}
		entries, err := os.ReadDir(os.TempDir())
		if err != nil || len(entries) != 0 {
			t.Fatalf("download temp cleanup: entries = %v, error = %v", entries, err)
		}
	default:
		t.Fatalf("unexpected activation mode %q", mode)
	}

	assertResolvedPath(t, paths.CurrentPath, paths.GreenPath)
	assertResolvedPath(t, paths.LastGoodPath, paths.BluePath)
	gotLegacy, err := os.ReadFile(paths.BluePath)
	if err != nil || !bytes.Equal(gotLegacy, legacy) {
		t.Fatalf("last-good content = %q, error = %v", gotLegacy, err)
	}
	executed, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Split(strings.TrimSpace(string(executed)), "\n")[0]
	if mode == "direct" {
		if filepath.Dir(filepath.Dir(first)) != filepath.Dir(paths.BluePath) {
			t.Fatalf("private snapshot %q is not beside the slots", first)
		}
		if _, err := os.Stat(filepath.Dir(first)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("private snapshot was not cleaned: %v", err)
		}
	} else if first != paths.GreenPath {
		t.Fatalf("managed verification executed %q, want installed slot %q", first, paths.GreenPath)
	}
	entries, err := os.ReadDir(filepath.Dir(paths.BluePath))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "activation-") || strings.HasPrefix(entry.Name(), ".agent-upgrade-") {
			t.Fatalf("left a staged executable behind: %s", entry.Name())
		}
	}
}

type stagingDaemonService struct {
	restarts int
	healthy  string
}

func (*stagingDaemonService) Preflight(context.Context, string) (agentbinary.ServicePlan, error) {
	return agentbinary.ServicePlan{}, nil
}
func (*stagingDaemonService) Prepare(context.Context, string) error { return nil }
func (*stagingDaemonService) Reload(context.Context) error          { return nil }
func (s *stagingDaemonService) Restart(context.Context) error {
	s.restarts++
	return nil
}
func (s *stagingDaemonService) WaitHealthy(_ context.Context, path string) error {
	s.healthy = path
	return nil
}
