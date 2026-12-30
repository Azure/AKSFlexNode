package agentdeployment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	"github.com/Azure/unbounded/pkg/agent/agentbinary"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	"github.com/Azure/unbounded/pkg/agent/hostroot"
	"github.com/Azure/unbounded/pkg/agent/isolation"
)

// DefaultUpgradePaths returns the host-side agent upgrade layout under the
// resolved host root. Callers that change the host migrate it first; see
// MigrateHostRoot.
func DefaultUpgradePaths() UpgradePaths {
	return UpgradePathsUnder(hostroot.Resolve())
}

// UpgradePathsUnder builds the upgrade layout under a resolved host root.
//
// SignalPath is under /etc rather than the root. It is state about an upgrade
// rather than part of the installed layout, and has to survive a rollback to a
// binary that predates the host root.
func UpgradePathsUnder(root string) UpgradePaths {
	binaryDir := filepath.Join(root, ManagedBinaryDir)

	return UpgradePaths{
		BinaryPath:   filepath.Join(root, "bin", binaryName),
		BluePath:     filepath.Join(binaryDir, "aks-flex-node-blue"),
		GreenPath:    filepath.Join(binaryDir, "aks-flex-node-green"),
		CurrentPath:  filepath.Join(binaryDir, "aks-flex-node-current"),
		LastGoodPath: filepath.Join(binaryDir, "aks-flex-node-last-good"),
		SignalPath:   "/etc/aks-flex-node/agent-upgrade-signal.json",
	}
}

// RecoveryScriptPathUnder returns where the recovery script is installed under a
// resolved host root.
func RecoveryScriptPathUnder(root string) string {
	return filepath.Join(root, ManagedBinaryDir, "aks-flex-node-recovery.sh")
}

const (
	upgradeBinaryMode     = 0o755
	upgradeMaxBinaryBytes = 256 << 20
	upgradeLockPath       = "/run/aks-flex-node-agent-upgrade.lock"
)

type UpgradePaths struct {
	BinaryPath   string
	BluePath     string
	GreenPath    string
	CurrentPath  string
	LastGoodPath string
	SignalPath   string
}

func (p UpgradePaths) Layout() agentbinary.Layout {
	return agentbinary.Layout{
		BinaryPath:   p.BinaryPath,
		BluePath:     p.BluePath,
		GreenPath:    p.GreenPath,
		CurrentPath:  p.CurrentPath,
		LastGoodPath: p.LastGoodPath,
	}
}

func (p UpgradePaths) sharedPaths() (goalstates.AgentUpgradePaths, error) {
	paths := goalstates.AgentUpgradePaths{
		BinaryPath:   p.BinaryPath,
		BluePath:     p.BluePath,
		GreenPath:    p.GreenPath,
		CurrentPath:  p.CurrentPath,
		LastGoodPath: p.LastGoodPath,
		SignalPath:   p.SignalPath,
	}
	target, err := filepath.EvalSymlinks(p.CurrentPath)
	if err == nil {
		paths.CurrentTargetPath = target
		return paths, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		paths.CurrentTargetPath = p.BinaryPath
		return paths, nil
	}
	return goalstates.AgentUpgradePaths{}, fmt.Errorf("resolve current agent binary: %w", err)
}

// ensureUpgradeLayout adds Flex-specific ownership validation around the
// shared idempotent migration and link initialization implementation.
func ensureUpgradeLayout(ctx context.Context, log *slog.Logger, paths UpgradePaths) error {
	if err := validateAgentUpgradePaths(paths); err != nil {
		return err
	}
	productionPaths := paths == DefaultUpgradePaths()
	if productionPaths && os.Geteuid() != 0 {
		return fmt.Errorf("agent binary layout must be initialized as root")
	}
	sharedPaths, err := paths.sharedPaths()
	if err != nil {
		return err
	}
	if err := agentbinary.EnsureDaemonBinaryLinks(ctx, log, sharedPaths); err != nil {
		return err
	}
	if productionPaths {
		return validateRootOwnedAgentUpgradePaths(paths)
	}
	return nil
}

func validateRootOwnedAgentUpgradePaths(paths UpgradePaths) error {
	for _, path := range []string{
		filepath.Dir(paths.BluePath),
		paths.BinaryPath,
		paths.BluePath,
		paths.GreenPath,
		paths.CurrentPath,
		paths.LastGoodPath,
		paths.SignalPath,
	} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect ownership of %s: %w", path, err)
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return fmt.Errorf("agent upgrade path %s is not root-owned", path)
		}
	}
	return nil
}

func validateAgentUpgradePaths(paths UpgradePaths) error {
	values := []string{paths.BinaryPath, paths.BluePath, paths.GreenPath, paths.CurrentPath, paths.LastGoodPath, paths.SignalPath}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value {
			return fmt.Errorf("invalid agent upgrade path %q", value)
		}
		if _, ok := seen[value]; ok {
			return fmt.Errorf("duplicate agent upgrade path %q", value)
		}
		seen[value] = struct{}{}
	}
	return nil
}

