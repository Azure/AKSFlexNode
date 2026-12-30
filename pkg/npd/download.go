package npd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"syscall"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilhost"
	"github.com/Azure/AKSFlexNode/pkg/utils/utilio"
	"github.com/Azure/unbounded/pkg/agent/artifactsource"
	"github.com/Azure/unbounded/pkg/agent/isolation"
	"github.com/Azure/unbounded/pkg/agent/phases"
	"github.com/Azure/unbounded/pkg/agent/preflight"
)

const (
	DefaultVersion = "v1.35.1"

	defaultNPDURLTemplate = "https://github.com/kubernetes/node-problem-detector/releases/download/%s/node-problem-detector-%s-linux_%s.tar.gz"

	npdBinaryPath = "opt/aks-flex-node/bin/node-problem-detector"
	npdStampPath  = npdBinaryPath + ".version"

	npdConfigPath = "/etc/node-problem-detector/kernel-monitor.json"
	npdMaxBytes   = 1 << 30

	npdArtifactCheckName = "npd-artifact"
	npdArtifactTarget    = "node-problem-detector artifact"
)

type disabledTask struct {
	name string
	log  *slog.Logger
}

func (t disabledTask) Name() string { return t.name }
func (t disabledTask) Do(context.Context) error {
	t.log.Info(t.name + " is disabled in offline mode")
	return nil
}

type disabledPreflightCheck struct{}

func (disabledPreflightCheck) Name() string { return npdArtifactCheckName }
func (disabledPreflightCheck) Check(context.Context) []preflight.Result {
	return preflight.ResultsWarning(
		npdArtifactCheckName,
		npdArtifactTarget,
		"node-problem-detector is disabled in offline mode until NPD is included in upstream bootstrap artifacts",
	)
}

type downloadTask struct {
	cfg     *config.Config
	version string
	root    isolation.NodeRoot
}

// Download installs the node-problem-detector binary and config from the
// upstream GitHub release tarball into the node's filesystem.
func Download(log *slog.Logger, cfg *config.Config, root isolation.NodeRoot) phases.Task {
	if disabledForOfflineArtifacts(cfg) {
		return disabledTask{name: "download-npd", log: log}
	}

	version := cfg.Npd.Version
	if version == "" {
		version = DefaultVersion
	}
	return &downloadTask{cfg: cfg, version: version, root: root}
}

func (t *downloadTask) Name() string { return "download-npd" }

func (t *downloadTask) Do(ctx context.Context) error {
	root, binaryPath, err := utilio.OpenNodePath(t.root, "/"+npdBinaryPath)
	if err != nil {
		return fmt.Errorf("open npd binary path: %w", err)
	}
	defer root.Close() //nolint:errcheck // read/write result is authoritative

	if versionMatchInRoot(root, binaryPath, t.version) {
		return nil // already installed at correct version
	}

	configRoot, configPath, err := utilio.OpenNodePath(t.root, npdConfigPath)
	if err != nil {
		return fmt.Errorf("open npd config path: %w", err)
	}
	defer configRoot.Close() //nolint:errcheck // write result is authoritative

	downloadSource, err := constructDownloadSource(t.cfg, t.version)
	if err != nil {
		return fmt.Errorf("construct npd download source: %w", err)
	}

	installedBinary, installedConfig := false, false
	for tarFile, err := range downloadSource.DecompressTarGz(ctx) {
		if err != nil {
			return fmt.Errorf("decompress npd tar: %w", err)
		}

		switch tarFile.Name {
		case "bin/node-problem-detector":
			if err := utilio.InstallFileInRoot(root, binaryPath, tarFile.Body, 0o755, npdMaxBytes); err != nil { //nolint:gosec // binary must be executable
				return fmt.Errorf("install npd binary: %w", err)
			}
			installedBinary = true
		case "config/kernel-monitor.json":
			if err := utilio.InstallFileInRoot(configRoot, configPath, tarFile.Body, 0o644, npdMaxBytes); err != nil { //nolint:gosec // config must be readable
				return fmt.Errorf("install npd config: %w", err)
			}
			installedConfig = true
		default:
			continue
		}
	}

	if !installedBinary || !installedConfig {
		return fmt.Errorf("npd artifact is missing the binary or config")
	}
	digest, err := utilio.SHA256RegularFileInRoot(root, binaryPath, npdMaxBytes)
	if err != nil {
		return fmt.Errorf("hash installed npd binary: %w", err)
	}
	return utilio.WriteFileInRoot(root, binaryPath+".version", []byte(fmt.Sprintf("%s\n%x\n", t.version, digest)), 0o644)
}

func constructDownloadURL(version string) string {
	arch := utilhost.GetArch()
	return fmt.Sprintf(defaultNPDURLTemplate, version, version, arch)
}

func constructDownloadSource(_ *config.Config, version string) (artifactsource.Source, error) {
	return artifactsource.Parse(constructDownloadURL(version))
}

// disabledForOfflineArtifacts skips NPD when offline bootstrap artifacts are
// configured. TODO: re-enable this once NPD is included in the upstream
// Unbounded bootstrap artifact bundle and resolver.
func disabledForOfflineArtifacts(cfg *config.Config) bool {
	return cfg != nil && strings.TrimSpace(cfg.Bootstrap.OfflineArtifacts.Source) != ""
}

// Preflight returns AKS Flex Node-specific preflight checks.
func Preflight(cfg *config.Config) []preflight.Checker {
	if disabledForOfflineArtifacts(cfg) {
		return []preflight.Checker{disabledPreflightCheck{}}
	}

	return []preflight.Checker{
		artifactsource.ReachabilityChecker{
			CheckName:  npdArtifactCheckName,
			Target:     npdArtifactTarget,
			OKMessage:  "node-problem-detector artifact is reachable",
			ErrMessage: "node-problem-detector artifact is not reachable",
			Sources: func() (artifactsource.Sources, error) {
				version := DefaultVersion
				if cfg != nil && cfg.Npd.Version != "" {
					version = cfg.Npd.Version
				}

				source, err := constructDownloadSource(cfg, version)
				if err != nil {
					return nil, err
				}

				return artifactsource.Sources{"node-problem-detector": source}, nil
			},
		},
	}
}

func versionMatchInRoot(root *os.Root, binaryPath, expectedVersion string) bool {
	info, err := root.Stat(binaryPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return false
	}
	digest, err := utilio.SHA256RegularFileInRoot(root, binaryPath, npdMaxBytes)
	if err != nil {
		return false
	}
	stamp, err := root.OpenFile(binaryPath+".version", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer stamp.Close() //nolint:errcheck // version check is best effort
	info, err = stamp.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	content, err := io.ReadAll(io.LimitReader(stamp, 256))
	return err == nil && string(content) == fmt.Sprintf("%s\n%x\n", expectedVersion, digest)
}
