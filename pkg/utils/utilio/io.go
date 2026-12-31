package utilio

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/renameio/v2"
)

var ErrFileTooLarge = errors.New("file exceeds maximum allowed size")

// InstallFile writes the content from the provided reader to a local file with specified permissions.
// It limits the size of the content to 1 GiB and returns an error if the limit is exceeded.
// It ensures that the target directory exists and handles the file writing atomically.
//
// NOTE: we assume the filename is trusted and cleaned without path traversal characters.
func InstallFile(filename string, r io.Reader, perm os.FileMode) error {
	const maxFileSize = 1 * 1024 * 1024 * 1024 // 1 GiB
	return InstallFileWithLimitedSize(filename, r, perm, maxFileSize)
}

// InstallFileWithLimitedSize streams content to local file with limited size and specified permissions.
// It ensures that the target directory exists and handles the file writing atomically.
// The temp file is created in the same directory as the destination to preserve
// the correct SELinux label.
//
// NOTE: we assume the filename is trusted and cleaned without path traversal characters.
func InstallFileWithLimitedSize(filename string, r io.Reader, perm os.FileMode, maxBytes int64) error {
	if maxBytes <= 0 {
		return fmt.Errorf("invalid maxBytes: %d", maxBytes)
	}
	if err := os.MkdirAll(filepath.Dir(filename), 0750); err != nil {
		return err
	}

	pf, err := renameio.NewPendingFile(filename, renameio.WithPermissions(perm), renameio.WithTempDir(filepath.Dir(filename)))
	if err != nil {
		return err
	}
	defer pf.Cleanup() // nolint:errcheck // pending file cleanup

	lr := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(pf, lr)
	if err != nil {
		return err
	}
	if n > maxBytes {
		return fmt.Errorf("%w: %d bytes exceeds limit %d", ErrFileTooLarge, n, maxBytes)
	}

	if err := pf.CloseAtomicallyReplace(); err != nil {
		return err
	}
	return nil
}

// WriteFile writes the provided content to a local file with specified permissions.
// It ensures that the target directory exists and handles the file writing atomically.
// The temp file is created in the same directory as the destination to preserve
// the correct SELinux label.
//
// NOTE: we assume the filename is trusted and cleaned without path traversal characters.
func WriteFile(filename string, content []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0750); err != nil {
		return err
	}

	return renameio.WriteFile(filename, content, perm, renameio.WithTempDir(filepath.Dir(filename)))
}

// WriteFileInRoot is WriteFile's worker-rootfs counterpart. All paths, including
// the temporary file and publication, remain beneath root even through symlinks.
// os.Root cannot be passed to renameio, so publication uses root-relative Rename.
// The caller owns filename and decides whether existing content may be replaced.
func WriteFileInRoot(root *os.Root, filename string, content []byte, perm os.FileMode) error {
	maxBytes := max(int64(len(content)), 1)
	return InstallFileInRoot(root, filename, bytes.NewReader(content), perm, maxBytes)
}

// InstallFileInRoot streams a file into a worker rootfs without following paths outside it.
func InstallFileInRoot(root *os.Root, filename string, r io.Reader, perm os.FileMode, maxBytes int64) error {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return fmt.Errorf("invalid maxBytes: %d", maxBytes)
	}
	if err := root.MkdirAll(filepath.Dir(filename), 0o750); err != nil {
		return err
	}
	tmp := filename + "." + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	defer root.Remove(tmp) //nolint:errcheck // best-effort temporary file cleanup
	n, copyErr := io.Copy(f, io.LimitReader(r, maxBytes+1))
	if n > maxBytes {
		copyErr = fmt.Errorf("%w: %d bytes exceeds limit %d", ErrFileTooLarge, n, maxBytes)
	}
	if copyErr == nil {
		copyErr = f.Chmod(perm)
	}
	if copyErr == nil {
		copyErr = f.Sync()
	}
	if err := errors.Join(copyErr, f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, filename)
}

func openRegularFileInRoot(root *os.Root, filename string) (*os.File, error) {
	file, err := root.OpenFile(filename, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	return checkedRegularFile(file, err, filename)
}

func checkedRegularFile(file *os.File, err error, filename string) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("%s is not a regular file", filename)
	}
	return file, nil
}

// ReadRegularFileInRoot reads a size-limited worker file without blocking on special files.
func ReadRegularFileInRoot(root *os.Root, filename string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return nil, fmt.Errorf("invalid maxBytes: %d", maxBytes)
	}
	file, err := openRegularFileInRoot(root, filename)
	if err != nil {
		return nil, err
	}
	defer file.Close() //nolint:errcheck // read result is authoritative
	content, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds limit %d", ErrFileTooLarge, filename, maxBytes)
	}
	return content, nil
}

// SHA256RegularFile hashes a size-limited host file without blocking on special files.
// The caller must provide a trusted host path; symlinks are followed.
func SHA256RegularFile(filename string, maxBytes int64) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return digest, fmt.Errorf("invalid maxBytes: %d", maxBytes)
	}
	file, err := os.OpenFile(filename, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // caller provides trusted host path
	file, err = checkedRegularFile(file, err, filename)
	if err != nil {
		return digest, err
	}
	defer file.Close() //nolint:errcheck // read result is authoritative
	return hashRegularFile(file, maxBytes)
}

// SHA256RegularFileInRoot rejects special files before reading worker-controlled content.
func SHA256RegularFileInRoot(root *os.Root, filename string, maxBytes int64) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return digest, fmt.Errorf("invalid maxBytes: %d", maxBytes)
	}
	file, err := openRegularFileInRoot(root, filename)
	if err != nil {
		return digest, err
	}
	defer file.Close() //nolint:errcheck // read result is authoritative
	return hashRegularFile(file, maxBytes)
}

func hashRegularFile(file *os.File, maxBytes int64) ([sha256.Size]byte, error) {
	var digest [sha256.Size]byte
	hasher := sha256.New()
	n, err := io.Copy(hasher, io.LimitReader(file, maxBytes+1))
	if err != nil {
		return digest, err
	}
	if n > maxBytes {
		return digest, fmt.Errorf("%w: %d bytes exceeds limit %d", ErrFileTooLarge, n, maxBytes)
	}
	copy(digest[:], hasher.Sum(nil))
	return digest, nil
}
