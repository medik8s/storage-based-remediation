/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package probe

// Implements the docs/testplan.md section 3 rows that probe.go can satisfy on
// its own, one test per plan row. Rows skipped because probe.go has no such
// behaviour: 3.1 short/partial read-write; 3.1 ioTimeout changed in config;
// 3.3 probe pending / skipped evaluation; 3.5 ProbeNotProvisioned,
// ProbeNotAttached and BackendUnqualified, which the caller sets, and the
// provisioning/attachment delay row.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockdevice"
)

// Plan 3.3 defaults: P = GetSBRUpdateInterval() = 5s, M = maxConsecutiveFailures = 7.
const (
	testInterval  = 5 * time.Second
	testThreshold = 7
)

var (
	baseTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// testWriter is the opaque writer identity the agent hands to New.
	testWriter = []byte("node-a")
)

// fakeDevice is the plan's fake block device (section 3): it can succeed, fail
// immediately at a step, delay each step, block a write until released
// (simulating hung kernel I/O), or corrupt the read-back data.
type fakeDevice struct {
	mu sync.Mutex

	storage []byte

	writeErr error
	syncErr  error
	readErr  error

	gate    chan struct{} // if non-nil, WriteAt blocks until it is closed
	corrupt bool
	delay   time.Duration

	// attempts and attemptDelay make WriteAt retry internally: it makes
	// attempts tries, each taking attemptDelay, before it returns.
	attempts     int
	attemptDelay time.Duration

	writeCalls   int
	readCalls    int
	writeOffsets []int64
	readOffsets  []int64
	lastWrite    []byte
}

func (d *fakeDevice) WriteAt(p []byte, off int64) (int, error) {
	if d.gate != nil {
		<-d.gate
	}
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	for range d.attempts {
		time.Sleep(d.attemptDelay)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writeCalls++
	d.writeOffsets = append(d.writeOffsets, off)
	d.lastWrite = append([]byte(nil), p...)
	if d.writeErr != nil {
		return 0, d.writeErr
	}
	if end := int(off) + len(p); end > len(d.storage) {
		grown := make([]byte, end)
		copy(grown, d.storage)
		d.storage = grown
	}
	copy(d.storage[off:], p)
	return len(p), nil
}

func (d *fakeDevice) ReadAt(p []byte, off int64) (int, error) {
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readCalls++
	d.readOffsets = append(d.readOffsets, off)
	if d.readErr != nil {
		return 0, d.readErr
	}
	n := copy(p, d.storage[off:])
	if d.corrupt && len(p) > 0 {
		p[0] ^= 0xFF
	}
	return n, nil
}

func (d *fakeDevice) Sync() error {
	if d.delay > 0 {
		time.Sleep(d.delay)
	}
	return d.syncErr
}

func (d *fakeDevice) setWriteErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writeErr = err
}

func (d *fakeDevice) setReadErr(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.readErr = err
}

// fakeClock is the plan's injectable monotonic-within-boot clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func runFail(p *Prober) { _ = p.Run(context.Background()) }

// writtenSequences returns the submitted and completed sequences carried by
// the last heartbeat the device received.
func writtenSequences(t *testing.T, d *fakeDevice) (submitted, completed uint64) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.lastWrite) < 16 {
		t.Fatalf("last write is %d bytes, too short to carry the sequences", len(d.lastWrite))
	}
	return binary.LittleEndian.Uint64(d.lastWrite[0:8]), binary.LittleEndian.Uint64(d.lastWrite[8:16])
}

func waitBusy(t *testing.T, p *Prober) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.busy.Load() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("prober never became busy")
}

func waitNotBusy(t *testing.T, p *Prober) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !p.busy.Load() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("prober still busy after 2s")
}

// --- 3.1 Bounded I/O -------------------------------------------------------

// "Probe succeeds well inside the deadline" -> one success. Completed sequence
// advances by one.
func TestProbeSucceedsWithinDeadline(t *testing.T) {
	p := New(&fakeDevice{}, testWriter, testInterval, testThreshold)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := p.Run(ctx); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
	if p.completed != 1 {
		t.Errorf("completed = %d, want 1", p.completed)
	}
}

