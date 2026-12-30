package main

import (
	"archive/tar"
	"context"
	"crypto/sha512"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Masterminds/semver/v3"
)

const updateApp = "com.azure.acl.updates.aks"

type cosiImage struct {
	version, hash, usrHash string
	size                   int64
}

// Trident checks the SHA-384 of the original metadata.json bytes, not the
// archive or a re-encoding. Some ACL builds omit IMAGE_VERSION from metadata.
func readCOSI(f *os.File, version string) (cosiImage, error) {
	var img cosiImage
	if _, err := semver.StrictNewVersion(version); err != nil {
		return img, errors.New("supply the exact --target-version as SemVer, including any SKU suffix")
	}
	info, err := f.Stat()
	if err != nil {
		return img, err
	}
	if !info.Mode().IsRegular() {
		return img, errors.New("expected a COSI file")
	}
	r := tar.NewReader(f)
	marker, err := r.Next()
	if err != nil || marker.Name != "cosi-marker" {
		return img, errors.New("missing COSI marker")
	}
	header, err := r.Next()
	if err != nil || header.Name != "metadata.json" || header.Typeflag != tar.TypeReg || header.Size > 16<<20 {
		return img, errors.New("missing or oversized COSI metadata")
	}
	raw, err := io.ReadAll(r)
	if err != nil {
		return img, err
	}
	var metadata struct {
		OSArch, OSRelease string
		Images            []struct {
			MountPoint string
			Verity     struct{ Roothash string }
		}
	}
	if err = json.Unmarshal(raw, &metadata); err != nil {
		return img, fmt.Errorf("parse COSI metadata: %w", err)
	}
	var variant string
	for line := range strings.Lines(metadata.OSRelease) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		value = strings.Trim(value, `"'`)
		if key == "VARIANT_ID" {
			variant = value
		}
		if key == "IMAGE_VERSION" && value != version {
			return img, errors.New("COSI IMAGE_VERSION differs from --target-version")
		}
	}
	if metadata.OSArch != "x86_64" || variant != "azurecontainerlinux" {
		return img, errors.New("expected an Azure Container Linux x86_64 image")
	}
	for _, part := range metadata.Images {
		if part.MountPoint == "/usr" {
			img.usrHash = part.Verity.Roothash
		}
	}
	if img.usrHash == "" {
		return img, errors.New("COSI has no verity hash for /usr")
	}
	img.hash = fmt.Sprintf("%x", sha512.Sum384(raw))
	img.version = version
	img.size = info.Size()
	return img, nil
}

// A single pinned Omaha offer. The guest reaches workstation loopback via
// QEMU's 10.0.2.2 alias. No cluster credentials or image bytes go into logs.
type omaha struct {
	image               cosiImage
	url, from           string
	ca                  string
	proxy               http.Handler
	checked, downloaded atomic.Bool
	emptyTrack          atomic.Bool
}

func (s *omaha) update(w http.ResponseWriter, r *http.Request) {
	var request struct {
		XMLName  xml.Name `xml:"request"`
		Protocol string   `xml:"protocol,attr"`
		Apps     []struct {
			ID      string     `xml:"appid,attr"`
			Track   string     `xml:"track,attr"`
			Version string     `xml:"version,attr"`
			Check   *struct{}  `xml:"updatecheck"`
			Ping    *struct{}  `xml:"ping"`
			Events  []struct{} `xml:"event"`
		} `xml:"app"`
	}
	if err := xml.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil || request.Protocol != "3.0" || len(request.Apps) != 1 || request.Apps[0].ID != updateApp {
		http.Error(w, "invalid Omaha request", 400)
		return
	}
	app := request.Apps[0]
	w.Header().Set("Content-Type", "text/xml")
	fmt.Fprintf(w, `<response protocol="3.0" server="flexacllab"><daystart elapsed_seconds="0"/><app appid="%s" status="ok">`, updateApp)
	if app.Ping != nil {
		_, _ = io.WriteString(w, `<ping status="ok"/>`)
	}
	if app.Check != nil {
		if app.Track == "pin-"+s.image.version && app.Version == s.from {
			s.checked.Store(true)
			fmt.Fprintf(w, `<updatecheck status="ok"><urls><url codebase="%s/"/></urls><manifest version="%s"><packages><package name="target.cosi" size="%d" required="true"><labels><label key="cosi.metadata.sha384" value="%s"/></labels></package></packages></manifest></updatecheck>`, s.url, s.image.version, s.image.size, s.image.hash)
		} else {
			if app.Track == "pin-empty" && app.Version == s.from {
				s.emptyTrack.Store(true)
			}
			_, _ = io.WriteString(w, `<updatecheck status="noupdate"/>`)
		}
	}
	for range app.Events {
		_, _ = io.WriteString(w, `<event status="ok"/>`)
	}
	_, _ = io.WriteString(w, `</app></response>`)
}

