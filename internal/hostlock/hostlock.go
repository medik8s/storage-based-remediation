// Package hostlock serializes control of the local host watchdog and journal.
//
// Exactly one process may control the watchdog and write the journal. The
// lock is a non-blocking exclusive flock on a file that is separate from the
// atomically replaced journal and is never removed while a process may hold
// it.
package hostlock

import (
	"errors"
	"os"
)

const (
	// StateRoot is the node-local state directory shared with the journal.
	StateRoot = "/var/lib/medik8s/state"
	// Path is the host lock file. It is deliberately not the journal path.
	Path = StateRoot + "/sbr-executor.lock"
)

var (
	// ErrConflict means another process holds the host lock.
	ErrConflict = errors.New("host lock is held by another process")
	// ErrUnsupported means the filesystem does not support advisory locks.
	ErrUnsupported = errors.New("host lock is not supported by the filesystem")
)

// Lock is a held host lock. Release unlocks and closes the descriptor but
// never removes the lock file.
type Lock struct {
	file *os.File
}