// "Write, flush, read, verify each take part of the budget, total under
// ioTimeout" -> success, no failure counted.
func TestProbeSucceedsWhenStepsConsumePartOfBudget(t *testing.T) {
	p := New(&fakeDevice{delay: 2 * time.Millisecond}, testWriter, testInterval, testThreshold)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := p.Run(ctx); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
}

// "Total of all steps and retries exceeds ioTimeout" -> one failure at the
// deadline. Retries must not extend the budget: the device retries internally
// for far longer than the deadline, and Run must still return at the deadline.
func TestProbeFailsAtDeadlineAndRetriesDoNotExtendBudget(t *testing.T) {
	const ioTimeout = 50 * time.Millisecond
	dev := &fakeDevice{attempts: 5, attemptDelay: 40 * time.Millisecond} // 200ms of retries
	p := New(dev, testWriter, testInterval, testThreshold)
	ctx, cancel := context.WithTimeout(context.Background(), ioTimeout)
	defer cancel()

	start := time.Now()
	err := p.Run(ctx)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
	}
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
	if elapsed >= 200*time.Millisecond {
		t.Errorf("Run returned after %v, want it bounded by the %v deadline", elapsed, ioTimeout)
	}

	waitNotBusy(t, p)
}

// "Immediate I/O error" -> one failure at the moment of the error, not at the
// deadline (the context has no deadline).
func TestProbeFailsImmediatelyOnIOError(t *testing.T) {
	ioErr := errors.New("io error")
	for _, tc := range []struct {
		step string
		dev  *fakeDevice
	}{
		{"write", &fakeDevice{writeErr: ioErr}},
		{"flush", &fakeDevice{syncErr: ioErr}},
		{"read", &fakeDevice{readErr: ioErr}},
	} {
		t.Run(tc.step, func(t *testing.T) {
			p := New(tc.dev, testWriter, testInterval, testThreshold)

			if err := p.Run(context.Background()); !errors.Is(err, ioErr) {
				t.Fatalf("Run error = %v, want %v", err, ioErr)
			}
			if got := p.Failures(); got != 1 {
				t.Errorf("Failures() = %d, want 1", got)
			}
		})
	}
}

// "Verify mismatch (data read back differs)" -> failure, reason ProbeIOFailed.
// Completed sequence must not advance.
func TestProbeFailsOnVerifyMismatch(t *testing.T) {
	p := New(&fakeDevice{corrupt: true}, testWriter, testInterval, testThreshold)

	if err := p.Run(context.Background()); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Run error = %v, want ErrMismatch", err)
	}
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
	if got := p.Reason(); got != ReasonProbeIOFailed {
		t.Errorf("Reason() = %q, want %q", got, ReasonProbeIOFailed)
	}
	if p.completed != 0 {
		t.Errorf("completed = %d, want 0", p.completed)
	}
}

// --- 3.2 One outstanding operation per device ------------------------------

// "Scheduled probe time arrives while the previous probe is still running" ->
// no second probe is started.
func TestNoSecondProbeWhilePreviousRunning(t *testing.T) {
	dev := &fakeDevice{gate: make(chan struct{})}
	p := New(dev, testWriter, testInterval, testThreshold)

	errCh := make(chan error, 1)
	go func() { errCh <- p.Run(context.Background()) }()
	waitBusy(t, p)

	if err := p.Run(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Run error = %v, want ErrBusy", err)
	}

	close(dev.gate)
	<-errCh
	waitNotBusy(t, p)
}

// "Device I/O blocks past the deadline" -> exactly one outstanding operation
// stays in flight; the next operation starts only after the blocked one ends.
func TestBlockedDeviceKeepsOneOutstandingOp(t *testing.T) {
	dev := &fakeDevice{gate: make(chan struct{})}
	p := New(dev, testWriter, testInterval, testThreshold)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := p.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Run error = %v, want context.DeadlineExceeded", err)
	}
	if !p.busy.Load() {
		t.Fatal("blocked operation is not outstanding after the deadline")
	}
	if err := p.Run(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Run error = %v, want ErrBusy", err)
	}

	close(dev.gate)
	waitNotBusy(t, p)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run after the blocked op ended error = %v, want nil", err)
	}
}

