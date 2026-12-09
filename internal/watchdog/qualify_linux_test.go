//go:build linux

package watchdog

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"
)

const (
	testWatchdogPath = "/dev/watchdog"
	testSysfsRoot    = "class/watchdog"
)

type fakeQualifyDeps struct {
	qualifyDeps
	major, minor uint32
	char         bool
	statErr      error
	options      uint32
	timeout      int
	infoErr      error
	timeoutErr   error
	opened       bool
	closed       bool
	setOption    int
	setOptionErr error
	keepalives   int
	keepaliveErr error
	pinged       chan struct{}
	writes       [][]byte
	writeErr     error
}

func newFakeQualifyDeps(t *testing.T) *fakeQualifyDeps {
	t.Helper()
	f := &fakeQualifyDeps{
		major: 10, minor: 130, char: true,
		options: unix.WDIOF_KEEPALIVEPING | unix.WDIOF_MAGICCLOSE,
		timeout: 30,
	}
	f.qualifyDeps = qualifyDeps{
		statDevice: func(string) (uint32, uint32, bool, error) {
			return f.major, f.minor, f.char, f.statErr
		},
		readFile: os.ReadFile,
		glob:     filepath.Glob,
		open: func(string) (int, error) {
			f.opened = true
			return 7, nil
		},
		close: func(int) error {
			f.closed = true
			return nil
		},
		info: func(int) (*unix.WatchdogInfo, error) {
			if f.infoErr != nil {
				return nil, f.infoErr
			}
			info := &unix.WatchdogInfo{Options: f.options}
			copy(info.Identity[:], "fake-watchdog")
			return info, nil
		},
		timeout: func(int) (int, error) {
			return f.timeout, f.timeoutErr
		},
		setOptions: func(_ int, option int) error {
			f.setOption = option
			return f.setOptionErr
		},
		keepalive: func(int) error {
			f.keepalives++
			if f.pinged != nil {
				select {
				case f.pinged <- struct{}{}:
				default:
				}
			}
			return f.keepaliveErr
		},
		write: func(_ int, data []byte) (int, error) {
			f.writes = append(f.writes, append([]byte(nil), data...))
			return len(data), f.writeErr
		},
	}
	return f
}

