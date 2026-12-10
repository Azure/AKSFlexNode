package aksmachine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v8"
	"k8s.io/client-go/rest"

	"github.com/Azure/AKSFlexNode/pkg/config"
	"github.com/Azure/AKSFlexNode/pkg/kubeauth"
)

const maxEndpointErrorBody = 4096

type clusterEndpointClient struct {
	httpClient *http.Client
	baseURL    *url.URL
	nodeName   string
	logger     *slog.Logger
}

type machineStatusPatch struct {
	Properties struct {
		Status Status `json:"status"`
	} `json:"properties"`
}

type kubernetesStatusError struct {
	Kind    string `json:"kind,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	Details *struct {
		Kind string `json:"kind,omitempty"`
		Name string `json:"name,omitempty"`
	} `json:"details,omitempty"`
}

// bootstrapRESTConfig is kubeauth's bootstrap REST config, whose exec credential runs plugin, or the
// host's agent when plugin is empty.
func bootstrapRESTConfig(cfg *config.Config, plugin string) (*rest.Config, error) {
	if plugin == "" {
		return kubeauth.BootstrapRESTConfig(cfg)
	}
	return kubeauth.BootstrapRESTConfigWithPlugin(cfg, plugin)
}

// newClusterEndpointClientFromBootstrapConfig is used by start for EnsureMachine
// before daemon credentials exist. EnsureMachine is a no-op when the controller
// has already created the machine.
func newClusterEndpointClientFromBootstrapConfig(cfg *config.Config, logger *slog.Logger, plugin string) (MachineClient, error) {
	restCfg, err := bootstrapRESTConfig(cfg, plugin)
	if err != nil {
		return nil, err
	}
	return newClusterEndpointClient(cfg, logger, restCfg)
}

func newClusterEndpointClient(cfg *config.Config, logger *slog.Logger, restCfg *rest.Config) (*clusterEndpointClient, error) {
	if restCfg == nil {
		return nil, fmt.Errorf("kubernetes REST config is nil")
	}
	if cfg.Agent.NodeName == "" {
		return nil, fmt.Errorf("node name is empty")
	}
	baseURL, err := clusterEndpointBaseURL(restCfg, cfg.Agent.MachineClient.EndpointURL)
	if err != nil {
		return nil, err
	}
	httpClient, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes HTTP client for machine endpoint: %w", err)
	}
	return &clusterEndpointClient{
		httpClient: httpClient,
		baseURL:    baseURL,
		nodeName:   cfg.Agent.NodeName,
		logger:     logger,
	}, nil
}

func clusterEndpointBaseURL(restCfg *rest.Config, endpointURL string) (*url.URL, error) {
	endpointURL = strings.TrimSpace(endpointURL)
	if endpointURL == "" {
		return nil, fmt.Errorf("in-cluster machine endpoint URL is empty")
	}
	parsedEndpoint, err := url.Parse(endpointURL)
	if err != nil {
		return nil, fmt.Errorf("parse in-cluster machine endpoint URL: %w", err)
	}
	if parsedEndpoint.Scheme != "" || parsedEndpoint.Host != "" || !strings.HasPrefix(parsedEndpoint.Path, "/") || parsedEndpoint.Fragment != "" {
		return nil, fmt.Errorf("in-cluster machine endpoint URL must be an absolute Kubernetes API path")
	}
	if restCfg.Host == "" {
		return nil, fmt.Errorf("kubernetes REST config host is empty")
	}
	host, err := url.Parse(strings.TrimRight(restCfg.Host, "/"))
	if err != nil || host.Scheme == "" || host.Host == "" {
		return nil, fmt.Errorf("invalid Kubernetes REST config host %q", restCfg.Host)
	}
	base := *host
	base.Path = path.Clean(parsedEndpoint.Path)
	base.RawPath = ""
	base.RawQuery = parsedEndpoint.RawQuery
	return &base, nil
}

func (c *clusterEndpointClient) Create(ctx context.Context, desired GoalState) (*Machine, error) {
	if err := desired.validate(); err != nil {
		return nil, fmt.Errorf("validate goal state: %w", err)
	}
	return c.put(ctx, desired)
}

func (c *clusterEndpointClient) EnsureSKU(ctx context.Context, skuName, settingsVersion string) (*Machine, error) {
	return c.put(ctx, GoalState{SKUName: skuName, SettingsVersion: settingsVersion})
}

func (c *clusterEndpointClient) put(ctx context.Context, desired GoalState) (*Machine, error) {
	requestURL := c.machineURL(c.nodeName)
	payload := armcontainerservice.Machine{
		Properties: buildMachineProperties(desired),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal cluster endpoint machine create request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, requestURL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create cluster endpoint machine create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if ifMatch, ifNoneMatch := desired.skuWriteConditions(); ifMatch != nil {
		req.Header.Set("If-Match", *ifMatch)
	} else if ifNoneMatch != nil {
		req.Header.Set("If-None-Match", *ifNoneMatch)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("create machine through cluster endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNoContent {
		c.logger.Debug("cluster endpoint did not apply machine create request; verifying pre-created machine", "status", resp.Status)
		return c.adoptExistingMachine(ctx, desired)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, clusterEndpointHTTPError("create machine through cluster endpoint", requestURL, resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read cluster endpoint machine create response: %w", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return c.adoptExistingMachine(ctx, desired)
	}
	machine, err := machineFromEndpointJSON(data)
	if err != nil {
		return nil, err
	}
	if machine.ID == "" {
		machine.ID = requestURL.String()
	}
	if machine.Name == "" {
		machine.Name = c.nodeName
	}
	if err := validateMachineForGoal(machine, desired); err != nil {
		return nil, err
	}
	return machine, nil
}

func (c *clusterEndpointClient) adoptExistingMachine(ctx context.Context, desired GoalState) (*Machine, error) {
	machine, err := c.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("verify pre-created machine from cluster endpoint: %w", err)
	}
	if err := validateMachineForGoal(machine, desired); err != nil {
		return nil, err
	}
	return machine, nil
}

func (c *clusterEndpointClient) Get(ctx context.Context) (*Machine, error) {
	requestURL := c.machineURL(c.nodeName)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create cluster endpoint machine request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get machine from cluster endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, clusterEndpointHTTPError("get machine from cluster endpoint", requestURL, resp)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read cluster endpoint machine response: %w", err)
	}
	machine, err := machineFromEndpointJSON(data)
	if err != nil {
		return nil, err
	}
	if machine.ID == "" {
		machine.ID = requestURL.String()
	}
	if machine.Name == "" {
		machine.Name = c.nodeName
	}
	return machine, nil
}

func (c *clusterEndpointClient) PatchStatus(ctx context.Context, status Status) error {
	requestURL := c.machineStatusURL(c.nodeName)
	payload := machineStatusPatch{}
	payload.Properties.Status = status
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal cluster endpoint machine status request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, requestURL.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create cluster endpoint machine status request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("patch machine status through cluster endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return clusterEndpointHTTPError("patch machine status through cluster endpoint", requestURL, resp)
	}
	return nil
}

func (c *clusterEndpointClient) machineURL(machineName string) *url.URL {
	u := *c.baseURL
	u.Path = joinEndpointURLPath(u.Path, "machines", machineName)
	u.RawPath = ""
	return &u
}

func (c *clusterEndpointClient) machineStatusURL(machineName string) *url.URL {
	u := *c.baseURL
	u.Path = joinEndpointURLPath(u.Path, "machines", machineName, "status")
	u.RawPath = ""
	return &u
}

func clusterEndpointHTTPError(operation string, requestURL *url.URL, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxEndpointErrorBody))
	if resp.StatusCode == http.StatusNotFound {
		if isKubernetesServiceProxyNotFound(body) {
			return fmt.Errorf("%s: status %s: %s", operation, resp.Status, strings.TrimSpace(string(body)))
		}
		return &NotFoundError{Resource: requestURL.String()}
	}
	return fmt.Errorf("%s: status %s: %s", operation, resp.Status, strings.TrimSpace(string(body)))
}

func isKubernetesServiceProxyNotFound(data []byte) bool {
	var status kubernetesStatusError
	if err := json.Unmarshal(data, &status); err != nil {
		return false
	}
	return status.Kind == "Status" && strings.EqualFold(status.Reason, "NotFound")
}

func machineFromEndpointJSON(data []byte) (*Machine, error) {
	var armMachine armcontainerservice.Machine
	if err := json.Unmarshal(data, &armMachine); err != nil {
		return nil, fmt.Errorf("decode cluster endpoint machine response: %w", err)
	}
	machine := machineFromARM(armMachine, "", "")
	if err := machine.Validate(); err != nil {
		return nil, fmt.Errorf("validate cluster endpoint machine response: %w", err)
	}
	// Same contract as the ARM client: omitted means false, and an undecodable value leaves intent unset instead of failing unrelated lifecycle handling.
	if enabled, err := disconnectToleranceFromMachineJSON(data); err == nil {
		machine.Goal.DisconnectToleranceEnabled = &enabled
	}
	return machine, nil
}

func joinEndpointURLPath(base string, elem ...string) string {
	parts := []string{base}
	parts = append(parts, elem...)
	joined := path.Join(parts...)
	if strings.HasSuffix(elem[len(elem)-1], "/") && !strings.HasSuffix(joined, "/") {
		joined += "/"
	}
	return joined
}

var _ MachineClient = (*clusterEndpointClient)(nil)