// "Blocked probe finally returns success, long after its deadline" -> the late
// result is ignored for recovery; health is restored only by a probe that
// started later.
func TestLateSuccessIgnoredForRecovery(t *testing.T) {
	dev := &fakeDevice{gate: make(chan struct{})}
	p := New(dev, testWriter, testInterval, testThreshold)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := p.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Run error = %v, want context.DeadlineExceeded", err)
	}

	close(dev.gate) // the blocked probe now completes successfully, too late
	waitNotBusy(t, p)
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() after late success = %d, want 1 (late result ignored)", got)
	}
	if p.completed != 0 {
		t.Errorf("completed = %d, want 0 (late result must not advance it)", p.completed)
	}

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("later Run error = %v, want nil", err)
	}
	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() after a later successful probe = %d, want 0", got)
	}
}

// "Late result arrives after a newer failure was recorded" -> the newer failure
// wins; the late result cannot overwrite it.
func TestLateSuccessDoesNotOverwriteNewerFailure(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	dev := &fakeDevice{gate: make(chan struct{})}
	p := New(dev, testWriter, testInterval, testThreshold)
	p.now = clk.now
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if err := p.Run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Run error = %v, want context.DeadlineExceeded", err)
	}

	clk.advance(testInterval)
	if err := p.Run(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second Run error = %v, want ErrBusy", err)
	}

	close(dev.gate) // late success from the first, blocked probe
	waitNotBusy(t, p)
	if got := p.Failures(); got != 2 {
		t.Errorf("Failures() = %d, want 2 (newer failure wins over the late result)", got)
	}
}

// --- 3.3 Storage grace (failure counting) ----------------------------------

// "First failure (error or deadline)" -> count = 1.
func TestFirstFailureCountsOne(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p)
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
}

// "Continuous failure" -> count rises by at most 1 per interval.
func TestContinuousFailureAtMostOncePerInterval(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p) // -> 1
	runFail(p) // same instant -> still 1
	if got := p.Failures(); got != 1 {
		t.Fatalf("Failures() within the interval = %d, want 1", got)
	}

	clk.advance(testInterval)
	runFail(p) // one interval later -> 2
	if got := p.Failures(); got != 2 {
		t.Fatalf("Failures() after one interval = %d, want 2", got)
	}
}

// "Several probes fail between two evaluations" -> count unchanged; next
// evaluation time unchanged.
func TestSeveralFailuresWithinOneIntervalUnchanged(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p) // -> 1
	nextEvaluation := p.lastIncremented

	runFail(p)
	runFail(p)
	runFail(p)
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
	if !p.lastIncremented.Equal(nextEvaluation) {
		t.Errorf("next evaluation time moved to %v, want it unchanged at %v",
			p.lastIncremented, nextEvaluation)
	}
}

// "Count reaches M" -> storage declared unhealthy.
func TestCountReachesThresholdDeclaresUnhealthy(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p) // -> 1
	for range testThreshold - 1 {
		clk.advance(testInterval)
		runFail(p)
	}
	if !p.Unhealthy() {
		t.Errorf("Unhealthy() = false, want true")
	}
	if got := p.Failures(); got != testThreshold {
		t.Errorf("Failures() = %d, want %d", got, testThreshold)
	}
}

// "Only time elapsed, no new probe result" -> count kept.
func TestOnlyTimeElapsedKeepsCount(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p) // -> 1
	clk.advance(10 * testInterval)
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
}

// "Timely success arriving at the same instant as a failed-state evaluation"
// -> success is processed first: the count resets to 0 and the evaluation adds
// nothing. The clock does not advance, so the success and the evaluation that
// is due fall on the same instant. In probe.go an evaluation happens only on a
// probe result, so the evaluation at that instant is this success.
func TestTimelySuccessAtSameInstantAsEvaluation(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	dev := &fakeDevice{writeErr: errors.New("io")}
	p := New(dev, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p)
	clk.advance(testInterval)
	runFail(p) // a failed state is established and an evaluation is due now

	dev.setWriteErr(nil)
	if err := p.Run(context.Background()); err != nil { // same instant, no advance
		t.Fatalf("Run error = %v, want nil", err)
	}
	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() = %d, want 0 (the success is processed first)", got)
	}
	if p.Unhealthy() {
		t.Error("Unhealthy() = true, want false")
	}
}

