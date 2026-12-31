package utilio

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/isolation/container"
	"github.com/Azure/unbounded/pkg/agent/isolation/none"
)

// OpenNodePath resolves a clean absolute or relative in-node path to a confined
// root and a relative path.
// Container host mounts and native versioned directories are explicit exceptions
// to the worker rootfs; callers must close the returned root. os.Root confines
// symlinks but not bind mounts within the rootfs.
func OpenNodePath(node isolation.NodeRoot, inNode string) (*os.Root, string, error) {
	clean := filepath.Clean(inNode)
	if clean != inNode || clean == "." || clean == "/" || !filepath.IsAbs(inNode) && !filepath.IsLocal(inNode) {
		return nil, "", fmt.Errorf("invalid node path %q", inNode)
	}
	inNode = filepath.Join("/", inNode)

	var base, relative string
	switch r := node.(type) {
	case isolation.DirRoot:
		base, relative = r.Dir, strings.TrimPrefix(inNode, "/")
		if !filepath.IsAbs(base) || filepath.Clean(base) == "/" {
			return nil, "", fmt.Errorf("invalid worker root %q", base)
		}
	case container.Root:
		if !filepath.IsAbs(r.Dir) || filepath.Clean(r.Dir) == "/" {
			return nil, "", fmt.Errorf("invalid container root %q", r.Dir)
		}
		base, relative = r.Dir, strings.TrimPrefix(inNode, "/")
		for _, mount := range container.SamePathMounts {
			if inNode == mount.Path || strings.HasPrefix(inNode, mount.Path+"/") {
				base = filepath.Join(r.HostRoot, mount.Path)
				relative = strings.TrimPrefix(strings.TrimPrefix(inNode, mount.Path), "/")
				if relative == "" {
					relative = "."
				}
				break
			}
		}
		if !filepath.IsAbs(base) {
			return nil, "", fmt.Errorf("invalid container root %q", base)
		}
	case none.Root:
		destination := r.Path(inNode)
		versionDir := r.Layout.VersionDir(r.Version)
		if rel, err := filepath.Rel(versionDir, destination); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			base, relative = versionDir, rel
			if err := os.MkdirAll(base, 0o750); err != nil { //nolint:gosec // trusted native version layout
				return nil, "", fmt.Errorf("create native version directory: %w", err)
			}
		} else {
			base = r.HostRoot
			if base == "" {
				base = "/"
			}
			var err error
			relative, err = filepath.Rel(base, destination)
			if err != nil || relative == ".." || strings.HasPrefix(relative, "../") {
				return nil, "", fmt.Errorf("node path %q is outside native host root %q: %v", inNode, base, err)
			}
		}
	default:
		return nil, "", fmt.Errorf("unsupported node root %T", node)
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", fmt.Errorf("open node root %q: %w", base, err)
	}
	return root, relative, nil
}
