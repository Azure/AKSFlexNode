package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestReadyAfterRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode                       string
		serviceStarting, artifactMissing bool
	}{
		{"already running", "container", false, false},
		{"service activating", "container", true, false},
		{"container not created", "container", false, true},
		{"native process not started", "native", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Mode = tc.mode
			id := strings.Repeat("a", 64)
			if tc.mode == "container" {
				id = "sha256:" + id
			}
			l.Expected["local"] = id
			// The API still reports Ready from the previous boot. Neither
			// Kubernetes wait delays the first attempt to inspect the agent.
			var nodeReady, artifactReady, serving bool
			serviceStarting, artifactMissing := tc.serviceStarting, tc.artifactMissing
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				args := strings.Join(c.Args, " ")
				switch {
				case strings.HasPrefix(args, "kubectl wait"):
					nodeReady = slices.Contains(c.Args, "--for=condition=Ready")
				case strings.Contains(args, "systemctl is-active"):
					if !nodeReady {
						t.Fatal("expected a previously Ready Node")
					}
					if serviceStarting {
						serviceStarting = false
						return nil, errors.New("activating")
					}
				case strings.Contains(args, "containers info"), strings.Contains(args, "sha256sum /proc/"):
					if artifactMissing {
						artifactMissing = false
						return nil, errors.New("not yet available")
					}
					artifactReady = true
					if tc.mode == "native" {
						return []byte(id + "  /proc/123/exe"), nil
					}
					return []byte("example/agent@" + id), nil
				case strings.Contains(args, "get csr"):
					if !artifactReady {
						t.Fatal("checked serving TLS before agent startup")
					}
					return []byte(`{"items":[]}`), nil
				case strings.Contains(args, "/proxy/healthz"):
					serving = true
					return []byte("ok"), nil
				case strings.Contains(args, "get cm/aks-flex-machines"):
					if !serving {
						t.Fatal("checked registration before serving TLS")
					}
					return fmt.Appendf(nil, `{"name":%q,"properties":{"eTag":"1"}}`, l.node("local")), nil
				case strings.Contains(args, "appliedSettingsVersion"):
					return []byte("1"), nil
				default:
					t.Fatalf("unexpected command: %s", commandName(c.Args))
				}
				return nil, nil
			}
			synctest.Test(t, func(t *testing.T) {
				l.ctx = t.Context()
				start := time.Now()
				if err := l.ready("local"); err != nil {
					t.Fatal(err)
				}
				if !serving || (time.Since(start) > 0) != (tc.serviceStarting || tc.artifactMissing) {
					t.Fatalf("serving=%v, elapsed=%s", serving, time.Since(start))
				}
			})
		})
	}
}

func TestAgentReadinessBound(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		wrongImage, cancel bool
	}{
		{"never active", false, false}, {"persistent mismatch", true, false}, {"cancelled", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			l.Expected["local"] = "sha256:" + strings.Repeat("a", 64)
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if !tc.wrongImage {
					return nil, errors.New("inactive")
				}
				if strings.Contains(c.Args[len(c.Args)-1], "containers info") {
					return []byte("example/agent@sha256:" + strings.Repeat("b", 64)), nil
				}
				return nil, nil
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				l.ctx = ctx
				want, duration := context.DeadlineExceeded, 2*time.Minute
				if tc.cancel {
					want, duration = context.Canceled, time.Second
					time.AfterFunc(duration, cancel)
				}
				start := time.Now()
				err := l.waitAgentReady("local")
				if !errors.Is(err, want) || time.Since(start) != duration {
					t.Fatalf("elapsed=%s, error=%v", time.Since(start), err)
				}
				if tc.wrongImage && !strings.Contains(err.Error(), "does not match expected artifact") {
					t.Fatalf("lost artifact mismatch: %v", err)
				}
			})
		})
	}
}