// "Success after storage was declared unhealthy" -> failed state cleared, count 0.
func TestSuccessAfterUnhealthyClearsState(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	dev := &fakeDevice{writeErr: errors.New("io")}
	p := New(dev, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p)
	for range testThreshold - 1 {
		clk.advance(testInterval)
		runFail(p)
	}
	dev.setWriteErr(nil)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}
	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
	if p.Unhealthy() {
		t.Errorf("Unhealthy() = true, want false")
	}
}

// "Clock moved backwards / wall-clock jump" -> intervals unaffected.
func TestClockMovedBackwardIntervalsUnaffected(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p) // -> 1
	clk.advance(-time.Hour)
	runFail(p)
	if got := p.Failures(); got != 1 {
		t.Errorf("Failures() = %d, want 1", got)
	}
}

// Timing example: with I = 15s, P = 5s and M = 7, and a probe that blocks,
// storage is unhealthy no earlier than about 15s + 6 x 5s = 45s after that
// probe started.
func TestUnhealthyNoEarlierThanFortyFiveSeconds(t *testing.T) {
	const ioTimeout = 15 * time.Second
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	// The blocked probe counts its first failure at its deadline.
	probeStart := clk.now()
	clk.advance(ioTimeout)
	runFail(p)

	for range testThreshold - 1 {
		if p.Unhealthy() {
			t.Fatalf("storage declared unhealthy after %v, want no earlier than 45s",
				clk.now().Sub(probeStart))
		}
		clk.advance(testInterval)
		runFail(p)
	}

	if !p.Unhealthy() {
		t.Fatal("Unhealthy() = false, want true once the threshold is reached")
	}
	if elapsed := clk.now().Sub(probeStart); elapsed != 45*time.Second {
		t.Errorf("storage declared unhealthy after %v, want 45s", elapsed)
	}
}

// --- 3.4 Sequence and heartbeat content ------------------------------------

// "Successful probe N" -> completed sequence advances once, and is published in
// the write of probe N+1.
func TestCompletedSequencePublishedInNextWrite(t *testing.T) {
	dev := &fakeDevice{}
	p := New(dev, testWriter, testInterval, testThreshold)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("first Run error = %v, want nil", err)
	}
	submitted, completed := writtenSequences(t, dev)
	if submitted != 1 || completed != 0 {
		t.Errorf("probe 1 heartbeat submitted=%d completed=%d, want 1 and 0", submitted, completed)
	}
	if p.completed != 1 {
		t.Fatalf("completed = %d after probe 1, want 1", p.completed)
	}

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("second Run error = %v, want nil", err)
	}
	submitted, completed = writtenSequences(t, dev)
	if submitted != 2 || completed != 1 {
		t.Errorf("probe 2 heartbeat submitted=%d completed=%d, want 2 and 1", submitted, completed)
	}
	if p.completed != 2 {
		t.Errorf("completed = %d after probe 2, want 2", p.completed)
	}
}

// "Failed probe" -> submitted sequence may advance; completed must not.
func TestFailedProbeDoesNotAdvanceCompleted(t *testing.T) {
	dev := &fakeDevice{writeErr: errors.New("io")}
	p := New(dev, testWriter, testInterval, testThreshold)

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run error = nil, want an I/O failure")
	}
	if p.submitted != 1 {
		t.Errorf("submitted = %d, want 1", p.submitted)
	}
	if p.completed != 0 {
		t.Errorf("completed = %d, want 0", p.completed)
	}
}

// "Reads fail while writes succeed" -> the heartbeat can still carry the last
// earlier successful completion; the completed sequence stays put.
func TestReadFailuresKeepLastCompletedInHeartbeat(t *testing.T) {
	dev := &fakeDevice{}
	p := New(dev, testWriter, testInterval, testThreshold)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("first Run error = %v, want nil", err)
	}
	dev.setReadErr(errors.New("io"))

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run error = nil, want a read failure")
	}
	submitted, completed := writtenSequences(t, dev)
	if submitted != 2 || completed != 1 {
		t.Errorf("heartbeat submitted=%d completed=%d, want 2 and 1", submitted, completed)
	}
	if p.completed != 1 {
		t.Errorf("completed = %d, want 1", p.completed)
	}
}

