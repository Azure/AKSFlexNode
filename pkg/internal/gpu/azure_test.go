package gpu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstanceTypeHostDetection(t *testing.T) {
	t.Parallel()

	const size = "Standard_NC40ads_H100_v5"
	h100 := Inventory{"NVIDIA H100 PCIe", 81494, 1}
	outsideCatalog := Inventory{"NVIDIA H100 NVL", 95830, 1}
	for _, tc := range []struct {
		name     string
		inv      Inventory
		tag      string
		tagErr   error
		cloud    string
		cloudErr error
		want     string
	}{
		{"asset tag", h100, "7783-7084-3265-9085-8269-3286-77\n", nil, "", os.ErrPermission, size},
		{"cloud-init", outsideCatalog, "", os.ErrPermission, "Azure\n", nil, size},
		{"missing signals", h100, "", os.ErrNotExist, "", os.ErrNotExist, "flex-h100-80gb-1x"},
		{"other cloud", h100, "other", nil, "azure-stack", nil, "flex-h100-80gb-1x"},
		{"unreadable tag", h100, "", os.ErrPermission, "other", nil, ""},
		{"unreadable cloud ID", h100, "", os.ErrNotExist, "", os.ErrPermission, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			readFile := func(path string) ([]byte, error) {
				switch path {
				case "/sys/class/dmi/id/chassis_asset_tag":
					return []byte(tc.tag), tc.tagErr
				case "/run/cloud-init/cloud-id":
					return []byte(tc.cloud), tc.cloudErr
				default:
					t.Fatalf("unexpected host probe: %s", path)
					return nil, os.ErrNotExist
				}
			}
			transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.want != size {
					t.Fatal("unexpected IMDS request")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(size))}, nil
			})
			got, err := tc.inv.instanceType(t.Context(), readFile, transport)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("instanceType = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestInstanceTypeIMDS(t *testing.T) {
	t.Parallel()
	if imdsTransport.Proxy != nil {
		t.Fatal("host-local IMDS must bypass proxies")
	}

	const size = "Standard_NC24ads_A100_v4"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"native size", 200, size + "\n", size},
		{"blocked", 0, "", ""},
		{"redirect", 302, size, ""},
		{"unavailable", 503, size, ""},
		{"empty", 200, " \n", ""},
		{"invalid label", 200, "not/a/size", ""},
		{"long label", 200, strings.Repeat("a", 64), ""},
		{"oversized response", 200, size + strings.Repeat(" ", 128), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Method != "GET" || r.URL.Scheme != "http" || r.URL.Host != "169.254.169.254" ||
					r.URL.Path != "/metadata/instance/compute/vmSize" || r.Header.Get("Metadata") != "true" ||
					r.URL.Query().Get("format") != "text" || r.URL.Query().Get("api-version") == "" {
					t.Fatalf("unexpected metadata request: %s %s", r.Method, r.URL)
				}
				if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 2*time.Second {
					t.Fatal("unbounded metadata request")
				}
				if tc.status == 0 {
					return nil, context.DeadlineExceeded
				}
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{"Location": {"http://example.invalid/redirect"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			readFile := func(string) ([]byte, error) { return []byte("azure"), nil }
			inv := Inventory{"NVIDIA A100 80GB PCIe", 81920, 1}
			got, err := inv.instanceType(t.Context(), readFile, transport)
			if calls != 1 || got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("calls=%d, instanceType = %q, %v; want one call and %q", calls, got, err, tc.want)
			}
			if tc.status == 0 && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected IMDS timeout, got %v", err)
			}
		})
	}
}
