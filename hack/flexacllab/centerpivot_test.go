package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestFleetWorkerIsolation(t *testing.T) {
	t.Parallel()
	l := newTestLab(t)
	l.Workers = 2
	l.ACLUpdates = true
	l.Port = 2010
	l.PeerPort = 2011
	p := l.worker("peer")
	if err := l.validate(); err != nil {
		t.Fatal(err)
	}
	if p.kubeconfig() != l.kubeconfig() || p.localClusterID() != l.localClusterID() || p.bridge() != l.bridge() || p.node("local") != l.node("peer") {
		t.Fatal("workers do not share the intended cluster")
	}
	if p.vmUUID() == l.vmUUID() || p.workerIP() == l.workerIP() || p.clusterMAC() == l.clusterMAC() || p.tap() == l.tap() || !slices.Contains(l.links(), p.tap()) {
		t.Fatal("VM identities or network collide")
	}
	if !slices.Contains(p.sshArgs("local"), "2011") || slices.Contains(l.sshArgs("local"), "2011") {
		t.Fatal("SSH targets the wrong worker")
	}
	for _, name := range []string{"qemu.pid", "vars.fd", "disk.qcow2", "booted"} {
		if l.vmFile(name) == p.vmFile(name) || l.vmFile(name) != l.file(name) {
			t.Fatalf("shared or relocated %s", name)
		}
	}
	for _, env := range []string{"azure", "hybrid"} {
		t.Run(env, func(t *testing.T) {
			t.Parallel()
			other := newTestLab(t)
			other.Workers = 2
			other.ACLUpdates = true
			other.Environment = env
			if other.validate() == nil {
				t.Fatal("accepted a nonlocal fleet")
			}
		})
	}
}

func TestNebraskaProxyScope(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.RequestURI != "/v1/update" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
			return
		}
		_, _ = io.Copy(w, r.Body)
	}))
	t.Cleanup(upstream.Close)
	n := &nebraska{base: upstream.URL}
	handler := (&omaha{proxy: n.proxy()}).handler(nil)
	for _, tc := range []struct {
		path string
		code int
	}{{"/v1/update", 200}, {"/v1/update/?ignored=1", 200}, {"/api/apps", 404}, {"/v1/update/api/apps", 404}, {"/v1/update%2F..%2Fapi", 404}} {
		t.Run(tc.path, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest("POST", tc.path, strings.NewReader("request")))
			if w.Code != tc.code || tc.code == 200 && w.Body.String() != "request" {
				t.Fatalf("got HTTP %d", w.Code)
			}
		})
	}
}

func TestPivotSequence(t *testing.T) {
	t.Parallel()
	const target = "3.20261129.1"
	const endpoint = "https://example.invalid/v1/update"
	stage := updateRequest{Schema: "1.0", Update: "44444444-1111-2222-3333-444444444444", ID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", Operation: "stage", Version: target, Server: endpoint, App: "test", Track: "pin-" + target}
	for _, tc := range []struct {
		name        string
		change      func(*updateRequest)
		tainted, ok bool
	}{
		{"ordered", nil, true, true}, {"no taint", nil, false, false},
		{"wrong server", func(r *updateRequest) { r.Server = "https://other.invalid" }, true, false},
		{"other update", func(r *updateRequest) { r.Update = r.ID }, true, false},
		{"same operation ID", func(r *updateRequest) { r.ID = stage.ID }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &pivotProgress{}
			var commit string
			observe := func(req updateRequest, tainted bool) error {
				data, err := json.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				var taints []map[string]string
				if tainted {
					taints = append(taints, map[string]string{"key": pivotPrefix + "updating", "effect": "NoSchedule"})
				}
				node, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": "worker", "annotations": map[string]string{requestKey: string(data), "acl.azure.com/update-commit-status": commit}}, "spec": map[string]any{"taints": taints}})
				if err != nil {
					t.Fatal(err)
				}
				return s.observe(gjson.ParseBytes(node), "worker", target, endpoint, "test")
			}
			if err := observe(stage, false); err != nil {
				t.Fatal(err)
			}
			req := stage
			req.Operation = "finalize"
			req.ID = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
			if tc.change != nil {
				tc.change(&req)
			}
			if err := observe(req, tc.tainted); (err == nil) != tc.ok {
				t.Fatalf("finalize: %v", err)
			}
			if tc.ok {
				if observe(req, false) == nil {
					t.Fatal("accepted untainted finalize before commit")
				}
				commit = `{"schemaVersion":"1.0","nodeUpdateId":"` + req.Update + `","operationId":"` + stage.ID + `","operation":"commit","code":"Success"}`
				if observe(req, false) == nil {
					t.Fatal("accepted an unrelated commit")
				}
				commit = strings.Replace(commit, stage.ID, req.ID, 1)
				if err := observe(req, false); err != nil || !s.committed {
					t.Fatalf("recovery: %v", err)
				}
			}
		})
	}
}
