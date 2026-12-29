package main

import (
	"archive/tar"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestCOSIOffer(t *testing.T) {
	t.Parallel()
	const version = "3.20261129.1+kvm"
	const raw = `{ "osArch":"x86_64", "osRelease":"VARIANT_ID=azurecontainerlinux\nIMAGE_VERSION=\"3.20261129.1+kvm\"\n", "images":[{"mountPoint":"/usr","verity":{"roothash":"target"}}] }` + "\n"
	f, err := os.CreateTemp(t.TempDir(), "*.cosi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeQuietly(f) })
	archive := tar.NewWriter(f)
	for _, entry := range []struct{ name, body string }{{"cosi-marker", ""}, {"metadata.json", raw}, {"data", "payload"}} {
		if err = archive.WriteHeader(&tar.Header{Name: entry.name, Size: int64(len(entry.body)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(archive, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err = archive.Close(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "3.20261129.1", version + "-other"} {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if _, err = readCOSI(f, bad); err == nil {
			t.Fatalf("accepted mismatched version %q", bad)
		}
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	img, err := readCOSI(f, version)
	if err != nil || img.usrHash != "target" {
		t.Fatalf("image=%v err=%v", img, err)
	}
	s := &omaha{image: img, url: "https://10.0.2.2:1122", from: "3.20261128.1"}
	h := s.handler(f)
	for _, tc := range []struct {
		name, app, track, from, want string
		code                         int
	}{
		{"pinned SKU", updateApp, "pin-" + version, s.from, fmt.Sprintf(`key="cosi.metadata.sha384" value="%x"`, sha512.Sum384([]byte(raw))), 200},
		{"wrong SKU", updateApp, "pin-3.20261129.1", s.from, "noupdate", 200},
		{"wrong source", updateApp, "pin-" + version, "0.0.0", "noupdate", 200},
		{"wrong product", "other", "pin-" + version, s.from, "invalid Omaha request", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			request := fmt.Sprintf(`<request protocol="3.0"><app appid="%s" track="%s" version="%s"><ping/><updatecheck/><event/></app></request>`, tc.app, tc.track, tc.from)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/update", strings.NewReader(request)))
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("%d: %s", w.Code, w.Body.String())
			}
		})
	}
	for _, tc := range []struct {
		header, want string
		code         int
	}{{"bytes=0-10", "cosi-marker", 206}, {"bytes=512-524", "metadata.json", 206}, {"bytes=999999-", "", 416}} {
		t.Run(tc.header, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest("GET", "/target.cosi", nil)
			req.Header.Set("Range", tc.header)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.code || tc.code == 206 && w.Body.String() != tc.want {
				t.Fatalf("unexpected range: %d %q", w.Code, w.Body.String())
			}
		})
	}
}

func TestUpdateOwnership(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, uid, annotation string
		allow                 bool
	}{
		{"no outstanding request", "original", `{}`, true},
		{"replacement Node", "replacement", `{}`, false},
		{"another writer", "original", `{"acl.azure.com/update-request":"private"}`, false},
		{"empty annotation", "original", `{"acl.azure.com/update-request":""}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			patched := false
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				switch c.Args[1] {
				case "get":
					return []byte(fmt.Sprintf(`{"metadata":{"uid":"%s","resourceVersion":"47","annotations":%s}}`, tc.uid, tc.annotation)), nil
				case "patch":
					body, err := io.ReadAll(c.Stdin)
					if err != nil || !strings.Contains(string(body), `"resourceVersion":"47"`) || !strings.Contains(strings.Join(c.Args, " "), "--as=writer") {
						t.Fatal("unconditional or unattributed update")
					}
					patched = true
					return nil, nil
				default:
					t.Fatal("unexpected invocation")
					return nil, nil
				}
			}
			err := l.writeUpdate("original", "", "request", "writer")
			if (err == nil) != tc.allow || patched != tc.allow || err != nil && strings.Contains(err.Error(), "private") {
				t.Fatalf("patched=%t err=%v", patched, err)
			}
		})
	}
}

func TestCommitCorrelation(t *testing.T) {
	t.Parallel()
	const commit = `{"schemaVersion":"1.0","nodeUpdateId":"update","operationId":"step","operation":"commit","code":"Success"}`
	for _, tc := range []struct{ name, from, to, want string }{
		{"matching", "", "", "Success"},
		{"new minor", "1.0", "1.12", "Success"},
		{"new major", "1.0", "2.0", ""},
		{"other step", "step", "previous", ""},
		{"other update", `"update"`, `"previous"`, ""},
		{"pre-reboot", "commit", "finalize", ""},
		{"boot failed", "Success", "TargetBootFailed", "TargetBootFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := updateRequest{Update: "update", ID: "step"}
			if got := r.status(strings.Replace(commit, tc.from, tc.to, 1), "commit"); got != tc.want {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestUpdateRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, after string
		patches     int
		ok          bool
	}{
		{"status changed", "stage", 2, true},
		{"lost response", "finalize", 1, true},
		{"writer changed", "other", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := newTestLab(t)
			request := "stage"
			patches := 0
			l.execute = func(c *exec.Cmd) ([]byte, error) {
				if c.Args[1] == "get" {
					return []byte(fmt.Sprintf(`{"metadata":{"uid":"node","resourceVersion":"%d","annotations":{"acl.azure.com/update-request":"%s"}}}`, 10+patches, request)), nil
				}
				body, err := io.ReadAll(c.Stdin)
				if err != nil || !strings.Contains(string(body), fmt.Sprintf(`"resourceVersion":"%d"`, 10+patches)) {
					t.Fatal("patch didn't use the latest resource version")
				}
				patches++
				if patches == 1 {
					request = tc.after
					return nil, errors.New("conflict or lost connection")
				}
				return nil, nil
			}
			err := l.writeUpdate("node", "stage", "finalize", "")
			if (err == nil) != tc.ok || patches != tc.patches {
				t.Fatalf("patches=%d err=%v", patches, err)
			}
		})
	}
}