// "Process restart" -> counters and timers start fresh; a restart alone never
// counts as healthy storage.
func TestNewProberStartsFresh(t *testing.T) {
	p := New(&fakeDevice{}, testWriter, testInterval, testThreshold)

	if got := p.Failures(); got != 0 {
		t.Errorf("Failures() = %d, want 0", got)
	}
	if p.Unhealthy() {
		t.Errorf("Unhealthy() = true, want false")
	}
	if !p.lastIncremented.IsZero() {
		t.Errorf("lastIncremented = %v, want the zero time", p.lastIncremented)
	}
	// The restart carries no successful probe: nothing has completed, so
	// storage is not healthy on the strength of the restart alone.
	if p.submitted != 0 || p.completed != 0 {
		t.Errorf("submitted=%d completed=%d, want 0 and 0", p.submitted, p.completed)
	}
}

// "Probe content" -> only heartbeat data: the two sequences and the opaque
// writer, and nothing else. No NodeMap, no fence slot, no reboot evidence.
func TestProbeWritesOnlyHeartbeatData(t *testing.T) {
	dev := &fakeDevice{}
	p := New(dev, testWriter, testInterval, testThreshold)

	if err := p.Run(context.Background()); err != nil {
		t.Fatalf("Run error = %v, want nil", err)
	}

	dev.mu.Lock()
	defer dev.mu.Unlock()
	if dev.writeCalls != 1 {
		t.Errorf("writeCalls = %d, want 1", dev.writeCalls)
	}
	if len(dev.writeOffsets) != 1 || dev.writeOffsets[0] != 0 {
		t.Errorf("writeOffsets = %v, want [0]", dev.writeOffsets)
	}
	if len(dev.readOffsets) != 1 || dev.readOffsets[0] != 0 {
		t.Errorf("readOffsets = %v, want [0]", dev.readOffsets)
	}
	if len(dev.lastWrite) != blockdevice.DirectIOAlignment {
		t.Fatalf("heartbeat is %d bytes, want %d", len(dev.lastWrite), blockdevice.DirectIOAlignment)
	}
	if got := dev.lastWrite[16 : 16+len(testWriter)]; !bytes.Equal(got, testWriter) {
		t.Errorf("writer in heartbeat = %q, want %q", got, testWriter)
	}
	rest := dev.lastWrite[16+len(testWriter):]
	if !bytes.Equal(rest, make([]byte, len(rest))) {
		t.Errorf("heartbeat carries %d bytes beyond the sequences and the writer", len(rest))
	}
}

// --- 3.5 The five reasons --------------------------------------------------

// The five reasons are distinguishable.
func TestReasonsAreDistinguishable(t *testing.T) {
	reasons := []Reason{
		ReasonProbeNotProvisioned,
		ReasonProbeNotAttached,
		ReasonProbeIOFailed,
		ReasonStoragePathUnhealthy,
		ReasonBackendUnqualified,
	}
	seen := make(map[Reason]bool, len(reasons))
	for _, r := range reasons {
		if r == "" {
			t.Errorf("reason is empty")
		}
		if seen[r] {
			t.Errorf("reason %q is not distinguishable from an earlier one", r)
		}
		seen[r] = true
	}
}

// "ProbeIOFailed" -> an I/O error produces it.
func TestReasonProbeIOFailed(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p)
	if got := p.Reason(); got != ReasonProbeIOFailed {
		t.Errorf("Reason() = %q, want %q", got, ReasonProbeIOFailed)
	}
}

// "StoragePathUnhealthy" -> the failure count reached the threshold.
func TestReasonStoragePathUnhealthy(t *testing.T) {
	clk := &fakeClock{t: baseTime}
	p := New(&fakeDevice{writeErr: errors.New("io")}, testWriter, testInterval, testThreshold)
	p.now = clk.now

	runFail(p)
	for range testThreshold - 1 {
		clk.advance(testInterval)
		runFail(p)
	}
	if got := p.Reason(); got != ReasonStoragePathUnhealthy {
		t.Errorf("Reason() = %q, want %q", got, ReasonStoragePathUnhealthy)
	}
}
