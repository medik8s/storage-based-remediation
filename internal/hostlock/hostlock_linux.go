//go:build linux

package hostlock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Acquire takes the production host lock at Path.
func Acquire() (*Lock, error) {
	return AcquireAt(Path, unix.Flock)
}

// AcquireAt takes a non-blocking exclusive lock at path. flockFn is injected
// so tests can simulate unsupported filesystems. The lock file is opened
// without following a symbolic link: the state directory must not be
// replaceable through the lock path.
func AcquireAt(path string, flockFn func(int, int) error) (*Lock, error) {
	if err := ensureStateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open host lock %s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	if err := flockFn(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		switch {
		case errors.Is(err, unix.EWOULDBLOCK), errors.Is(err, unix.EAGAIN):
			return nil, ErrConflict
		case errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOSYS):
			return nil, ErrUnsupported
		default:
			return nil, fmt.Errorf("lock host lock %s: %w", path, err)
		}
	}
	return &Lock{file: file}, nil
}

// Release unlocks the file and closes the descriptor. It never unlinks the
// lock file: a later process must be able to lock the same inode.
func (l *Lock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	var unlockErr error
	if fd := int(l.file.Fd()); fd >= 0 {
		if err := unix.Flock(fd, unix.LOCK_UN); err != nil {
			unlockErr = fmt.Errorf("unlock host lock: %w", err)
		}
	}
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(unlockErr, closeErr)
}

// ensureStateDir creates the state directory and tightens an existing one to
// the mode the design requires: an already-present directory (for example a
// hostPath mount) may arrive with looser permissions.
func ensureStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create host state directory %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("secure host state directory %s: %w", dir, err)
	}
	return nil
}