// makeSysfs mirrors the attributes mainline kernels actually expose under
// /sys/class/watchdog/watchdogN: dev, identity, nowayout, state, status,
// timeout and friends. There is no magic_close, disable_card or process_exit
// attribute, so none are created here.
func makeSysfs(t *testing.T, root, dev string) string {
	t.Helper()
	dir := filepath.Join(root, "class", "watchdog", "wdt0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"dev":      dev,
		"identity": "fake-watchdog",
		"nowayout": "0",
		"state":    "inactive",
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestQualifyValidWatchdogRetainsDescriptor(t *testing.T) {
	root := t.TempDir()
	makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	q, err := qualifyWith(deps.qualifyDeps, testWatchdogPath, filepath.Join(root, testSysfsRoot), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if q.Major != 10 || q.Minor != 130 || q.Timeout != 30*time.Second ||
		q.Identity != "fake-watchdog" || !q.MagicClose || q.Nowayout {
		t.Fatalf("qualification = %+v", q)
	}
	if !deps.opened || deps.closed {
		t.Fatalf("qualification opened=%t closed=%t, want an owned descriptor", deps.opened, deps.closed)
	}
	if q.fd != 7 {
		t.Fatalf("qualification fd = %d, want 7", q.fd)
	}
	wd, err := NewFromQualification(q, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if wd.fd != 7 || q.fd != -1 {
		t.Fatalf("watchdog fd=%d qualification fd=%d, want transfer", wd.fd, q.fd)
	}
	if wd.sysfsPath != q.SysfsPath || wd.nowayout {
		t.Fatalf("watchdog sysfsPath=%q nowayout=%t, want the qualification evidence", wd.sysfsPath, wd.nowayout)
	}
}

func TestQualifyLegacyWatchdogAlias(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "247:0")
	if err := os.Rename(dir, filepath.Join(root, "class", "watchdog", "watchdog0")); err != nil {
		t.Fatal(err)
	}
	deps := newFakeQualifyDeps(t)
	q, err := qualifyWith(deps.qualifyDeps, testWatchdogPath, filepath.Join(root, testSysfsRoot), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(q.SysfsPath, "watchdog0") {
		t.Fatalf("legacy alias sysfs path = %s", q.SysfsPath)
	}
}

func TestQualifyRejectsBeforeOpening(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeQualifyDeps, string)
	}{
		{"not a character device", func(d *fakeQualifyDeps, _ string) { d.char = false }},
		{"no sysfs match", func(d *fakeQualifyDeps, _ string) { d.minor = 131 }},
		{"stat failure", func(d *fakeQualifyDeps, _ string) { d.statErr = errors.New("missing") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := makeSysfs(t, root, "10:130")
			deps := newFakeQualifyDeps(t)
			tc.setup(deps, dir)
			_, err := qualifyWith(deps.qualifyDeps, testWatchdogPath, filepath.Join(root, testSysfsRoot), logr.Discard())
			if !errors.Is(err, ErrWatchdogDeviceInvalid) {
				t.Fatalf("error = %v, want ErrWatchdogDeviceInvalid", err)
			}
			if deps.opened {
				t.Fatal("an invalid device was opened")
			}
		})
	}
}

func TestQualifyDisarmsAfterOpenFailure(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeQualifyDeps)
	}{
		{"zero timeout", func(d *fakeQualifyDeps) { d.timeout = 0 }},
		{"support failure", func(d *fakeQualifyDeps) { d.infoErr = errors.New("no support") }},
		{"timeout failure", func(d *fakeQualifyDeps) { d.timeoutErr = errors.New("no timeout") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			makeSysfs(t, root, "10:130")
			deps := newFakeQualifyDeps(t)
			tc.setup(deps)
			_, err := qualifyWith(deps.qualifyDeps, testWatchdogPath, filepath.Join(root, testSysfsRoot), logr.Discard())
			if !errors.Is(err, ErrWatchdogDeviceInvalid) {
				t.Fatalf("error = %v, want ErrWatchdogDeviceInvalid", err)
			}
			if !deps.opened || !deps.closed {
				t.Fatalf("opened=%t closed=%t, want explicit cleanup", deps.opened, deps.closed)
			}
			if deps.setOption != unix.WDIOS_DISABLECARD {
				t.Fatalf("set option = %#x, want WDIOS_DISABLECARD", deps.setOption)
			}
		})
	}
}

// The WDIOF_KEEPALIVEPING bit only reports ping status availability; the
// write-based keepalive is contractual for watchdog-core devices, so a
// missing bit must not refuse coverage.
func TestQualifyAcceptsWatchdogWithoutKeepalivePingBit(t *testing.T) {
	root := t.TempDir()
	makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	deps.options = unix.WDIOF_MAGICCLOSE
	q, err := qualifyWith(deps.qualifyDeps, testWatchdogPath, filepath.Join(root, testSysfsRoot), logr.Discard())
	if err != nil {
		t.Fatalf("qualification failed without WDIOF_KEEPALIVEPING: %v", err)
	}
	if q.Timeout != 30*time.Second {
		t.Fatalf("timeout = %s", q.Timeout)
	}
}

// Opening a watchdog can start its timer: the device must be pinged
// immediately after open, before the qualification ioctls run.
func TestQualifyPingsImmediatelyAfterOpen(t *testing.T) {
	root := t.TempDir()
	makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	deps.pinged = make(chan struct{}, 1)
	if _, err := qualifyWith(deps.qualifyDeps, testWatchdogPath,
		filepath.Join(root, testSysfsRoot), logr.Discard()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deps.pinged:
	default:
		t.Fatal("qualification did not ping the watchdog immediately after open")
	}
}