// flattenLayout leaves the agent's binary under the host root as a regular file, a copy of
// the binary the layout runs, and removes the blue/green layout, as reset does once the agent's
// unit is gone: the aks-flex-node command still works, and the next start seeds a new layout from
// the binary that runs it. It holds the activation lock, so it never runs beside an activation's
// switch. Without a layout, it does nothing.
func flattenLayout(log *slog.Logger, paths UpgradePaths, lockPath string) error {
	layoutDir := filepath.Dir(paths.CurrentPath)
	if _, err := os.Lstat(layoutDir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect %s: %w", layoutDir, err)
	}
	lock, err := agentbinary.AcquireHostActivationLock(lockPath)
	if err != nil {
		return err
	}
	defer lock.Close() //nolint:errcheck // releasing the lock

	active, err := resolveExecutable(paths.CurrentPath)
	if err != nil {
		active, err = resolveExecutable(paths.LastGoodPath)
	}
	if err != nil {
		return fmt.Errorf("find the binary the layout runs: %w", err)
	}
	// Renamed over the link, so the path is never missing or partial.
	if err := copyExecutable(active, paths.BinaryPath); err != nil {
		return fmt.Errorf("install %s at %s: %w", active, paths.BinaryPath, err)
	}
	if err := os.RemoveAll(layoutDir); err != nil {
		return fmt.Errorf("remove %s: %w", layoutDir, err)
	}
	log.Info("left the agent binary as a regular file, without its blue/green layout",
		"path", paths.BinaryPath, "from", active)
	return nil
}

func resolveExecutable(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not a regular executable file", path)
	}
	return resolved, nil
}

func copyExecutable(sourcePath, targetPath string) (err error) {
	source, err := os.Open(sourcePath) //nolint:gosec // paths are fixed daemon configuration
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := source.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	return utilio.InstallFileWithLimitedSize(targetPath, source, upgradeBinaryMode, upgradeMaxBinaryBytes)
}

const workerBinaryRelativePath = "usr/local/bin/aks-flex-node"

func openWorkerBinaryRoot(targetPath string) (*os.Root, string, error) {
	rootPath, ok := strings.CutSuffix(filepath.Clean(targetPath), "/"+workerBinaryRelativePath)
	if !ok || !filepath.IsAbs(rootPath) || rootPath == "/" {
		return nil, "", fmt.Errorf("invalid worker binary path %q", targetPath)
	}
	return utilio.OpenNodePath(isolation.DirRoot{Dir: rootPath}, "/"+workerBinaryRelativePath)
}

func copyWorkerExecutable(sourcePath, targetPath string) error {
	root, relative, err := openWorkerBinaryRoot(targetPath)
	if err != nil {
		return err
	}
	defer root.Close()                 //nolint:errcheck // copy result is authoritative
	source, err := os.Open(sourcePath) //nolint:gosec // source is the selected host agent binary
	if err != nil {
		return err
	}
	defer source.Close() //nolint:errcheck // copy result is authoritative
	return utilio.InstallFileInRoot(root, relative, source, upgradeBinaryMode, upgradeMaxBinaryBytes)
}

func replaceSymlink(linkPath, targetPath string) error {
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o750); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(linkPath), ".aks-flex-node-link-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	if err := temp.Close(); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Remove(tempPath); err != nil {
		return err
	}
	defer os.Remove(tempPath) //nolint:errcheck // best-effort cleanup before/after rename
	if err := os.Symlink(targetPath, tempPath); err != nil {
		return err
	}
	return os.Rename(tempPath, linkPath)
}

// The shared installer permits omitted digests; require one here so its version
// probe cannot execute an unverified candidate.
func secureInstallOptions(rawURL, expectedDigest string) (agentbinary.InstallOptions, error) {
	parsedURL, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil || parsedURL.Scheme != "http" && parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.User != nil || parsedURL.Fragment != "" {
		return agentbinary.InstallOptions{}, fmt.Errorf("download URL must use HTTP or HTTPS, include a host, omit user information, and omit fragments")
	}
	digest := strings.TrimSpace(expectedDigest)
	if digest == "" {
		return agentbinary.InstallOptions{}, fmt.Errorf("missing required parameter %q", "sha256")
	}
	decodedDigest, decodeErr := hex.DecodeString(strings.TrimPrefix(digest, "sha256:"))
	if decodeErr != nil || len(decodedDigest) != sha256.Size {
		return agentbinary.InstallOptions{}, fmt.Errorf("expected SHA-256 must be exactly 64 hexadecimal characters")
	}
	member, err := config.AgentBinaryArchiveMember(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return agentbinary.InstallOptions{}, err
	}

	return agentbinary.InstallOptions{
		DownloadURL:    rawURL,
		ExpectedSHA256: expectedDigest,
		ExpectedMember: member,
		Mode:           upgradeBinaryMode,
		HTTPClient:     &http.Client{Timeout: 10 * time.Minute},
	}, nil
}

func installAndSwitchBinary(ctx context.Context, log *slog.Logger, rawURL, expectedDigest string, paths UpgradePaths, mode isolation.Mode) error {
	opts, err := secureInstallOptions(rawURL, expectedDigest)
	if err != nil {
		return err
	}

	// Agents predating the capability command can still operate nspawn.
	if mode != isolation.ModeNSpawn {
		opts.Check = func(ctx context.Context, path string) error {
			return checkIsolationSupport(ctx, path, mode)
		}
	}

	_, err = agentbinary.InstallAndSwitchFromTarGz(ctx, log, paths.Layout(), opts)
	return err
}

func checkIsolationSupport(ctx context.Context, path string, mode isolation.Mode) error {
	err := exec.CommandContext(ctx, path, "supports-isolation", string(mode)).Run() //nolint:gosec // SDK verified the candidate before this check
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("the candidate agent cannot operate isolation mode %q: %w", mode, err)
	}

	return nil
}
