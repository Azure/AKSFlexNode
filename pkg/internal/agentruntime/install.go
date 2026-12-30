package agentruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

// installBinaryTask supplies the worker-local executable used by kubelet's exec credentials.
type installBinaryTask struct {
	root isolation.NodeRoot
}

func (t *installBinaryTask) Name() string { return "install-binary-in-rootfs" }

func (t *installBinaryTask) Do(_ context.Context) error {
	selfPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve self executable: %w", err)
	}

	src, err := os.Open(selfPath) //nolint:gosec // path is from os.Executable(), not user input
	if err != nil {
		return fmt.Errorf("open self binary: %w", err)
	}
	defer func() { _ = src.Close() }()

	destination := t.root.Path("/usr/local/bin/aks-flex-node")
	rootPath := t.root.Path("/")
	relative, err := filepath.Rel(rootPath, destination)
	if err != nil {
		return fmt.Errorf("resolve worker binary path: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, "../") {
		// Native mode maps /usr/local/bin into the host agent's versioned layout.
		rootPath = filepath.Dir(filepath.Dir(destination))
		relative = filepath.Join("bin", "aks-flex-node")
		if err := os.MkdirAll(rootPath, 0o750); err != nil { //nolint:gosec // trusted native layout
			return fmt.Errorf("create native binary layout: %w", err)
		}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("open node rootfs: %w", err)
	}
	defer root.Close() //nolint:errcheck // copy result is authoritative

	if err := utilio.InstallFileInRoot(root, relative, src, 0o750, 1<<30); err != nil { //nolint:gosec // binary must be executable
		return fmt.Errorf("install worker binary: %w", err)
	}
	return nil
}
