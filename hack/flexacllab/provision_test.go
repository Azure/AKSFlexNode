package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildContextState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path   string
		unsafe bool
	}{
		{"pkg/lab-state", true}, {"cmd/nested/lab", true}, {"scripts", true},
		{"linked-pkg/lab", true}, {"pkg-other/lab", false}, {".flexacllab", false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, dir := range []string{"cmd", "pkg", "scripts"} {
				if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"go.mod", "scripts/bootstrap.sh", "scripts/aks-flex-node-agent-container.bu"} {
				if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for alias, target := range map[string]string{"linked-pkg": "pkg", "source": "."} {
				if err := os.Symlink(target, filepath.Join(root, alias)); err != nil {
					t.Fatal(err)
				}
			}
			l := newTestLab(t)
			l.dir = filepath.Join(root, tc.path)
			if err := os.MkdirAll(l.dir, 0700); err != nil {
				t.Fatal(err)
			}
			err := l.resolveSource(selection{Source: filepath.Join(root, "source")})
			if (err != nil) != tc.unsafe || (err != nil && !strings.Contains(err.Error(), "--state-dir")) {
				t.Fatalf("resolveSource: %v", err)
			}
		})
	}
}

func TestKindPeerRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, hostLink string
		remoteIndex    int
		move, ok       bool
	}{
		{"interrupted before migration", `"link":"peer"`, 7, true, true},
		{"already migrated", `"link_netnsid":0,"link_index":8`, 7, false, true},
		{"unrelated peer", `"link":"other"`, 12, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			moved := false
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				switch {
				case slices.Contains(c.Args, "nsenter"):
					return fmt.Appendf(nil, `[{"linkinfo":{"info_kind":"veth"},"link_index":%d}]`, tc.remoteIndex), nil
				case slices.Contains(c.Args, "show"):
					return fmt.Appendf(nil, `[{"ifindex":7,"ifalias":%q,"linkinfo":{"info_kind":"veth"},%s}]`, l.Owner, tc.hostLink), nil
				case slices.Contains(c.Args, "netns"):
					moved = true
					return nil, nil
				default:
					t.Fatal("unexpected network operation")
					return nil, nil
				}
			}
			if err := l.attachPeer("101", "peer"); (err == nil) != tc.ok || moved != tc.move {
				t.Fatalf("moved=%t err=%v", moved, err)
			}
		})
	}
}

func TestRegistrySweepFailure(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	var restarted bool
	l.execute = func(c *exec.Cmd) ([]byte, error) {
		switch c.Args[1] {
		case "ps":
			return []byte("owned"), nil
		case "stop":
			return nil, nil
		case "run":
			return nil, errors.New("failed sweep")
		case "start":
			restarted = true
			return nil, nil
		default:
			t.Fatal("must not transfer a registry after failed garbage collection")
			return nil, nil
		}
	}
	if _, err := l.serveImage("local", artifact{registryPort: "5555"}); err == nil || !restarted {
		t.Fatalf("restarted=%t err=%v", restarted, err)
	}
}
