package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/utils/utilexec"
	"github.com/Azure/unbounded/pkg/agent/goalstates"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validate/content"
)

type gpuProbe struct {
	query    func(context.Context, string) ([]byte, error)
	readFile func(string) ([]byte, error)
	metadata http.RoundTripper
}

const azureMetadataTimeout = 2 * time.Second

// IMDS must bypass proxies. Bound the dial as well as the request because
// net/http can keep a pending connection alive after the caller times out.
var azureMetadataTransport = &http.Transport{
	DialContext:       (&net.Dialer{Timeout: azureMetadataTimeout}).DialContext,
	DisableKeepAlives: true,
}

func (p gpuProbe) azureHost() (bool, error) {
	// The SMBIOS tag identifies public Azure. Cloud-init can also identify
	// Azure images without that tag. An Arc identity alone is not a VM signal.
	// https://learn.microsoft.com/azure/virtual-machines/identify-azure-vm-from-guest
	tag, tagErr := p.readFile("/sys/class/dmi/id/chassis_asset_tag")
	if tagErr == nil && strings.TrimSpace(string(tag)) == "7783-7084-3265-9085-8269-3286-77" {
		return true, nil
	}
	cloud, cloudErr := p.readFile("/run/cloud-init/cloud-id")
	if cloudErr == nil && strings.EqualFold(strings.TrimSpace(string(cloud)), "azure") {
		return true, nil
	}
	if tagErr != nil && !errors.Is(tagErr, fs.ErrNotExist) {
		return false, fmt.Errorf("read chassis asset tag: %w", tagErr)
	}
	if cloudErr != nil && !errors.Is(cloudErr, fs.ErrNotExist) {
		return false, fmt.Errorf("read cloud-init cloud ID: %w", cloudErr)
	}
	return false, nil
}

func (p gpuProbe) azureVMSize(ctx context.Context) (string, error) {
	const endpoint = "http://169.254.169.254/metadata/instance/compute/vmSize?api-version=2025-04-07&format=text"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build Azure VM size request: %w", err)
	}
	req.Header.Set("Metadata", "true")
	client := http.Client{
		Transport: p.metadata,
		Timeout:   azureMetadataTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("query Azure VM size via host-local IMDS: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("query Azure VM size via host-local IMDS: HTTP %d", resp.StatusCode)
	}
	const maxBody = 128
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return "", fmt.Errorf("read Azure VM size: %w", err)
	}
	size := strings.TrimSpace(string(body))
	if len(body) > maxBody || size == "" || len(content.IsLabelValue(size)) > 0 {
		return "", fmt.Errorf("missing or invalid Azure VM size for a node label")
	}
	return size, nil
}

type gpuOutput []byte

func (out *gpuOutput) Write(p []byte) (int, error) {
	// Never classify a truncated response.
	if len(*out)+len(p) > 4096 {
		return 0, fmt.Errorf("excessive nvidia-smi output")
	}
	*out = append(*out, p...)
	return len(p), nil
}

func queryNvidiaSMI(ctx context.Context, path string) ([]byte, error) {
	cmd := utilexec.New().CommandContext(ctx, path,
		"--query-gpu=index,count,name,memory.total,mig.mode.current,mig.mode.pending",
		"--format=csv,noheader,nounits")
	cmd.WaitDelay = time.Second
	var out gpuOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out, err
}

var gpuDevice = regexp.MustCompile(`^/dev/nvidia[0-9]+$`)

