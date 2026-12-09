//go:build linux

package hostlock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAcquireConflictAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	first, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireAt(path, unix.Flock); !errors.Is(err, ErrConflict) {
		t.Fatalf("second acquire error = %v, want ErrConflict", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed: %v", err)
	}
	second, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatalf("reacquire error = %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file was removed after reacquire: %v", err)
	}
}

func TestUnsupportedFilesystem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	unsupported := func(int, int) error { return unix.EOPNOTSUPP }
	if _, err := AcquireAt(path, unsupported); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("error = %v, want ErrUnsupported", err)
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	lock, err := AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("second release error = %v", err)
	}
}

// The lock file must not be opened through a symbolic link: the state
// directory is trusted only as far as host root is trusted, and a replaced
// lock path must not hand the lock to another file.
func TestAcquireRefusesSymlinkedLockFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.lock")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "sbr-executor.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireAt(link, unix.Flock); err == nil {
		t.Fatal("acquired the host lock through a symbolic link")
	}
}

// An existing state directory may arrive with looser permissions (for
// example a hostPath mount); acquiring the lock must tighten it to 0700.
func TestAcquireTightensExistingStateDir(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireAt(filepath.Join(stateDir, "sbr-executor.lock"), unix.Flock); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("state dir mode = %o, want 700", got)
	}
}
