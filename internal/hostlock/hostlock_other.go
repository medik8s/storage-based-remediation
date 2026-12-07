//go:build !linux

package hostlock

// Acquire takes the production host lock at Path. The flock-based lock is
// Linux-only; other platforms report the lock as unsupported so the agent
// degrades to its peer controller without local watchdog or journal writes.
func Acquire() (*Lock, error) {
	return nil, ErrUnsupported
}

// AcquireAt is the testable entry point of Acquire; unsupported off Linux.
func AcquireAt(path string, flockFn func(int, int) error) (*Lock, error) {
	return nil, ErrUnsupported
}

// Release is a no-op off Linux; no lock can be held.
func (l *Lock) Release() error {
	return nil
}
