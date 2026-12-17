package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/internal/agentdeployment"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilexec"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/phases"
	"github.com/Azure/unbounded/pkg/agent/phases/rootfs"
)

const streamingRequest = "var/lib/gantry/snapshotter-config/host-preparation-request"

type streamingNode struct {
	name   string
	mode   isolation.Mode
	config *config.Config
	state  *State
}

func streamingRequested(root string) (int, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return 0, fmt.Errorf("open streaming worker root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	file, err := dir.OpenFile(streamingRequest, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read streaming host preparation request: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("inspect streaming request: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("streaming host preparation request must be a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil {
		return 0, fmt.Errorf("read streaming device count: %w", err)
	}
	value := strings.TrimSpace(string(data))
	count, err := strconv.Atoi(value)
	nonDecimal := strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) >= 0
	if err != nil || nonDecimal || len(data) > 32 || count < 1 || count > 1024 {
		return 0, fmt.Errorf("streaming host preparation requires a device count between 1 and 1024")
	}
	return count, nil
}

func streamingWorkerRoot(prefix string, node streamingNode) (string, error) {
	switch node.mode {
	case isolation.ModeNSpawn:
		if !validActiveMachine(node.name) {
			return "", fmt.Errorf("invalid streaming worker slot %q", node.name)
		}
		return filepath.Join(prefix, "var/lib/machines", node.name), nil
	case isolation.ModeNone:
		if prefix == "" {
			return "/", nil
		}
		return prefix, nil
	default:
		return "", fmt.Errorf("artifact streaming host preparation does not support isolation %q", node.mode)
	}
}

func streamingPass(ctx context.Context, cfg *config.Config, store stateStore, prefix string, gate *startupGate, lifecycle lifecycleLock, prepare func(context.Context, streamingNode, int) (bool, error)) (bool, error) {
	if !gate.isOpen() {
		return false, nil
	}
	unlock, err := lifecycle.lockWithin(ctx, 5*time.Second)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !gate.isOpen() {
		return false, nil
	}
	applied, err := activeMachineFromStore(ctx, store)
	if err != nil {
		return false, err
	}
	mode := applied.State.Isolation
	if mode == "" {
		mode = cfg.Bootstrap.Isolation
	}
	node := streamingNode{name: applied.Name, mode: mode, config: cfg, state: applied.State}
	root, err := streamingWorkerRoot(prefix, node)
	if err != nil {
		return false, err
	}
	count, err := streamingRequested(root)
	if err != nil || count == 0 {
		return false, err
	}
	return prepare(ctx, node, count)
}

func runArtifactStreaming(ctx context.Context, log *slog.Logger, cfg *config.Config, store stateStore, gate *startupGate, lifecycle lifecycleLock) {
	if cfg.Bootstrap.Isolation == isolation.ModeContainer {
		log.Debug("Artifact streaming host preparation is not supported for experimental container isolation")
		return
	}
	prefix := ""
	if agentdeployment.Containerized() {
		prefix = "/host"
	}
	host := newStreamingHost(prefix, func(ctx context.Context, name string, args ...string) (string, error) {
		if prefix != "" {
			args = append([]string{name}, args...)
			name = "host-exec"
		}
		return utilexec.OutputCmd(ctx, log, name, args...)
	}, func(ctx context.Context, node streamingNode, count int) error {
		applied := node.state.NodeConfig
		if applied == nil {
			applied = config.ToAgentConfig(node.config, node.name)
		}
		resolved, err := goalstates.ResolveNSpawnConfig(applied, node.name)
		if err != nil {
			return fmt.Errorf("resolve streaming device bindings: %w", err)
		}
		// A containerized agent's private /dev may predate module loading.
		for i := range count {
			resolved.HostDevices.Additional = append(resolved.HostDevices.Additional, "/dev/nbd"+strconv.Itoa(i))
		}
		return phases.Serial(log,
			rootfs.EnsureNSpawnLifecycleHelperFor(resolved),
			rootfs.EnsureNSpawnConfig(log, resolved),
		).Do(ctx)
	})
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		// The container entrypoint exposes worker roots at their normal paths,
		// including when the host moved /var/lib/machines to another disk.
		changed, err := streamingPass(passCtx, cfg, store, "", gate, lifecycle, host.prepare)
		cancel()
		if err != nil && !errors.Is(err, errLifecycleBusy) && ctx.Err() == nil {
			log.Error("Artifact streaming host preparation failed; will retry", "error", err)
		} else if changed {
			log.Info("Artifact streaming host devices prepared without restarting the worker")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
