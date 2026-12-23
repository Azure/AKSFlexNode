package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Errors from net/http may include the complete SAS, even on redirects.
func (l *lab) fetch(url, byteRange string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(l.ctx, http.MethodGet, url, nil)
	if err != nil || req.URL.Scheme != "https" {
		return nil, errors.New("expected HTTPS download URL")
	}
	want := http.StatusOK
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
		want = http.StatusPartialContent
	}
	client := http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req) // #nosec G704 -- pinned downloads or Azure grant-access URL
	if err != nil {
		return nil, errors.New("HTTPS download failed")
	}
	if resp.StatusCode != want {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	return resp, nil
}
func (l *lab) download(url, path, digest string) error {
	if sum, err := checksum(path); err == nil && sum == digest {
		return nil
	}
	resp, err := l.fetch(url, "")
	if err != nil {
		return err
	}
	defer closeQuietly(resp.Body)
	file, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, resp.Body)
	closeErr := file.Close()
	if err != nil {
		return errors.New("incomplete download")
	}
	if closeErr != nil {
		return closeErr
	}
	if sum, err := checksum(path); err != nil || sum != digest {
		return errors.New("download checksum mismatch")
	}
	return nil
}

func (l *lab) cachedImage() string {
	return l.path("images/" + l.Gallery + "-kvm-" + l.Build + ".qcow2")
}

func (l *lab) exportImage() error {
	if err := os.MkdirAll(l.path("images"), 0700); err != nil {
		return err
	}
	dest := l.cachedImage()
	if _, err := os.Stat(dest); errors.Is(err, os.ErrNotExist) {
		raw := l.file("export.raw")
		defer func() { _ = os.Remove(raw) }()
		if err = l.exportDisk(raw); err != nil {
			return err
		}
		if _, err = l.cmd("qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, dest+".part"); err != nil {
			return err
		}
		if _, err = l.cmd("qemu-img", "check", "-q", "-f", "qcow2", dest+".part"); err != nil {
			return err
		}
		if err = os.Rename(dest+".part", dest); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	l.Image = dest
	if l.Environment == "local" {
		if err := l.deleteGroup(); err != nil {
			return err
		}
		l.Subscription = ""
	}
	return l.save()
}
func (l *lab) exportDisk(raw string) error {
	disk := "export-" + randomID(6)
	if err := l.create("disk", "create", "-n", disk, "-l", l.Location, "--sku", "Standard_LRS", "--gallery-image-reference", l.imageID("kvm"), "--tags", "flexacllab="+l.Owner); err != nil {
		return err
	}
	sas, err := l.resource("disk", "grant-access", "-n", disk, "--access-level", "Read", "--duration-in-seconds", "3600", "--query", "accessSas || accessSAS")
	if err != nil {
		return err
	}
	err = l.pageBlob(sas, raw)
	if _, revokeErr := l.resource("disk", "revoke-access", "-n", disk); revokeErr != nil {
		return errors.Join(err, revokeErr)
	}
	_, deleteErr := l.resource("disk", "delete", "-n", disk, "--yes")
	return errors.Join(err, deleteErr)
}

// Azure's OS disk is a sparse fixed VHD. Copy only allocated pages and
// exclude the footer rather than relying on QEMU's CHS geometry inference.
func (l *lab) pageBlob(sas, raw string) error {
	if !strings.HasPrefix(sas, "https://") {
		return errors.New("disk export did not return a SAS")
	}
	resp, err := l.fetch(sas+"&comp=pagelist", "")
	if err != nil {
		return err
	}
	defer closeQuietly(resp.Body)
	size, err := strconv.ParseInt(resp.Header.Get("x-ms-blob-content-length"), 10, 64)
	if err != nil || size <= 512 {
		return errors.New("invalid page blob length")
	}
	var pages struct {
		Ranges []struct{ Start, End int64 } `xml:"PageRange"`
	}
	if xml.NewDecoder(resp.Body).Decode(&pages) != nil || len(pages.Ranges) == 0 {
		return errors.New("invalid page list")
	}
	f, err := os.OpenFile(filepath.Clean(raw), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer closeQuietly(f)
	for _, r := range pages.Ranges {
		if r.Start < 0 || r.End < r.Start || r.End >= size {
			return errors.New("invalid page range")
		}
		if _, err = f.Seek(r.Start, io.SeekStart); err != nil {
			return err
		}
		for start := r.Start; start <= r.End; {
			end := min(r.End, start+(32<<20)-1)
			part, err := l.fetch(sas, fmt.Sprintf("bytes=%d-%d", start, end))
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, part.Body, end-start+1)
			_ = part.Body.Close()
			if err != nil {
				return errors.New("incomplete disk export")
			}
			start = end + 1
		}
	}
	footer := make([]byte, 512)
	if _, err = f.ReadAt(footer, size-512); err != nil || string(footer[:8]) != "conectix" {
		return errors.New("missing fixed VHD footer")
	}
	return f.Truncate(size - 512)
}
