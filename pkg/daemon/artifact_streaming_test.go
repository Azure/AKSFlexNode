package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

func TestStreamingRequested(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		content string
		want    int
		bad     bool
	}{
		{"minimum", "1\n", 1, false},
		{"normal", "64\n", 64, false},
		{"maximum", "1024\n", 1024, false},
		{"zero", "0\n", 0, true},
		{"excessive", "1025\n", 0, true},
		{"negative", "-1\n", 0, true},
		{"signed", "+1\n", 0, true},
		{"empty", "", 0, true},
		{"text", "invalid", 0, true},
		{"oversized", strings.Repeat("0", 40) + "64\n", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeStreamingFixture(t, filepath.Join(root, streamingRequest), tc.content)
			got, err := streamingRequested(root)
			if (err != nil) != tc.bad || got != tc.want {
				t.Fatalf("request = %d, %v; want %d, error=%v", got, err, tc.want, tc.bad)
			}
		})
	}
}

func TestStreamingRequestedAbsentAndUnsafeFiles(t *testing.T) {
	t.Parallel()
	t.Run("absent", func(t *testing.T) {
		t.Parallel()
		if got, err := streamingRequested(t.TempDir()); got != 0 || err != nil {
			t.Fatalf("missing request = %d, %v", got, err)
		}
	})
	t.Run("escaping symlink", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "request")
		writeStreamingFixture(t, outside, "64\n")
		request := filepath.Join(root, streamingRequest)
		if err := os.MkdirAll(filepath.Dir(request), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, request); err != nil {
			t.Fatal(err)
		}
		if _, err := streamingRequested(root); err == nil {
			t.Fatal("followed request outside worker root")
		}
	})
	t.Run("named pipe", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		request := filepath.Join(root, streamingRequest)
		if err := os.MkdirAll(filepath.Dir(request), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(request, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := streamingRequested(root); err == nil {
			t.Fatal("accepted a non-regular request")
		}
	})
}

func TestStreamingPassUsesAppliedSlotAndLifecycleLock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeStreamingFixture(t, filepath.Join(root, "var/lib/machines/kube2", streamingRequest), "64\n")
	writeStreamingFixture(t, filepath.Join(root, "var/lib/machines/kube1", streamingRequest), "1024\n")
	cfg := &config.Config{}
	cfg.Bootstrap.Isolation = isolation.ModeNone
	store := &testStateStore{state: &State{ActiveMachine: "kube2", Isolation: isolation.ModeNSpawn}}
	gate := newStartupGate()
	lock := newLifecycleLock()
	calls := 0
	prepare := func(_ context.Context, node streamingNode, count int) (bool, error) {
		calls++
		if node.name != "kube2" || node.mode != isolation.ModeNSpawn || count != 64 {
			t.Fatalf("wrong applied worker: %+v, count=%d", node, count)
		}
		if lock.tryLock() {
			lock.unlock()
			t.Fatal("preparation did not hold lifecycle lock")
		}
		return true, nil
	}
	if changed, err := streamingPass(t.Context(), cfg, store, root, gate, lock, prepare); changed || err != nil || calls != 0 {
		t.Fatalf("closed gate pass = %v, %v, calls=%d", changed, err, calls)
	}
	gate.open()
	if changed, err := streamingPass(t.Context(), cfg, store, root, gate, lock, prepare); !changed || err != nil || calls != 1 {
		t.Fatalf("active pass = %v, %v, calls=%d", changed, err, calls)
	}
	if err := os.Remove(filepath.Join(root, "var/lib/machines/kube2", streamingRequest)); err != nil {
		t.Fatal(err)
	}
	if changed, err := streamingPass(t.Context(), cfg, store, root, gate, lock, prepare); changed || err != nil || calls != 1 {
		t.Fatalf("withdrawn request pass = %v, %v, calls=%d", changed, err, calls)
	}
	if !lock.tryLock() {
		t.Fatal("pass did not release lifecycle lock")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := streamingPass(ctx, cfg, store, root, gate, lock, prepare); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended lifecycle lock = %v", err)
	}
	lock.unlock()
}

func TestStreamingPassNativeAndInvalidState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		state *State
		bad   bool
	}{
		{"native", &State{ActiveMachine: "kube1", Isolation: isolation.ModeNone}, false},
		{"legacy mode", &State{ActiveMachine: "kube1"}, false},
		{"missing state", nil, true},
		{"invalid slot", &State{ActiveMachine: "../kube1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeStreamingFixture(t, filepath.Join(root, streamingRequest), "64\n")
			cfg := &config.Config{}
			cfg.Bootstrap.Isolation = isolation.ModeNone
			gate := newStartupGate()
			gate.open()
			called := false
			_, err := streamingPass(t.Context(), cfg, &testStateStore{state: tc.state}, root, gate, newLifecycleLock(), func(_ context.Context, node streamingNode, count int) (bool, error) {
				called = true
				if node.mode != isolation.ModeNone || count != 64 {
					t.Fatalf("native request = %+v, %d", node, count)
				}
				return true, nil
			})
			if (err != nil) != tc.bad || called == tc.bad {
				t.Fatalf("pass = %v, called=%v; want error=%v", err, called, tc.bad)
			}
		})
	}
}
