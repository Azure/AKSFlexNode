// Package gpu validates the host's NVIDIA GPU inventory.
package gpu

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/AKSFlexNode/pkg/utils/utilexec"
)

// Inventory describes identical whole GPUs. MemoryMiB is the per-device total.
type Inventory struct {
	Model     string
	MemoryMiB uint64
	Count     int
}

var physicalDevice = regexp.MustCompile(`^/dev/nvidia[0-9]+$`)

// Query cross-checks nvidia-smi against the physical devices in the host's
// device list, excluding control, UVM, capability and DRI nodes.
func Query(ctx context.Context, smiPath string, devicePaths []string) (Inventory, error) {
	if smiPath == "" {
		return Inventory{}, fmt.Errorf("host nvidia-smi path unavailable")
	}
	devices := make(map[string]struct{})
	for _, path := range devicePaths {
		if physicalDevice.MatchString(path) {
			devices[path] = struct{}{}
		}
	}
	if len(devices) == 0 {
		return Inventory{}, fmt.Errorf("no physical NVIDIA devices")
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := utilexec.New().CommandContext(ctx, smiPath,
		"--query-gpu=index,count,name,memory.total,mig.mode.current,mig.mode.pending",
		"--format=csv,noheader,nounits")
	cmd.WaitDelay = time.Second
	var stdout, stderr boundedOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return Inventory{}, fmt.Errorf("nvidia-smi query interrupted: %w", ctx.Err())
	}
	if err != nil {
		return Inventory{}, fmt.Errorf("nvidia-smi query failed: %w", err)
	}
	if len(stderr) != 0 {
		return Inventory{}, fmt.Errorf("unexpected nvidia-smi diagnostics")
	}
	return parseInventory(string(stdout), len(devices))
}

type boundedOutput []byte

func (out *boundedOutput) Write(p []byte) (int, error) {
	// Truncating to a valid-looking prefix could hide additional devices.
	if len(*out)+len(p) > 4096 {
		return 0, fmt.Errorf("excessive nvidia-smi output")
	}
	*out = append(*out, p...)
	return len(p), nil
}

func parseInventory(output string, count int) (Inventory, error) {
	rows := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(rows) != count {
		return Inventory{}, fmt.Errorf("got %d nvidia-smi rows for %d devices", len(rows), count)
	}
	var inventory Inventory
	for i, row := range rows {
		fields := strings.Split(row, ",")
		for j := range fields {
			fields[j] = strings.TrimSpace(fields[j])
		}
		if len(fields) != 6 || fields[0] != strconv.Itoa(i) || fields[1] != strconv.Itoa(count) {
			return Inventory{}, fmt.Errorf("invalid nvidia-smi row, index or device count at row %d", i+1)
		}
		model := fields[2]
		mib, err := strconv.ParseUint(fields[3], 10, 32)
		if err != nil || mib == 0 || model == "" || model == "[N/A]" || model == "N/A" {
			return Inventory{}, fmt.Errorf("GPU %d: invalid model or memory", i)
		}
		fullA10 := isFullA10(model, mib)
		if (model == "NVIDIA A10" || strings.HasPrefix(model, "NVIDIA A10-")) && !fullA10 {
			return Inventory{}, fmt.Errorf("GPU %d: not a supported full 24 GB A10 profile", i)
		}
		// Only a full A10 can report MIG as not applicable.
		current, pending := fields[4], fields[5]
		notApplicable := fullA10 && (current == "N/A" || current == "[N/A]")
		if current != pending || (current != "Disabled" && !notApplicable) {
			return Inventory{}, fmt.Errorf("GPU %d: current or pending MIG mode is enabled or unknown", i)
		}
		if i > 0 && (model != inventory.Model || mib != inventory.MemoryMiB) {
			return Inventory{}, fmt.Errorf("mixed GPU models or memory at GPU %d", i)
		}
		inventory = Inventory{Model: model, MemoryMiB: mib, Count: count}
	}
	return inventory, nil
}

func isFullA10(model string, mib uint64) bool {
	// ECC and driver reservations can reduce the guest-visible total.
	// https://learn.microsoft.com/azure/virtual-machines/sizes/gpu-accelerated/nvadsa10v5-series#accelerators
	switch model {
	case "NVIDIA A10", "NVIDIA A10-24Q", "NVIDIA A10-24C":
		return mib >= 22*1024 && mib <= 24*1024
	default:
		return false
	}
}
