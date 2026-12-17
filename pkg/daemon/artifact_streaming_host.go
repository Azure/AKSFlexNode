package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

type streamingCommand func(context.Context, string, ...string) (string, error)

type streamingHost struct {
	prefix   string
	run      streamingCommand
	refresh  func(context.Context, streamingNode, int) error
	deviceID func(string) (uint64, error)
	prepared string
}

func newStreamingHost(prefix string, run streamingCommand, refresh func(context.Context, streamingNode, int) error) *streamingHost {
	return &streamingHost{prefix: prefix, run: run, refresh: refresh, deviceID: streamingDeviceID}
}

func streamingDeviceID(path string) (uint64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		return 0, fmt.Errorf("%s is not a block device", path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("cannot inspect block device %s", path)
	}
	return uint64(stat.Rdev), nil
}

func (h *streamingHost) path(path string) string {
	return filepath.Join(h.prefix, path)
}

func (h *streamingHost) persist(path, content string) error {
	current, err := os.ReadFile(h.path(path))
	if err == nil {
		if string(current) != content {
			return fmt.Errorf("streaming host configuration conflicts with existing %s", path)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return utilio.WriteFile(h.path(path), []byte(content), 0o644)
}

func (h *streamingHost) module(ctx context.Context, count int) error {
	if err := h.persist("/etc/modprobe.d/aks-flex-node-streaming.conf", "# Managed by AKS Flex Node artifact streaming.\noptions nbd nbds_max=1024\n"); err != nil {
		return err
	}
	if err := h.persist("/etc/modules-load.d/aks-flex-node-streaming.conf", "# Managed by AKS Flex Node artifact streaming.\nnbd\n"); err != nil {
		return err
	}
	module := h.path("/sys/module/nbd/parameters/nbds_max")
	data, err := os.ReadFile(filepath.Clean(module))
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := h.run(ctx, "modprobe", "nbd", "nbds_max=1024"); err != nil {
			return fmt.Errorf("load streaming NBD module: %w", err)
		}
		if _, err := h.run(ctx, "udevadm", "settle", "--timeout=10"); err != nil {
			return fmt.Errorf("wait for NBD devices: %w", err)
		}
		data, err = os.ReadFile(filepath.Clean(module))
	}
	if err != nil {
		return fmt.Errorf("inspect NBD device capacity: %w", err)
	}
	capacity, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || capacity < count {
		return fmt.Errorf("NBD capacity %q is below requested %d; refusing to unload a module that may serve active devices", strings.TrimSpace(string(data)), count)
	}
	return nil
}

func (h *streamingHost) leader(ctx context.Context, name string) (string, error) {
	output, err := h.run(ctx, "machinectl", "show", name, "--property=Leader", "--value")
	if err != nil {
		return "", fmt.Errorf("inspect streaming worker: %w", err)
	}
	leader := strings.TrimSpace(output)
	pid, err := strconv.Atoi(leader)
	if err != nil || pid <= 1 {
		return "", fmt.Errorf("invalid streaming worker leader %q", leader)
	}
	return leader, nil
}

func (h *streamingHost) allow(ctx context.Context, unit string, devices []string) (bool, error) {
	output, err := h.run(ctx, "busctl", "--json=short", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "GetUnit", "s", unit)
	if err != nil {
		return false, fmt.Errorf("find streaming worker unit: %w", err)
	}
	var object struct {
		Data []string `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &object); err != nil || len(object.Data) != 1 || !strings.HasPrefix(object.Data[0], "/org/freedesktop/systemd1/unit/") {
		return false, fmt.Errorf("invalid streaming worker unit response")
	}
	output, err = h.run(ctx, "busctl", "--json=short", "get-property", "org.freedesktop.systemd1", object.Data[0], "org.freedesktop.systemd1.Service", "DeviceAllow")
	if err != nil {
		return false, fmt.Errorf("inspect streaming device permissions: %w", err)
	}
	var policy struct {
		Type string      `json:"type"`
		Data [][2]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &policy); err != nil {
		return false, fmt.Errorf("decode streaming device permissions: %w", err)
	}
	if policy.Type != "a(ss)" || policy.Data == nil {
		return false, fmt.Errorf("invalid streaming device permission response")
	}
	allowed := map[string]string{}
	for _, entry := range policy.Data {
		allowed[entry[0]] = entry[1]
	}
	var missing []string
	for _, path := range devices {
		access := allowed[path]
		if !strings.Contains(access, "r") || !strings.Contains(access, "w") || !strings.Contains(access, "m") {
			missing = append(missing, path)
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	args := []string{"call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "SetUnitProperties", "sba(sv)", unit, "true", "1", "DeviceAllow", "a(ss)", strconv.Itoa(len(missing))}
	for _, path := range missing {
		args = append(args, path, "rwm")
	}
	// DeviceAllow is additive. Never reset the list or discard unrelated grants.
	if _, err := h.run(ctx, "busctl", args...); err != nil {
		return false, fmt.Errorf("grant live streaming device access: %w", err)
	}
	return true, nil
}

func (h *streamingHost) prepare(ctx context.Context, node streamingNode, count int) (bool, error) {
	if count < 1 || count > 1024 {
		return false, fmt.Errorf("streaming device count must be between 1 and 1024")
	}
	if node.mode != isolation.ModeNSpawn && node.mode != isolation.ModeNone {
		return false, fmt.Errorf("unsupported streaming isolation %q", node.mode)
	}
	if node.mode == isolation.ModeNSpawn && !validActiveMachine(node.name) {
		return false, fmt.Errorf("invalid streaming worker slot %q", node.name)
	}
	if err := h.module(ctx, count); err != nil {
		return false, err
	}
	devices := make([]string, count)
	sourceIDs := make([]uint64, count)
	for i := range devices {
		devices[i] = "/dev/nbd" + strconv.Itoa(i)
		id, err := h.deviceID(h.path(devices[i]))
		if err != nil {
			return false, fmt.Errorf("inspect host NBD device: %w", err)
		}
		sourceIDs[i] = id
	}
	leader := "host"
	var missing []string
	if node.mode == isolation.ModeNSpawn {
		var err error
		leader, err = h.leader(ctx, node.name)
		if err != nil {
			return false, err
		}
		for i, path := range devices {
			id, err := h.deviceID(h.path("/proc/" + leader + "/root" + path))
			if errors.Is(err, fs.ErrNotExist) {
				missing = append(missing, path)
			} else if err != nil {
				return false, fmt.Errorf("inspect worker NBD device: %w", err)
			} else if id != sourceIDs[i] {
				return false, fmt.Errorf("worker NBD destination %s is a different device; refusing to replace it", path)
			}
		}
	}
	identity := fmt.Sprintf("%s:%s:%s:%d", node.mode, node.name, leader, count)
	changed := false
	if node.mode == isolation.ModeNSpawn {
		var err error
		changed, err = h.allow(ctx, "systemd-nspawn@"+node.name+".service", devices)
		if err != nil {
			return false, err
		}
		for _, path := range missing {
			if _, err := h.run(ctx, "machinectl", "bind", "--mkdir", node.name, path, path); err != nil {
				return false, fmt.Errorf("expose live streaming device %s: %w", path, err)
			}
			changed = true
		}
	}
	if h.prepared == identity && !changed {
		return false, nil
	}
	args := []string{"/bin/sh", "-eu", "-c", `for device do blockdev --getro "$device" >/dev/null; done`, "sh"}
	args = append(args, devices...)
	command := args[0]
	args = args[1:]
	if node.mode == isolation.ModeNSpawn {
		args = append([]string{"--machine=" + node.name, "--quiet", "--wait", "--pipe", "--", command}, args...)
		command = "systemd-run"
	}
	if _, err := h.run(ctx, command, args...); err != nil {
		return false, fmt.Errorf("verify streaming device access: %w", err)
	}
	if node.mode == isolation.ModeNSpawn {
		current, err := h.leader(ctx, node.name)
		if err != nil {
			return false, err
		}
		if current != leader {
			return false, fmt.Errorf("streaming worker changed during device preparation; retrying against its replacement")
		}
		if err := h.refresh(ctx, node, count); err != nil {
			return false, fmt.Errorf("persist streaming worker bindings: %w", err)
		}
	}
	h.prepared = identity
	return true, nil
}