func (s *omaha) handler(f *os.File) http.Handler {
	mux := http.NewServeMux()
	update := s.proxy
	if update == nil {
		update = http.HandlerFunc(s.update)
	}
	mux.Handle("POST /v1/update", update)
	mux.Handle("POST /v1/update/{$}", update)
	mux.HandleFunc("GET /target.cosi", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.downloaded.Store(true)
		}
		// Every parallel range needs its own seek position, starting at the
		// archive marker even after the metadata reader advanced the file.
		http.ServeContent(w, r, "target.cosi", time.Time{}, io.NewSectionReader(f, 0, s.image.size))
	})
	return mux
}

func (l *lab) serveCOSI(f *os.File, img cosiImage, from string) (*omaha, func() error, error) {
	return l.serveUpdate(f, img, from, "127.0.0.1", "10.0.2.2", nil, []*lab{l})
}

func (l *lab) serveUpdate(f *os.File, img cosiImage, from, bind, host string, proxy http.Handler, workers []*lab) (*omaha, func() error, error) {
	dir, err := os.MkdirTemp(l.file(""), "omaha-")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if _, err = l.cmd("openssl", "req", "-x509", "-newkey", "rsa:3072", "-nodes", "-days", "1", "-subj", "/CN=flexacllab", "-addext", "subjectAltName=IP:"+host, "-keyout", key, "-out", cert); err != nil {
		return nil, nil, err
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		return nil, nil, err
	}
	public, err := os.ReadFile(filepath.Clean(cert))
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp4", bind+":0")
	if err != nil {
		return nil, nil, err
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		return nil, nil, err
	}
	s := &omaha{image: img, url: "https://" + host + ":" + port, from: from, ca: string(public), proxy: proxy}
	// Older Trident OpenSSL builds mishandle TLS 1.3 post-handshake tickets.
	srv := &http.Server{Handler: s.handler(f), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: 20 * time.Minute, IdleTimeout: time.Minute,
		TLSConfig: &tls.Config{ // #nosec G402 -- Trident compatibility on the disposable loopback server only.
			MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
			Certificates: []tls.Certificate{pair}, SessionTicketsDisabled: true,
		},
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	anchor := "/etc/pki/ca-trust/source/anchors/" + l.name() + ".crt"
	link := "/etc/pki/tls/certs/" + l.name() + ".pem"
	var installed []*lab
	stop := func() error {
		_ = srv.Close()
		var result error
		for _, worker := range installed {
			cleanup := *worker
			ctx, cancel := context.WithTimeout(context.WithoutCancel(l.ctx), time.Minute)
			cleanup.ctx = ctx
			if err := cleanup.onHost("rm -f " + anchor + " " + link + "\nupdate-ca-trust extract\nopenssl rehash /etc/pki/tls/certs"); err != nil {
				result = errors.Join(result, fmt.Errorf("remove temporary test trust from %s: %w", worker.node("local"), err))
			}
			cancel()
		}
		return result
	}
	for _, worker := range workers {
		installed = append(installed, worker)
		if err = worker.put("local", anchor, strings.NewReader(s.ca)); err == nil {
			err = worker.onHost("chmod 0644 " + anchor + "\nupdate-ca-trust extract\ninstall -m 0644 " + anchor + " " + link + "\nopenssl rehash /etc/pki/tls/certs")
		}
		if err != nil {
			return nil, nil, errors.Join(fmt.Errorf("install test server trust: %w", err), stop())
		}
	}
	return s, stop, nil
}