// A failed immediate ping is not fatal: the regular qualification checks
// still gate the device.
func TestQualifyContinuesWhenImmediatePingFails(t *testing.T) {
	root := t.TempDir()
	makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	deps.keepaliveErr = errors.New("ioctl unsupported")
	deps.writeErr = errors.New("write failed")
	if _, err := qualifyWith(deps.qualifyDeps, testWatchdogPath,
		filepath.Join(root, testSysfsRoot), logr.Discard()); err != nil {
		t.Fatalf("qualification failed on a soft immediate-ping error: %v", err)
	}
}

func TestDisarmVerified(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)

	wd := &Watchdog{fd: 7, path: testWatchdogPath, isOpen: true, sysfsPath: dir}
	if err := disarmWatchdogWith(deps.qualifyDeps, wd); err != nil {
		t.Fatalf("verified disarm: %v", err)
	}
	if deps.setOption != unix.WDIOS_DISABLECARD {
		t.Fatalf("set option = %#x, want WDIOS_DISABLECARD", deps.setOption)
	}
	if !deps.closed || wd.isOpen || wd.fd != -1 {
		t.Fatalf("closed=%t isOpen=%t fd=%d, want a closed watchdog", deps.closed, wd.isOpen, wd.fd)
	}
	// The magic-close character must be written before the close: for a
	// magic-close driver the close after 'V' commits the stop.
	if len(deps.writes) != 1 || deps.writes[0][0] != magicCloseChar {
		t.Fatalf("writes = %q, want one magic-close character", deps.writes)
	}

	// A close alone is not a disarm: an active state must fail the check
	// through both mechanisms.
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wd = &Watchdog{fd: 7, path: testWatchdogPath, isOpen: true, sysfsPath: dir}
	if err := disarmWatchdogWith(deps.qualifyDeps, wd); err == nil || !errors.Is(err, ErrWatchdogNotDisarmable) {
		t.Fatalf("active state error = %v, want ErrWatchdogNotDisarmable", err)
	}

	// A driver that cannot be stopped through the ioctl can still be
	// disarmed through the magic-close commit: 'V' + close + state check.
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("inactive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	deps = newFakeQualifyDeps(t)
	deps.setOptionErr = errors.New("WDIOS_DISABLECARD unsupported")
	wd = &Watchdog{fd: 7, path: testWatchdogPath, isOpen: true, sysfsPath: dir}
	if err := disarmWatchdogWith(deps.qualifyDeps, wd); err != nil {
		t.Fatalf("magic-close disarm: %v", err)
	}
	if !deps.closed {
		t.Fatal("magic-close disarm did not close the descriptor")
	}

	// Nowayout devices are never disarmed.
	deps = newFakeQualifyDeps(t)
	wd = &Watchdog{fd: 7, path: testWatchdogPath, isOpen: true, sysfsPath: dir, nowayout: true}
	if err := disarmWatchdogWith(deps.qualifyDeps, wd); !errors.Is(err, ErrWatchdogNotDisarmable) {
		t.Fatalf("nowayout disarm error = %v, want ErrWatchdogNotDisarmable", err)
	}
	if deps.setOption != 0 {
		t.Fatalf("nowayout device was touched through the ioctl: %#x", deps.setOption)
	}

	// A closed watchdog cannot be disarmed, and the disarm never reopens the
	// device: opening a watchdog can start its timer.
	wd = &Watchdog{fd: -1, path: testWatchdogPath, isOpen: false, sysfsPath: dir}
	if err := disarmWatchdogWith(deps.qualifyDeps, wd); !errors.Is(err, ErrWatchdogDeviceInvalid) {
		t.Fatalf("closed watchdog error = %v, want ErrWatchdogDeviceInvalid", err)
	}
	if deps.opened {
		t.Fatal("disarm reopened the watchdog device")
	}
}

func TestDiscardDisarmsAnUnusedQualification(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	q := &Qualification{Path: testWatchdogPath, SysfsPath: dir, fd: 7}
	discardWith(deps.qualifyDeps, q, logr.Discard())
	if deps.setOption != unix.WDIOS_DISABLECARD || !deps.closed || q.fd != -1 {
		t.Fatalf("discard setOption=%#x closed=%t fd=%d", deps.setOption, deps.closed, q.fd)
	}
}

