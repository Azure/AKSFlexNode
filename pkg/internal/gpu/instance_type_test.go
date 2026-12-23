package gpu

import "testing"

func TestThirdPartyInstanceType(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		inv  Inventory
		want string
	}{
		{"A10", Inventory{"NVIDIA A10", 22 * 1024, 2}, "flex-a10-24gb-2x"},
		{"A10 24Q", Inventory{"NVIDIA A10-24Q", 24512, 1}, "flex-a10-24gb-1x"},
		{"A10 24C", Inventory{"NVIDIA A10-24C", 24 * 1024, 4}, "flex-a10-24gb-4x"},
		{"A100 SXM4", Inventory{"NVIDIA A100-SXM4-80GB", 79 * 1024, 4}, "flex-a100-80gb-4x"},
		{"A100 PCIe", Inventory{"NVIDIA A100 80GB PCIe", 80 * 1024, 1}, "flex-a100-80gb-1x"},
		{"H100 HBM3", Inventory{"NVIDIA H100 80GB HBM3", 81559, 8}, "flex-h100-80gb-8x"},
		{"H100 PCIe", Inventory{"NVIDIA H100 PCIe", 81494, 2}, "flex-h100-80gb-2x"},
		{"fractional A10", Inventory{"NVIDIA A10-12Q", 24576, 1}, ""},
		{"undersized A10", Inventory{"NVIDIA A10", 22*1024 - 1, 1}, ""},
		{"oversized A10", Inventory{"NVIDIA A10-24Q", 24*1024 + 1, 1}, ""},
		{"undersized A100", Inventory{"NVIDIA A100 80GB PCIe", 79*1024 - 1, 2}, ""},
		{"oversized H100", Inventory{"NVIDIA H100 PCIe", 80*1024 + 1, 2}, ""},
		{"A100 40GB", Inventory{"NVIDIA A100-SXM4-40GB", 40536, 2}, ""},
		{"H100 NVL", Inventory{"NVIDIA H100 NVL", 95830, 1}, ""},
		{"unknown variant", Inventory{"NVIDIA H100 PCIe Max", 81494, 1}, ""},
		{"zero devices", Inventory{"NVIDIA H100 PCIe", 81494, 0}, ""},
		{"too many devices", Inventory{"NVIDIA A10", 24576, 16}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.inv.ThirdPartyInstanceType()
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("ThirdPartyInstanceType = %q, %v; want %q, wantErr=%t", got, err, tc.want, tc.want == "")
			}
		})
	}
}

func TestThirdPartyCountRestrictionDoesNotLimitInventory(t *testing.T) {
	t.Parallel()

	const output = `0, 3, NVIDIA H100 PCIe, 81494, Disabled, Disabled
1, 3, NVIDIA H100 PCIe, 81494, Disabled, Disabled
2, 3, NVIDIA H100 PCIe, 81494, Disabled, Disabled`
	inv, err := parseInventory(output, 3)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := inv.ThirdPartyInstanceType(); got != "" || err == nil {
		t.Fatalf("ThirdPartyInstanceType = %q, %v; want no name and an error", got, err)
	}
}
