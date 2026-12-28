package gpu

import (
	"fmt"
	"slices"
)

// ThirdPartyInstanceType names a validated inventory on a non-Azure host
// using nominal memory per GPU, not the total across devices.
func (inv Inventory) ThirdPartyInstanceType() (string, error) {
	if !slices.Contains([]int{1, 2, 4, 8}, inv.Count) {
		return "", fmt.Errorf("unsupported physical NVIDIA device count: %d", inv.Count)
	}
	if isFullA10(inv.Model, inv.MemoryMiB) {
		return fmt.Sprintf("flex-a10-24gb-%dx", inv.Count), nil
	}

	var model string
	switch inv.Model {
	case "NVIDIA A100-SXM4-80GB", "NVIDIA A100 80GB PCIe":
		model = "a100"
	case "NVIDIA H100 80GB HBM3", "NVIDIA H100 PCIe":
		model = "h100"
	default:
		return "", fmt.Errorf("unsupported NVIDIA GPU model %q", inv.Model)
	}
	// Driver reservations can reduce the reported total below 80 GiB.
	if inv.MemoryMiB < 79*1024 || inv.MemoryMiB > 80*1024 {
		return "", fmt.Errorf("unsupported memory for %q: %d MiB", inv.Model, inv.MemoryMiB)
	}
	return fmt.Sprintf("flex-%s-80gb-%dx", model, inv.Count), nil
}
