package npd

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"text/template"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/phases"
)

//go:embed assets/node-problem-detector.service
var serviceTemplate string

const systemdUnitNPD = "node-problem-detector.service"

var tmpl = template.Must(template.New("npd-service").Parse(serviceTemplate))

type startTask struct {
	log            *slog.Logger
	apiServer      string
	kubeconfigPath string
	root           isolation.NodeRoot
	nodeName       string
	binaryPath     string
	run            func(context.Context, *slog.Logger, ...string) (string, error)
}

// Start renders NPD through root and manages it through the node's executor.
// Mode selects the executable path visible to that executor, not the agent.
func Start(log *slog.Logger, cfg *config.Config, root isolation.NodeRoot, nodeStart *goalstates.NodeStart, mode isolation.Mode) phases.Task {
	if disabledForOfflineArtifacts(cfg) {
		return disabledTask{name: "start-npd", log: log}
	}

	binaryPath := "/" + npdBinaryPath
	if mode == isolation.ModeNone {
		binaryPath = root.Path(binaryPath)
	}

	return &startTask{
		log:            log,
		apiServer:      nodeStart.Kubelet.APIServer,
		kubeconfigPath: goalstates.KubeletKubeconfigPath,
		root:           root,
		nodeName:       nodeStart.NodeName,
		binaryPath:     binaryPath,
		run:            nodeStart.Exec,
	}
}

func (t *startTask) Name() string { return "start-npd" }

func (t *startTask) Do(ctx context.Context) error {
	serviceUpdated, err := t.ensureServiceFile()
	if err != nil {
		return fmt.Errorf("ensure npd service file: %w", err)
	}

	return t.ensureSystemdUnit(ctx, serviceUpdated)
}

func (t *startTask) ensureServiceFile() (updated bool, err error) {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, map[string]any{
		"NPDBinaryPath":  t.binaryPath,
		"APIServerURL":   t.apiServer,
		"KubeconfigPath": t.kubeconfigPath,
		"NPDConfigPath":  npdConfigPath,
		"NodeName":       t.nodeName,
	}); err != nil {
		return false, fmt.Errorf("render npd service template: %w", err)
	}

	root, servicePath, err := utilio.OpenNodePath(t.root, filepath.Join("/etc/systemd/system", systemdUnitNPD))
	if err != nil {
		return false, fmt.Errorf("open npd service path: %w", err)
	}
	defer root.Close() //nolint:errcheck // read/write result is authoritative

	file, err := root.OpenFile(servicePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// fall through to create
	case err != nil:
		return false, err
	default:
		info, statErr := file.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			return false, fmt.Errorf("npd service is not a regular file: %v", statErr)
		}
		current, readErr := io.ReadAll(io.LimitReader(file, 64<<10))
		if err := errors.Join(readErr, file.Close()); err != nil {
			return false, err
		}
		if bytes.Equal(bytes.TrimSpace(current), bytes.TrimSpace(buf.Bytes())) {
			return false, nil
		}
	}

	if err := utilio.WriteFileInRoot(root, servicePath, buf.Bytes(), 0o644); err != nil { //nolint:gosec // service files must be world-readable
		return false, err
	}
	return true, nil
}

func (t *startTask) ensureSystemdUnit(ctx context.Context, restart bool) error {
	_, err := t.run(ctx, t.log, "systemctl", "is-active", systemdUnitNPD)

	switch {
	case err != nil:
		// Unit not active (or not loaded). Reload and start.
		if _, reloadErr := t.run(ctx, t.log, "systemctl", "daemon-reload"); reloadErr != nil {
			return fmt.Errorf("reload NPD unit %s: %w", systemdUnitNPD, reloadErr)
		}
		if _, startErr := t.run(ctx, t.log, "systemctl", "enable", "--now", systemdUnitNPD); startErr != nil {
			return fmt.Errorf("start NPD unit %s: %w", systemdUnitNPD, startErr)
		}
		return nil
	default:
		if restart {
			if _, restartErr := t.run(ctx, t.log, "systemctl", "restart", systemdUnitNPD); restartErr != nil {
				return fmt.Errorf("restart NPD unit %s: %w", systemdUnitNPD, restartErr)
			}
		}
		return nil
	}
}
