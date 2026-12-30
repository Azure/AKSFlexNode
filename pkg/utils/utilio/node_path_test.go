package utilio

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/isolation/container"
	"github.com/Azure/unbounded/pkg/agent/isolation/none"
)

func TestOpenNodePathMapsBackends(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"nspawn", "container rootfs", "container host mount", "container mount prefix", "native host", "native version"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, host := t.TempDir(), t.TempDir()
			var node isolation.NodeRoot
			inNode := "/etc/worker.conf"
			want := filepath.Join(dir, "etc/worker.conf")
			switch name {
			case "nspawn":
				node = isolation.DirRoot{Dir: dir}
			case "container rootfs":
				node = container.Root{Dir: dir, HostRoot: host}
			case "container host mount":
				node = container.Root{Dir: dir, HostRoot: host}
				inNode = "/etc/containerd/certs.d/example/hosts.toml"
				want = filepath.Join(host, "etc/containerd/certs.d/example/hosts.toml")
				if err := os.MkdirAll(filepath.Join(host, "etc/containerd/certs.d"), 0o750); err != nil {
					t.Fatal(err)
				}
			case "container mount prefix":
				node = container.Root{Dir: dir, HostRoot: host}
				inNode = "/opt/cnix/worker.conf"
				want = filepath.Join(dir, "opt/cnix/worker.conf")
			case "native host":
				node = none.Root{HostRoot: host, Layout: none.Layout{Base: dir}, Version: "v1"}
				want = filepath.Join(host, "etc/worker.conf")
			case "native version":
				layout := none.Layout{Base: dir}
				node = none.Root{HostRoot: host, Layout: layout, Version: "v1"}
				inNode = "/usr/local/bin/aks-flex-node"
				want = filepath.Join(layout.VersionDir("v1"), "bin/aks-flex-node")
			}

			root, relative, err := OpenNodePath(node, inNode)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if err := WriteFileInRoot(root, relative, []byte("worker"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(want); err != nil || string(got) != "worker" {
				t.Fatalf("mapped file = %q, %v; want %s", got, err, want)
			}
		})
	}
}

func TestOpenNodePathRejectsInvalidPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"etc/worker.conf", "/etc/../host.conf", "/"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			root, _, err := OpenNodePath(isolation.DirRoot{Dir: t.TempDir()}, path)
			if root != nil {
				_ = root.Close()
			}
			if err == nil {
				t.Fatalf("accepted invalid node path %q", path)
			}
		})
	}
	if root, _, err := OpenNodePath(isolation.DirRoot{Dir: "/"}, "/etc/worker.conf"); err == nil {
		_ = root.Close()
		t.Fatal("accepted host root as worker root")
	}
}
