package gpu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestQuery(t *testing.T) {
	t.Parallel()
	const script = `#!/bin/sh
test "$#" = 2 &&
test "$1" = '--query-gpu=index,count,name,memory.total,mig.mode.current,mig.mode.pending' &&
test "$2" = '--format=csv,noheader,nounits' || exit 1
echo '0, 2, NVIDIA H100 NVL, 95830, Disabled, Disabled'
echo '1, 2, NVIDIA H100 NVL, 95830, Disabled, Disabled'
`
	path := filepath.Join(t.TempDir(), "nvidia-smi")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	devices := []string{"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-caps", "/dev/dri/card0", "/dev/nvidia0", "/dev/nvidia1"}
	got, err := Query(t.Context(), path, devices)
	want := Inventory{Model: "NVIDIA H100 NVL", MemoryMiB: 95830, Count: 2}
	if err != nil || got != want {
		t.Fatalf("Query = %+v, %v; want %+v", got, err, want)
	}
	if _, err := Query(t.Context(), path, []string{"/dev/nvidia0", "/dev/nvidia0"}); err == nil {
		t.Fatal("duplicate device path masked an incomplete inventory")
	}
}

func TestQueryRejectsUnreliableOutput(t *testing.T) {
	t.Parallel()
	const row = "echo '0, 1, NVIDIA H100 PCIe, 81494, Disabled, Disabled'\n"
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"failed command", row + "exit 1"},
		{"driver warning", row + "echo 'driver warning' >&2"},
		{"oversized", "printf '%5000s' ''\n" + row},
		{"blocked", row + "exec sleep 30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "nvidia-smi")
			if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			got, err := Query(ctx, path, []string{"/dev/nvidia0"})
			if err == nil || got != (Inventory{}) {
				t.Fatalf("Query = %+v, %v; want no inventory and an error", got, err)
			}
			if tc.name == "blocked" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("query did not honor parent deadline: %v", err)
			}
		})
	}
}

func TestParseInventory(t *testing.T) {
	t.Parallel()
	const first = "0, 2, NVIDIA H100 PCIe, 81494, Disabled, Disabled\n"
	for _, tc := range []struct {
		name   string
		count  int
		output string
		want   Inventory
	}{
		{"A10", 1, "0, 1, NVIDIA A10, 22528, N/A, N/A", Inventory{"NVIDIA A10", 22528, 1}},
		{"24Q", 1, "0, 1, NVIDIA A10-24Q, 24512, [N/A], [N/A]", Inventory{"NVIDIA A10-24Q", 24512, 1}},
		{"24C", 1, "0, 1, NVIDIA A10-24C, 24576, Disabled, Disabled", Inventory{"NVIDIA A10-24C", 24576, 1}},
		{"empty", 1, "", Inventory{}},
		{"truncated", 2, first, Inventory{}},
		{"extra row", 1, "0, 1, NVIDIA H100 PCIe, 81494, Disabled, Disabled\n" + first, Inventory{}},
		{"duplicate index", 2, first + first, Inventory{}},
		{"skipped index", 2, first + "2, 2, NVIDIA H100 PCIe, 81494, Disabled, Disabled", Inventory{}},
		{"wrong count", 2, first + "1, 4, NVIDIA H100 PCIe, 81494, Disabled, Disabled", Inventory{}},
		{"missing field", 1, "0, 1, NVIDIA H100 PCIe, 81494, Disabled", Inventory{}},
		{"mixed model", 2, first + "1, 2, NVIDIA A100 80GB PCIe, 81494, Disabled, Disabled", Inventory{}},
		{"mixed memory", 2, first + "1, 2, NVIDIA H100 PCIe, 81559, Disabled, Disabled", Inventory{}},
		{"unknown model", 1, "0, 1, [N/A], 81494, Disabled, Disabled", Inventory{}},
		{"missing memory", 1, "0, 1, NVIDIA H100 PCIe, N/A, Disabled, Disabled", Inventory{}},
		{"zero memory", 1, "0, 1, NVIDIA H100 PCIe, 0, Disabled, Disabled", Inventory{}},
		{"active MIG", 1, "0, 1, NVIDIA H100 PCIe, 81494, Enabled, Disabled", Inventory{}},
		{"pending MIG", 2, first + "1, 2, NVIDIA H100 PCIe, 81494, Disabled, Enabled", Inventory{}},
		{"enabled MIG", 1, "0, 1, NVIDIA H100 PCIe, 81494, Enabled, Enabled", Inventory{}},
		{"unavailable MIG", 1, "0, 1, NVIDIA A100 80GB PCIe, 81920, [N/A], [N/A]", Inventory{}},
		{"fractional A10", 1, "0, 1, NVIDIA A10-4Q, 4096, [N/A], [N/A]", Inventory{}},
		{"fractional name", 1, "0, 1, NVIDIA A10-12Q, 24576, Disabled, Disabled", Inventory{}},
		{"fractional memory", 1, "0, 1, NVIDIA A10-24Q, 12288, Disabled, Disabled", Inventory{}},
		{"oversized A10", 1, "0, 1, NVIDIA A10, 24577, Disabled, Disabled", Inventory{}},
		{"inconsistent A10 MIG", 1, "0, 1, NVIDIA A10, 24576, [N/A], Disabled", Inventory{}},
		{"unknown A10 MIG", 1, "0, 1, NVIDIA A10, 24576, Unknown, Unknown", Inventory{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseInventory(tc.output, tc.count)
			wantErr := tc.want.Count == 0
			if got != tc.want || (err != nil) != wantErr {
				t.Fatalf("parseInventory = %+v, %v; want %+v, wantErr=%t", got, err, tc.want, wantErr)
			}
		})
	}
}
