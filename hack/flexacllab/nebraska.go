package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Matches the upstream integration suite's package-label capable Nebraska.
const nebraskaImage = "localhost/acl-e2e-nebraska:412ae9fceb21"

const postgresImage = "docker.io/library/postgres@sha256:1d5b02d3a9941fbd52437db4107f8c52d6297dac553ca1e5c299ebb3756b4857"

type nebraska struct {
	base       string
	app, group string
	client     *http.Client
}

func (l *lab) removeNebraska() error {
	ids, err := l.cmd("podman", "pod", "ps", "--filter", "label=flexacllab="+l.Owner, "--filter", "name=^"+l.name()+"-nebraska$", "--format", "{{.ID}}")
	if err != nil || ids == "" {
		return err
	}
	if !safeName.MatchString(ids) {
		return errors.New("ambiguous lab Nebraska pod")
	}
	_, err = l.cmd("podman", "pod", "rm", "-f", ids)
	return err
}

// The only published port is the local admin endpoint. PostgreSQL listens
// on the pod's own loopback. Neither service is published on the VM bridge.
func (l *lab) startNebraska() (*nebraska, error) {
	if _, err := l.cmd("podman", "image", "exists", nebraskaImage); err != nil {
		return nil, errors.New("build the pinned Nebraska image first; see hack/flexacllab/README.md")
	}
	pod, err := l.cmd("podman", "pod", "create", "--name", l.name()+"-nebraska", "--label", "flexacllab="+l.Owner, "-p", "127.0.0.1::8000")
	if err != nil {
		return nil, err
	}
	db, err := l.cmd("podman", "run", "-d", "--pod", pod, "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "-e", "POSTGRES_DB=nebraska", postgresImage, "postgres", "-c", "listen_addresses=127.0.0.1")
	if err != nil {
		return nil, err
	}
	if err = l.wait(2*time.Minute, func() error {
		_, err := l.cmd("podman", "exec", db, "pg_isready", "-h", "127.0.0.1", "-U", "postgres", "-d", "nebraska")
		return err
	}); err != nil {
		return nil, err
	}
	if _, err = l.cmd("podman", "run", "-d", "--pod", pod, "-e", "NEBRASKA_DB_URL=postgres://postgres@127.0.0.1:5432/nebraska?sslmode=disable&connect_timeout=10", nebraskaImage, "-auth-mode=noop", "-http-static-dir=/nebraska/static", "-port=8000"); err != nil {
		return nil, err
	}
	infra, err := l.cmd("podman", "pod", "inspect", "--format", "{{.InfraContainerID}}", pod)
	if err != nil {
		return nil, err
	}
	addr, err := l.cmd("podman", "port", infra, "8000/tcp")
	if err != nil {
		return nil, err
	}
	if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
		return nil, errors.New("expected Nebraska on loopback only")
	}
	n := &nebraska{base: "http://" + addr, client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	err = l.wait(2*time.Minute, func() error { _, err := n.request(l.ctx, "/health", nil); return err })
	return n, err
}

func (n *nebraska) request(ctx context.Context, path string, body map[string]any) (string, error) {
	method := http.MethodGet
	var buf bytes.Buffer
	if body != nil {
		method = http.MethodPost
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return "", err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, n.base+path, &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return "", err
	}
	defer closeQuietly(resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("call Nebraska %s %s: HTTP %d", method, path, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(data), err
}

func (n *nebraska) create(ctx context.Context, path string, body map[string]any) (string, error) {
	out, err := n.request(ctx, path, body)
	if err != nil {
		return "", err
	}
	id := gjson.Get(out, "id").String()
	if !uuid.MatchString(id) {
		return "", fmt.Errorf("missing Nebraska ID for %s", path)
	}
	return id, nil
}

func (n *nebraska) publish(ctx context.Context, s *omaha) error {
	const name = "flexacllab"
	app, err := n.create(ctx, "/api/apps", map[string]any{"name": name, "description": "Disposable Flex rollout"})
	if err != nil {
		return err
	}
	base := "/api/apps/" + app
	digest, err := hex.DecodeString(s.image.hash)
	if err != nil {
		return err
	}
	// Nebraska package type Other (4), architecture amd64 (1). The agent
	// consumes the metadata digest from the label as hex.
	pkg, err := n.create(ctx, base+"/packages", map[string]any{"application_id": app, "type": 4, "arch": 1, "version": s.image.version, "url": s.url + "/", "filename": "target.cosi", "size": fmt.Sprint(s.image.size), "description": "target.cosi", "hash": base64.StdEncoding.EncodeToString(digest), "channels_blacklist": []string{}, "labels": map[string]string{"cosi.metadata.sha384": s.image.hash}})
	if err != nil {
		return err
	}
	channel, err := n.create(ctx, base+"/channels", map[string]any{"application_id": app, "name": name, "color": "#1b5e20", "arch": 1, "package_id": pkg})
	if err != nil {
		return err
	}
	group, err := n.create(ctx, base+"/groups", map[string]any{"name": name, "description": "Disposable Flex rollout", "channel_id": channel, "track": "pin-" + s.image.version, "policy_updates_enabled": true, "policy_safe_mode": false, "policy_office_hours": false, "policy_timezone": "UTC", "policy_period_interval": "15 minutes", "policy_max_updates_per_period": 100, "policy_update_timeout": "120 minutes"})
	if err != nil {
		return err
	}
	n.app, n.group = app, group
	return nil
}

func (n *nebraska) proxy() http.Handler {
	// Never forward arbitrary paths, encoded separators or queries to the
	// unauthenticated admin API, even if the HTTP mux normalizes a URL.
	return &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.Out.URL = &url.URL{Scheme: "http", Host: strings.TrimPrefix(n.base, "http://"), Path: "/v1/update"}
		p.Out.Host = p.Out.URL.Host
	}}
}

func (n *nebraska) verify(ctx context.Context, ids map[string]bool, version string) error {
	body, err := n.request(ctx, "/api/apps/"+n.app+"/groups/"+n.group+"/instances?status=0&page=1&perpage=50&duration=1d", nil)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, row := range gjson.Get(body, "instances").Array() {
		if row.Get("application.application_id").String() != n.app {
			continue
		}
		id := row.Get("id").String()
		if !ids[id] || seen[id] || row.Get("application.status").Int() != 4 || row.Get("application.version").String() != version {
			return errors.New("unexpected Nebraska identity, version or completion status")
		}
		seen[id] = true
	}
	if len(seen) != 2 {
		return errors.New("expected both Nebraska instances to complete")
	}
	return nil
}