// When the device cannot be disarmed, the emergency feeder owns the
// descriptor: the qualification must not keep an fd a later Disarm or
// NewFromQualification could close or steal under the feeder.
func TestDiscardTransfersDescriptorToEmergencyFeed(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	deps.pinged = make(chan struct{}, 1)
	q := &Qualification{Path: testWatchdogPath, SysfsPath: dir, fd: 7, Nowayout: true, Timeout: time.Second}
	discardWith(deps.qualifyDeps, q, logr.Discard())
	if q.fd != -1 {
		t.Fatalf("qualification fd = %d after discard, want -1 (feeder owns it)", q.fd)
	}
	if deps.closed {
		t.Fatal("the emergency-feed descriptor was closed")
	}
	select {
	case <-deps.pinged:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("emergency feed did not ping immediately")
	}
}

func TestEmergencyPingFallsBackToWrite(t *testing.T) {
	deps := newFakeQualifyDeps(t)
	if err := emergencyPing(deps.qualifyDeps, 7); err != nil || deps.writeCalled() {
		t.Fatalf("ioctl keepalive: err=%v write=%t", err, deps.writeCalled())
	}
	deps.keepaliveErr = errors.New("ioctl unsupported")
	if err := emergencyPing(deps.qualifyDeps, 7); err != nil || !deps.writeCalled() {
		t.Fatalf("write fallback: err=%v write=%t", err, deps.writeCalled())
	}
	// The write must use a non-'V' byte: the watchdog core scans written
	// data for the magic-close character.
	if len(deps.writes) != 1 || deps.writes[0][0] != keepaliveChar {
		t.Fatalf("fallback write = %q, want %q", deps.writes, string(keepaliveChar))
	}
	deps.writeErr = errors.New("write failed")
	if err := emergencyPing(deps.qualifyDeps, 7); err == nil {
		t.Fatal("emergency ping succeeded when both feed methods failed")
	}
}

func (f *fakeQualifyDeps) writeCalled() bool { return len(f.writes) > 0 }

func TestDisableAndVerifyRejectsActiveState(t *testing.T) {
	root := t.TempDir()
	dir := makeSysfs(t, root, "10:130")
	deps := newFakeQualifyDeps(t)
	if err := disableAndVerify(deps.qualifyDeps, 7, dir); err != nil {
		t.Fatalf("inactive state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := disableAndVerify(deps.qualifyDeps, 7, dir); err == nil || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("active state error = %v", err)
	}
}

func TestEmergencyInterval(t *testing.T) {
	tests := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{timeout: 0, want: 250 * time.Millisecond},
		{timeout: 100 * time.Millisecond, want: 100 * time.Millisecond},
		{timeout: time.Second, want: 500 * time.Millisecond},
		{timeout: 2 * time.Second, want: time.Second},
		{timeout: 60 * time.Second, want: time.Second},
	}
	for _, tt := range tests {
		if got := emergencyInterval(tt.timeout); got != tt.want {
			t.Fatalf("emergencyInterval(%s) = %s, want %s", tt.timeout, got, tt.want)
		}
	}
}

func TestEmergencyFeedPingsImmediatelyAndReportsFailures(t *testing.T) {
	deps := newFakeQualifyDeps(t)
	deps.keepaliveErr = errors.New("keepalive unsupported")
	deps.writeErr = errors.New("write failed")
	deps.pinged = make(chan struct{}, 1)
	reported := make(chan error, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		emergencyFeed(deps.qualifyDeps, 7, time.Second, func(err error) {
			select {
			case reported <- err:
			default:
			}
		}, stop)
		close(done)
	}()
	select {
	case <-deps.pinged:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("emergency feed did not ping immediately")
	}
	select {
	case err := <-reported:
		if err == nil {
			t.Fatal("reported a nil emergency feed error")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("emergency feed did not report the ping failure")
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("emergency feed did not stop")
	}
}
