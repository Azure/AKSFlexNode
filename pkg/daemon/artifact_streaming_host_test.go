package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Azure/unbounded/pkg/agent/isolation"
)

type streamingFixture struct {
	host        *streamingHost
	node        streamingNode
	devices     map[string]uint64
	permissions map[string]string
	calls       []string
	leaders     []string
	fail        string
	refreshes   int
}

func newStreamingFixture(t *testing.T, mode isolation.Mode) *streamingFixture {
	t.Helper()
	root := t.TempDir()
	f := &streamingFixture{
		node:        streamingNode{name: "kube1", mode: mode},
		devices:     map[string]uint64{},
		permissions: map[string]string{"/dev/kvm": "rwm"},
		leaders:     []string{"123"},
	}
	f.host = newStreamingHost(root, f.command, func(_ context.Context, _ streamingNode, count int) error {
		f.refreshes++
		if count != 3 {
			return fmt.Errorf("unexpected persistence device count %d", count)
		}
		if f.fail == "refresh" {
			return errors.New("injected refresh failure")
		}
		return nil
	})
	f.host.deviceID = func(path string) (uint64, error) {
		id, ok := f.devices[path]
		if !ok {
			return 0, os.ErrNotExist
		}
		return id, nil
	}
	writeStreamingFixture(t, f.host.path("/sys/module/nbd/parameters/nbds_max"), "1024\n")
	for i := range 3 {
		f.devices[f.host.path("/dev/nbd"+strconv.Itoa(i))] = uint64(100 + i)
	}
	return f
}

func writeStreamingFixture(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *streamingFixture) command(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)
	if f.fail != "" && strings.Contains(call, f.fail) {
		return "", errors.New("injected command failure")
	}
	switch {
	case name == "machinectl" && args[0] == "show":
		leader := f.leaders[0]
		if len(f.leaders) > 1 {
			f.leaders = f.leaders[1:]
		}
		return leader, nil
	case name == "machinectl" && args[0] == "bind":
		source := args[len(args)-2]
		f.devices[f.host.path("/proc/"+f.leaders[0]+"/root"+source)] = f.devices[f.host.path(source)]
	case slices.Contains(args, "GetUnit"):
		return `{"type":"o","data":["/org/freedesktop/systemd1/unit/systemd_2dnspawn"]}`, nil
	case slices.Contains(args, "get-property"):
		entries := make([][2]string, 0, len(f.permissions))
		for path, access := range f.permissions {
			entries = append(entries, [2]string{path, access})
		}
		data, err := json.Marshal(struct {
			Type string      `json:"type"`
			Data [][2]string `json:"data"`
		}{Type: "a(ss)", Data: entries})
		return string(data), err
	case slices.Contains(args, "SetUnitProperties"):
		index := slices.Index(args, "a(ss)")
		count, err := strconv.Atoi(args[index+1])
		if err != nil || count == 0 || count*2 != len(args)-index-2 {
			return "", fmt.Errorf("invalid additive device property: %v", args)
		}
		for i := 0; i < count; i++ {
			f.permissions[args[index+2+i*2]] = args[index+3+i*2]
		}
	}
	return "", nil
}

func TestStreamingHostPrepare(t *testing.T) {
	t.Parallel()
	for _, mode := range []isolation.Mode{isolation.ModeNSpawn, isolation.ModeNone} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			f := newStreamingFixture(t, mode)
			changed, err := f.host.prepare(t.Context(), f.node, 3)
			if err != nil || !changed {
				t.Fatalf("prepare = %v, %v", changed, err)
			}
			if mode == isolation.ModeNSpawn {
				for i := range 3 {
					path := "/dev/nbd" + strconv.Itoa(i)
					if f.permissions[path] != "rwm" {
						t.Errorf("missing device permission for %s", path)
					}
					if f.devices[f.host.path("/proc/123/root"+path)] != f.devices[f.host.path(path)] {
						t.Errorf("missing device binding for %s", path)
					}
				}
				if f.refreshes != 1 || f.permissions["/dev/kvm"] != "rwm" {
					t.Fatalf("refreshes=%d, permissions=%v", f.refreshes, f.permissions)
				}
			} else if f.refreshes != 0 || len(f.permissions) != 1 {
				t.Fatalf("native mode modified nspawn: %+v", f)
			}
			for _, call := range f.calls {
				if strings.Contains(call, "restart") || strings.Contains(call, "reboot") || strings.Contains(call, " start ") || strings.Contains(call, " stop ") || strings.Contains(call, "modprobe -r") {
					t.Errorf("disruptive command: %s", call)
				}
				if mode == isolation.ModeNone && (strings.HasPrefix(call, "machinectl") || strings.HasPrefix(call, "busctl") || strings.HasPrefix(call, "systemd-run")) {
					t.Errorf("native mode used nspawn command: %s", call)
				}
			}
			f.calls = nil
			changed, err = f.host.prepare(t.Context(), f.node, 3)
			if err != nil || changed {
				t.Fatalf("idempotent prepare = %v, %v", changed, err)
			}
			for _, call := range f.calls {
				if strings.Contains(call, " bind ") || strings.Contains(call, "SetUnitProperties") || strings.Contains(call, "blockdev") {
					t.Errorf("repeated mutation or probe after preparation: %s", call)
				}
			}
		})
	}
}

