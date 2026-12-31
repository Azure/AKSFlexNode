package utilio

import (
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInstallFileInRootPreservesMode(t *testing.T) {
	t.Parallel()
	const childEnv = "AKS_FLEX_NODE_TEST_RESTRICTIVE_UMASK"
	if os.Getenv(childEnv) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestInstallFileInRootPreservesMode$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("restrictive umask test failed: %v\n%s", err, output)
		}
		return
	}
	syscall.Umask(0o027)

	for _, tc := range []struct {
		name  string
		perm  os.FileMode
		write func(*os.Root, string, os.FileMode) error
	}{
		{"executable", 0o755, func(root *os.Root, path string, perm os.FileMode) error {
			return InstallFileInRoot(root, path, strings.NewReader("binary"), perm, 1024)
		}},
		{"config", 0o644, func(root *os.Root, path string, perm os.FileMode) error {
			return WriteFileInRoot(root, path, []byte("config"), perm)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if err := tc.write(root, "subdir/file", tc.perm); err != nil {
				t.Fatal(err)
			}
			info, err := root.Stat("subdir/file")
			if err != nil || info.Mode().Perm() != tc.perm {
				t.Fatalf("mode = %v, %v; want %v", info, err, tc.perm)
			}
		})
	}
}

func TestSHA256RegularFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "agent")
	if err := os.WriteFile(path, []byte("agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "current")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	digest, err := SHA256RegularFile(link, 5)
	if err != nil || digest != sha256.Sum256([]byte("agent")) {
		t.Fatalf("hash symlinked host binary: %x, %v", digest, err)
	}
	if _, err := SHA256RegularFile(path, 4); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized file error = %v", err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SHA256RegularFile(fifo, 5); err == nil {
		t.Fatal("accepted a FIFO")
	}
}

func TestInstallFileInRootConfinesWorkerWrites(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"parent escape", "final symlink", "relative parent", "size limit"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, outside := t.TempDir(), t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			sentinel := filepath.Join(outside, "agent")
			if err := os.WriteFile(sentinel, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			path := "bin/agent"
			switch name {
			case "parent escape":
				if err := root.Symlink(outside, "bin"); err != nil {
					t.Fatal(err)
				}
			case "final symlink":
				if err := root.Mkdir("bin", 0o750); err != nil {
					t.Fatal(err)
				}
				if err := root.Symlink(sentinel, path); err != nil {
					t.Fatal(err)
				}
			case "relative parent":
				if err := root.Mkdir("real", 0o750); err != nil {
					t.Fatal(err)
				}
				if err := root.Symlink("real", "bin"); err != nil {
					t.Fatal(err)
				}
			}
			limit := int64(11)
			if name == "size limit" {
				limit = 3
			}
			err = InstallFileInRoot(root, path, strings.NewReader("replacement"), 0o750, limit)
			if (name == "parent escape" || name == "size limit") && err == nil {
				t.Fatal("expected an error")
			}
			if name == "size limit" && !errors.Is(err, ErrFileTooLarge) {
				t.Fatalf("size limit error = %v", err)
			}
			if (name == "final symlink" || name == "relative parent") && err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(sentinel)
			if err != nil || string(got) != "original" {
				t.Fatalf("outside file = %q, %v", got, err)
			}
			if name == "final symlink" || name == "relative parent" {
				got, err := root.ReadFile(path)
				if err != nil || string(got) != "replacement" {
					t.Fatalf("installed file = %q, %v", got, err)
				}
			}
		})
	}
}

func TestSHA256RegularFileInRootRejectsFIFO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := syscall.Mkfifo(filepath.Join(dir, "agent"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SHA256RegularFileInRoot(root, "agent", 1024); err == nil {
		t.Fatal("accepted a FIFO as an executable")
	}
	if _, err := ReadRegularFileInRoot(root, "agent", 1024); err == nil {
		t.Fatal("read a FIFO as a regular file")
	}
}

func TestReadRegularFileInRoot(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("regular", []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(outside, "escape"); err != nil {
		t.Fatal(err)
	}
	content, err := ReadRegularFileInRoot(root, "regular", 4)
	if err != nil || string(content) != "data" {
		t.Fatalf("regular file = %q, %v", content, err)
	}
	if _, err := ReadRegularFileInRoot(root, "regular", 3); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("oversized file error = %v", err)
	}
	if _, err := ReadRegularFileInRoot(root, "escape", 4); err == nil {
		t.Fatal("read through escaping symlink")
	}
}

func TestWriteFileInRoot(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"replace", "empty content", "relative directory symlink", "escape", "directory destination"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			path := "units/test.service"
			wantErr := false
			switch name {
			case "replace":
				if err := WriteFileInRoot(root, path, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "relative directory symlink":
				if err := root.Mkdir("real", 0o700); err != nil {
					t.Fatal(err)
				}
				if err := root.Symlink("real", "units"); err != nil {
					t.Fatal(err)
				}
			case "escape":
				wantErr = true
				outside := t.TempDir()
				if err := root.Symlink(outside, "units"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					entries, err := os.ReadDir(outside)
					if err != nil || len(entries) != 0 {
						t.Errorf("root escape: %v, %v", entries, err)
					}
				})
			case "directory destination":
				wantErr = true
				if err := root.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			content := []byte("new")
			if name == "empty content" {
				content = nil
			}
			err = WriteFileInRoot(root, path, content, 0o600)
			if (err != nil) != wantErr {
				t.Fatalf("WriteFileInRoot = %v, want error %v", err, wantErr)
			}
			if name == "escape" {
				return
			}
			entries, err := os.ReadDir(filepath.Join(dir, "units"))
			if err != nil || len(entries) != 1 || entries[0].Name() != "test.service" {
				t.Fatalf("temporary files retained: %v, %v", entries, err)
			}
			if wantErr {
				return
			}
			got, err := root.ReadFile(path)
			if err != nil || string(got) != string(content) {
				t.Fatalf("published file = %q, %v", got, err)
			}
			info, err := root.Stat(path)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("permissions = %v, %v", info, err)
			}
		})
	}
}