func (p gpuProbe) instanceType(ctx context.Context, node *goalstates.NodeStart, containerized bool) (string, error) {
	if !node.Nvidia.Required {
		return "", nil
	}
	if _, configured := node.Kubelet.NodeLabels[corev1.LabelInstanceTypeStable]; configured {
		return "", nil
	}
	if containerized {
		return "", fmt.Errorf("agent container may only see a subset of host GPUs")
	}
	if node.Nvidia.NvidiaSMIPath == "" {
		return "", fmt.Errorf("host nvidia-smi path unavailable")
	}

	// Cross-check the inventory against physical devices, not control, UVM,
	// capability or DRI nodes included in the worker's device grants.
	count := 0
	for _, path := range node.Nvidia.GPUDevicePaths {
		if gpuDevice.MatchString(path) {
			count++
		}
	}
	azure, err := p.azureHost()
	if err != nil {
		return "", err
	}
	if count == 0 || (!azure && !slices.Contains([]int{1, 2, 4, 8}, count)) {
		return "", fmt.Errorf("unsupported physical NVIDIA device count: %d", count)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	output, err := p.query(ctx, node.Nvidia.NvidiaSMIPath)
	if ctx.Err() != nil {
		return "", fmt.Errorf("nvidia-smi query interrupted: %w", ctx.Err())
	}
	if err != nil {
		return "", fmt.Errorf("nvidia-smi query failed: %w", err)
	}
	name, mib, err := wholeGPUs(string(output), count)
	if err != nil {
		return "", err
	}
	if azure {
		// A failed lookup on an Azure VM is not evidence of a third-party host.
		return p.azureVMSize(ctx)
	}
	return flexGPUInstanceType(name, mib, count)
}

func wholeGPUs(output string, count int) (string, uint64, error) {
	rows := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(rows) != count {
		return "", 0, fmt.Errorf("got %d nvidia-smi rows for %d devices", len(rows), count)
	}
	var name string
	var memory uint64
	for i, row := range rows {
		fields := strings.Split(row, ",")
		for j := range fields {
			fields[j] = strings.TrimSpace(fields[j])
		}
		if len(fields) != 6 || fields[0] != strconv.Itoa(i) || fields[1] != strconv.Itoa(count) {
			return "", 0, fmt.Errorf("invalid nvidia-smi row, index or device count at row %d", i+1)
		}
		mib, err := strconv.ParseUint(fields[3], 10, 32)
		if err != nil || mib == 0 || fields[2] == "" || fields[2] == "[N/A]" || fields[2] == "N/A" {
			return "", 0, fmt.Errorf("GPU %d: invalid model or memory", i)
		}
		fullA10 := isFullA10(fields[2], mib)
		if (fields[2] == "NVIDIA A10" || strings.HasPrefix(fields[2], "NVIDIA A10-")) && !fullA10 {
			return "", 0, fmt.Errorf("GPU %d: not a supported full 24 GB A10 profile", i)
		}
		// A10 lacks MIG. Never interpret unavailable MIG data as disabled on A100/H100.
		current, pending := fields[4], fields[5]
		notApplicable := fullA10 && (current == "N/A" || current == "[N/A]")
		if current != pending || (current != "Disabled" && !notApplicable) {
			return "", 0, fmt.Errorf("GPU %d: current or pending MIG mode is enabled or unknown", i)
		}
		if i > 0 && (fields[2] != name || mib != memory) {
			return "", 0, fmt.Errorf("mixed GPU models or memory at GPU %d", i)
		}
		name, memory = fields[2], mib
	}
	return name, memory, nil
}

func isFullA10(name string, mib uint64) bool {
	// ECC and driver reservations can reduce the guest-visible total.
	// https://learn.microsoft.com/azure/virtual-machines/sizes/gpu-accelerated/nvadsa10v5-series#accelerators
	switch name {
	case "NVIDIA A10", "NVIDIA A10-24Q", "NVIDIA A10-24C":
		return mib >= 22*1024 && mib <= 24*1024
	default:
		return false
	}
}

func flexGPUInstanceType(name string, mib uint64, count int) (string, error) {
	if isFullA10(name, mib) {
		return fmt.Sprintf("flex-a10-24gb-%dx", count), nil
	}
	// Driver reservations reduce reported MiB below nominal capacity.
	if mib < 79*1024 || mib > 80*1024 {
		return "", fmt.Errorf("unsupported memory for an 80 GB GPU")
	}
	var model string
	switch name {
	case "NVIDIA A100-SXM4-80GB", "NVIDIA A100 80GB PCIe":
		model = "a100"
	case "NVIDIA H100 80GB HBM3", "NVIDIA H100 PCIe":
		model = "h100"
	default:
		return "", fmt.Errorf("unsupported NVIDIA GPU model %q", name)
	}
	return fmt.Sprintf("flex-%s-80gb-%dx", model, count), nil
}