func TestStreamingHostFailureAndRetry(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"GetUnit", "get-property", "SetUnitProperties", " bind ", "blockdev", "refresh"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			f := newStreamingFixture(t, isolation.ModeNSpawn)
			f.fail = failure
			if _, err := f.host.prepare(t.Context(), f.node, 3); err == nil {
				t.Fatal("expected preparation failure")
			}
			if f.host.prepared != "" {
				t.Fatal("failed preparation was cached")
			}
			f.fail = ""
			if changed, err := f.host.prepare(t.Context(), f.node, 3); err != nil || !changed {
				t.Fatalf("retry = %v, %v", changed, err)
			}
		})
	}
}

func TestStreamingHostRejectsConflicts(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(*testing.T, *streamingFixture)
	}{
		{"insufficient loaded module", func(t *testing.T, f *streamingFixture) {
			writeStreamingFixture(t, f.host.path("/sys/module/nbd/parameters/nbds_max"), "1")
		}},
		{"different destination device", func(_ *testing.T, f *streamingFixture) {
			f.devices[f.host.path("/proc/123/root/dev/nbd0")] = 9999
		}},
		{"missing host device", func(_ *testing.T, f *streamingFixture) {
			delete(f.devices, f.host.path("/dev/nbd0"))
		}},
		{"configuration owned by another writer", func(t *testing.T, f *streamingFixture) {
			writeStreamingFixture(t, f.host.path("/etc/modprobe.d/aks-flex-node-streaming.conf"), "options nbd nbds_max=8\n")
		}},
		{"invalid slot", func(_ *testing.T, f *streamingFixture) {
			f.node.name = "../escape"
		}},
		{"unsupported isolation", func(_ *testing.T, f *streamingFixture) {
			f.node.mode = isolation.ModeContainer
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newStreamingFixture(t, isolation.ModeNSpawn)
			tc.setup(t, f)
			if _, err := f.host.prepare(t.Context(), f.node, 3); err == nil {
				t.Fatal("expected explicit conflict")
			}
			for _, call := range f.calls {
				if strings.Contains(call, "SetUnitProperties") || strings.Contains(call, " bind ") || strings.Contains(call, "modprobe -r") {
					t.Errorf("mutated live devices after conflict: %s", call)
				}
			}
		})
	}
}

func TestStreamingHostLeaderChange(t *testing.T) {
	t.Parallel()
	f := newStreamingFixture(t, isolation.ModeNSpawn)
	f.leaders = []string{"123", "456"}
	if _, err := f.host.prepare(t.Context(), f.node, 3); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("expected leader change, got %v", err)
	}
	if f.host.prepared != "" || f.refreshes != 0 {
		t.Fatal("stale worker preparation was persisted")
	}
	if changed, err := f.host.prepare(t.Context(), f.node, 3); err != nil || !changed {
		t.Fatalf("replacement retry = %v, %v", changed, err)
	}
}

func TestStreamingHostLoadsModule(t *testing.T) {
	t.Parallel()
	f := newStreamingFixture(t, isolation.ModeNone)
	path := f.host.path("/sys/module/nbd/parameters/nbds_max")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	run := f.host.run
	f.host.run = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "modprobe" {
			writeStreamingFixture(t, path, "1024\n")
		}
		return run(ctx, name, args...)
	}
	if _, err := f.host.prepare(t.Context(), f.node, 3); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(f.calls, "modprobe nbd nbds_max=1024") || !slices.Contains(f.calls, "udevadm settle --timeout=10") {
		t.Fatalf("missing module preparation: %v", f.calls)
	}
}

func TestStreamingHostRepairsLostGrantAndBinding(t *testing.T) {
	t.Parallel()
	f := newStreamingFixture(t, isolation.ModeNSpawn)
	if _, err := f.host.prepare(t.Context(), f.node, 3); err != nil {
		t.Fatal(err)
	}
	delete(f.permissions, "/dev/nbd0")
	delete(f.devices, f.host.path("/proc/123/root/dev/nbd1"))
	if changed, err := f.host.prepare(t.Context(), f.node, 3); err != nil || !changed {
		t.Fatalf("repair = %v, %v", changed, err)
	}
	if f.permissions["/dev/nbd0"] != "rwm" || f.refreshes != 2 {
		t.Fatal("did not repair lost device access")
	}
}

func TestStreamingDeviceIDRejectsNonBlockDevices(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	file := filepath.Join(root, "regular")
	writeStreamingFixture(t, file, "not a device")
	link := filepath.Join(root, "symlink")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, link, filepath.Join(root, "missing")} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			if _, err := streamingDeviceID(path); err == nil {
				t.Fatal("accepted a non-block device")
			}
		})
	}
}

func TestStreamingHostRejectsMalformedDevicePolicy(t *testing.T) {
	t.Parallel()
	f := newStreamingFixture(t, isolation.ModeNSpawn)
	run := f.host.run
	f.host.run = func(ctx context.Context, name string, args ...string) (string, error) {
		if slices.Contains(args, "get-property") {
			return `{}`, nil
		}
		return run(ctx, name, args...)
	}
	if _, err := f.host.prepare(t.Context(), f.node, 3); err == nil {
		t.Fatal("accepted malformed device permission response")
	}
	if len(f.permissions) != 1 || f.host.prepared != "" {
		t.Fatal("changed permissions after malformed policy response")
	}
}
