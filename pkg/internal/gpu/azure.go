package gpu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/validate/content"
)

const imdsTimeout = 2 * time.Second

// IMDS must bypass proxies. Bound the dial separately because net/http can
// keep a pending connection alive after the request times out.
var imdsTransport = &http.Transport{
	DialContext:       (&net.Dialer{Timeout: imdsTimeout}).DialContext,
	DisableKeepAlives: true,
}

// InstanceType resolves a validated inventory from Query to the host's native
// Azure VM size or, on non-Azure hosts, a GPU-derived Flex SKU.
func (inv Inventory) InstanceType(ctx context.Context) (string, error) {
	return inv.instanceType(ctx, os.ReadFile, imdsTransport)
}

func (inv Inventory) instanceType(ctx context.Context, readFile func(string) ([]byte, error), transport http.RoundTripper) (string, error) {
	azure, err := isAzureHost(readFile)
	if err != nil {
		return "", err
	}
	if !azure {
		return inv.ThirdPartyInstanceType()
	}
	// An IMDS failure is not evidence of a third-party host.
	return azureVMSize(ctx, transport)
}

func isAzureHost(readFile func(string) ([]byte, error)) (bool, error) {
	// Cloud-init can identify Azure even when the public Azure SMBIOS tag
	// is unavailable. An Arc identity alone does not identify an Azure VM.
	// https://learn.microsoft.com/azure/virtual-machines/identify-azure-vm-from-guest
	tag, tagErr := readFile("/sys/class/dmi/id/chassis_asset_tag")
	if tagErr == nil && strings.TrimSpace(string(tag)) == "7783-7084-3265-9085-8269-3286-77" {
		return true, nil
	}
	cloud, cloudErr := readFile("/run/cloud-init/cloud-id")
	if cloudErr == nil && strings.EqualFold(strings.TrimSpace(string(cloud)), "azure") {
		return true, nil
	}
	if tagErr != nil && !errors.Is(tagErr, os.ErrNotExist) {
		return false, fmt.Errorf("read chassis asset tag: %w", tagErr)
	}
	if cloudErr != nil && !errors.Is(cloudErr, os.ErrNotExist) {
		return false, fmt.Errorf("read cloud-init cloud ID: %w", cloudErr)
	}
	return false, nil
}

func azureVMSize(ctx context.Context, transport http.RoundTripper) (string, error) {
	const endpoint = "http://169.254.169.254/metadata/instance/compute/vmSize?api-version=2025-04-07&format=text"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("build Azure VM size request: %w", err)
	}
	req.Header.Set("Metadata", "true")
	client := http.Client{
		Transport: transport,
		Timeout:   imdsTimeout,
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
