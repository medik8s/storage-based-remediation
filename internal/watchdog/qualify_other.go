//go:build !linux

package watchdog

import (
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
)

var (
	// ErrWatchdogDeviceInvalid means the path is not a qualified watchdog.
	ErrWatchdogDeviceInvalid = errors.New("watchdog qualification requires Linux")
	// ErrWatchdogNotDisarmable means the device could not be stopped and
	// verified; it may still be armed.
	ErrWatchdogNotDisarmable = errors.New("watchdog cannot be disarmed")
)

type Qualification struct {
	Path       string
	Major      uint32
	Minor      uint32
	SysfsPath  string
	Identity   string
	Timeout    time.Duration
	Options    uint32
	Nowayout   bool
	MagicClose bool
}

func Qualify(string) (*Qualification, error) {
	return nil, ErrWatchdogDeviceInvalid
}

func QualifyWithLogger(string, logr.Logger) (*Qualification, error) {
	return nil, ErrWatchdogDeviceInvalid
}

func NewFromQualification(*Qualification, logr.Logger) (*Watchdog, error) {
	return nil, ErrWatchdogDeviceInvalid
}

func (*Qualification) Discard() {}

func (*Qualification) DiscardWithLogger(logr.Logger) {}

// DisarmVerified is the verified disarm required by AGT-02; it needs the
// Linux watchdog ioctls and sysfs state.
func (*Watchdog) DisarmVerified() error {
	return fmt.Errorf("%w: verified disarm requires Linux", ErrWatchdogNotDisarmable)
}
