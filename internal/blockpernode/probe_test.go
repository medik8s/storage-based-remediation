package blockpernode

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type fakeProbeDevice struct {
	mu           sync.Mutex
	frame        sbdprotocol.PerNodeHeartbeat
	writeErr     error
	readErr      error
	block        chan struct{}
	blockLater   chan struct{}
	laterStarted chan struct{}
	once         sync.Once
	laterOnce    sync.Once
	firstWrite   bool
	writes       atomic.Int32
	reads        atomic.Int32
}

func (d *fakeProbeDevice) WriteFrame(h sbdprotocol.PerNodeHeartbeat) error {
	d.writes.Add(1)
	d.mu.Lock()
	first := !d.firstWrite
	d.firstWrite = true
	later := d.blockLater
	d.mu.Unlock()
	if first {
		if d.block != nil {
			<-d.block
		}
	} else {
		if d.laterStarted != nil {
			d.laterOnce.Do(func() { close(d.laterStarted) })
		}
		if later != nil {
			<-later
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.writeErr != nil {
		return d.writeErr
	}
	d.frame = h
	return nil
}

func (d *fakeProbeDevice) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	d.reads.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.readErr != nil {
		return sbdprotocol.PerNodeHeartbeat{}, d.readErr
	}
	return d.frame, nil
}

func (d *fakeProbeDevice) Close() error { return nil }

func (d *fakeProbeDevice) release() {
	if d.block != nil {
		d.once.Do(func() { close(d.block) })
	}
}

func (d *fakeProbeDevice) releaseLater() {
	if d.blockLater != nil {
		close(d.blockLater)
	}
}

func testProducer() sbdprotocol.Producer {
	return sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
}

func TestProbeAttemptAdvancesCompletedSequence(t *testing.T) {
	device := &fakeProbeDevice{}
	p, err := NewProbe(device, time.Second, time.Second, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	first, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	if first.Sequence != 1 || first.CompletedSequence != 0 {
		t.Fatalf("first frame = %+v", first)
	}
	if status := p.Status(); status.Submitted != 1 || status.Sequence != 0 || status.Completed != 0 {
		t.Fatalf("first attempt status = %+v, want submitted 1 and no completion", status)
	}
	p.recordSuccess(first)
	if status := p.Status(); status.Submitted != 1 || status.Sequence != 1 || status.Completed != 1 {
		t.Fatalf("first success status = %+v, want submitted/sequence/completed 1", status)
	}
	second, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	if second.Sequence != 2 || second.CompletedSequence != 1 {
		t.Fatalf("second frame = %+v, want sequence 2 and completed 1", second)
	}
	if status := p.Status(); status.Submitted != 2 || status.Sequence != 1 || status.Completed != 1 {
		t.Fatalf("second attempt status = %+v, want submitted 2", status)
	}
	if second.Timestamp < first.Timestamp {
		t.Fatalf("probe timestamp moved backwards: %d -> %d", first.Timestamp, second.Timestamp)
	}
}

func TestProbeSubmittedAdvancesOnFailedWrite(t *testing.T) {
	device := &fakeProbeDevice{writeErr: fmt.Errorf("write failed")}
	p, err := NewProbe(device, time.Second, time.Second, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.attempt(); err == nil {
		t.Fatal("expected write failure")
	}
	status := p.Status()
	if status.Submitted != 1 || status.Sequence != 0 || status.Completed != 0 {
		t.Fatalf("failed write status = %+v, want submitted 1 and no completion", status)
	}
	// A retry reuses the same submission. It must not invent a newer
	// sequence that a watcher never saw.
	if _, err := p.attempt(); err == nil {
		t.Fatal("expected write failure on retry")
	}
	if status := p.Status(); status.Submitted != 1 {
		t.Fatalf("retry advanced the submitted sequence: %+v", status)
	}
}

func TestProbeReadFailureKeepsLastCompleted(t *testing.T) {
	device := &fakeProbeDevice{}
	p, err := NewProbe(device, time.Second, time.Second, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	first, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	p.recordSuccess(first)
	device.readErr = fmt.Errorf("read failed")
	if _, err := p.attempt(); err == nil {
		t.Fatal("expected read failure")
	}
	status := p.Status()
	if status.Submitted != 2 || status.Sequence != 1 || status.Completed != 1 {
		t.Fatalf("failed read status = %+v", status)
	}
	device.readErr = nil
	next, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	if next.Sequence != 2 || next.CompletedSequence != 1 {
		t.Fatalf("next frame = %+v, want sequence 2 and completed 1", next)
	}
}

func TestProbeReadBackMismatchDoesNotAdvance(t *testing.T) {
	device := &fakeProbeDevice{readErr: fmt.Errorf("read failed")}
	p, err := NewProbe(device, time.Second, time.Second, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.attempt(); err == nil {
		t.Fatal("expected read-back failure")
	}
	if status := p.Status(); status.Completed != 0 || status.Sequence != 0 || status.Healthy {
		t.Fatalf("failure advanced state: %+v", status)
	}
}

func TestProbeTimeoutKeepsOneOperationInFlight(t *testing.T) {
	device := &fakeProbeDevice{block: make(chan struct{})}
	p, err := NewProbe(device, 10*time.Millisecond, 5*time.Millisecond, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		device.release()
		<-done
	}()
	deadline := time.Now().Add(time.Second)
	for {
		status := p.Status()
		if status.Failures >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe did not reach failure threshold: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := device.writes.Load(); got != 1 {
		t.Fatalf("blocked probe writes = %d, want one outstanding operation", got)
	}
	if status := p.Status(); status.Healthy || status.Reason != ProbeReasonStorageUnhealthy {
		t.Fatalf("blocked probe status = %+v", status)
	}
}

func TestProbeLateResultCannotRestoreHealth(t *testing.T) {
	device := &fakeProbeDevice{
		block: make(chan struct{}), blockLater: make(chan struct{}), laterStarted: make(chan struct{}),
	}
	p, err := NewProbe(device, 50*time.Millisecond, 5*time.Millisecond, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		device.release()
		device.releaseLater()
		<-done
	}()
	deadline := time.Now().Add(time.Second)
	for p.Status().Failures < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probe did not fail: %+v", p.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	device.release()
	// Wait until Run has processed the late result and started a fresh
	// attempt. The fresh write stays blocked on blockLater, so the assertion
	// runs while it cannot change the state.
	select {
	case <-device.laterStarted:
	case <-time.After(time.Second):
		t.Fatal("fresh probe attempt did not start")
	}
	if status := p.Status(); status.Healthy || status.Completed != 0 {
		t.Fatalf("late result restored health: %+v", status)
	}
}

func TestProbeFailureIncrementsRespectInterval(t *testing.T) {
	device := &fakeProbeDevice{writeErr: fmt.Errorf("write failed")}
	p, err := NewProbe(device, 100*time.Millisecond, 10*time.Millisecond, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		<-done
	}()
	deadline := time.Now().Add(time.Second)
	for p.Status().Failures < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("probe did not fail: %+v", p.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The next increment must be at least one interval after the first one.
	time.Sleep(50 * time.Millisecond)
	if status := p.Status(); status.Failures != 1 {
		t.Fatalf("failures increased before one interval elapsed: %+v", status)
	}
	deadline = time.Now().Add(time.Second)
	for p.Status().Failures < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probe did not reach the second failure: %+v", p.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestOpenProbeClassifiesMissingAndUnattached(t *testing.T) {
	if device, reason, err := OpenProbe("", true); device != nil || reason != ProbeReasonNotProvisioned || err == nil {
		t.Fatalf("empty path = %v, %s, %v", device, reason, err)
	}
	if device, reason, err := OpenProbe("/definitely/not/a/probe", true); device != nil || reason != ProbeReasonNotAttached || err == nil {
		t.Fatalf("missing device = %v, %s, %v", device, reason, err)
	}
}

func TestProbeResultReasonsAreOnlyObservableReasons(t *testing.T) {
	want := []string{
		ProbeReasonNotProvisioned,
		ProbeReasonNotAttached,
		ProbeReasonIOFailed,
		ProbeReasonStorageUnhealthy,
	}
	got := ResultReasons()
	if len(got) != len(want) {
		t.Fatalf("ResultReasons() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ResultReasons() = %v, want %v", got, want)
		}
	}
	for _, reason := range got {
		if reason == "BackendUnqualified" {
			t.Fatal("BackendUnqualified is a configuration validation outcome, not a probe reason")
		}
	}
}

func TestProbeKeepsFailureCauseAtThreshold(t *testing.T) {
	p, err := NewProbe(&fakeProbeDevice{}, time.Second, time.Second, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	probeErr := fmt.Errorf("write failed")
	p.recordFailure(ProbeReasonIOFailed, probeErr)
	// The failure counter accepts at most one increment per interval.
	p.lastFailure = time.Time{}
	p.recordFailure(ProbeReasonIOFailed, probeErr)
	status := p.Status()
	if status.Healthy || status.Reason != ProbeReasonStorageUnhealthy || status.Cause != ProbeReasonIOFailed {
		t.Fatalf("threshold status = %+v, want aggregate reason and IO cause", status)
	}
	if status.LastError != probeErr.Error() {
		t.Fatalf("last error = %q, want %q", status.LastError, probeErr.Error())
	}
	p.recordSuccess(sbdprotocol.PerNodeHeartbeat{Sequence: 1})
	if status := p.Status(); status.Cause != "" || status.Reason != "" || status.Failures != 0 {
		t.Fatalf("recovery kept failure detail: %+v", status)
	}
}

// A failure and recovery occurring between two evaluations must not leave an
// old HealthySince in place: the recovery clocks must measure the NEW
// streak. The probe records the streak at the transition, not at sample
// time.
func TestProbeHealthySinceTracksStreakTransitions(t *testing.T) {
	p, err := NewProbe(&fakeProbeDevice{}, time.Second, time.Second, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}

	if !p.Status().HealthySince.IsZero() {
		t.Fatal("a fresh probe has no healthy streak yet")
	}
	frame := sbdprotocol.PerNodeHeartbeat{Sequence: 1}
	p.recordSuccess(frame)
	first := p.Status().HealthySince
	if first.IsZero() {
		t.Fatal("success must start the streak")
	}
	p.recordFailure(ProbeReasonIOFailed, fmt.Errorf("io"))
	if !p.Status().HealthySince.IsZero() {
		t.Fatal("failure must end the streak")
	}
	p.recordSuccess(frame)
	second := p.Status().HealthySince
	if second.Before(first) || !second.After(first) {
		t.Fatalf("recovery must start a new streak: first=%v second=%v", first, second)
	}
}

// slowProbeDevice answers every operation, but each one takes longer than the
// probe interval. That is healthy storage, only slow: the design allows an I/O
// timeout longer than the interval, so a tick landing on an operation that is
// still running is ordinary, not evidence of a failure.
type slowProbeDevice struct {
	mu    sync.Mutex
	frame sbdprotocol.PerNodeHeartbeat
	delay time.Duration
}

func (d *slowProbeDevice) WriteFrame(h sbdprotocol.PerNodeHeartbeat) error {
	time.Sleep(d.delay)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.frame = h
	return nil
}

func (d *slowProbeDevice) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frame, nil
}

func (d *slowProbeDevice) Close() error { return nil }

// RHWA-2076: the recovery period has to be reachable. A probe that answers
// slower than one interval is healthy storage, so the start of its healthy
// run must stay where it is. If every overlapping tick reset it, the five
// minutes would never complete and the node would never get its autonomous
// attempt back.
func TestSlowButAnsweringProbeKeepsItsHealthyStart(t *testing.T) {
	device := &slowProbeDevice{delay: 25 * time.Millisecond}
	p, err := NewProbe(device, 10*time.Millisecond, 500*time.Millisecond, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(2 * time.Second)
	var first time.Time
	for {
		status := p.Status()
		if status.Healthy && !status.HealthySince.IsZero() {
			first = status.HealthySince
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slow probe never became healthy: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Several more operations, each still slower than the interval.
	time.Sleep(200 * time.Millisecond)

	status := p.Status()
	if !status.Healthy || status.Failures != 0 {
		t.Fatalf("a slow but answering probe must stay healthy: %+v", status)
	}
	if !status.HealthySince.Equal(first) {
		t.Fatalf("the healthy run restarted: first=%v now=%v", first, status.HealthySince)
	}
}

// RHWA-2076: a result that lands after a gap longer than a probe can take is
// not a continuation of the earlier healthy run. Nothing observed the storage
// in between, so the run restarts from this result instead of crediting the
// unobserved time. The gap itself cannot be produced in-process without
// descheduling the loop, so the recorded result time is rewound directly.
func TestProbeHealthyRunRestartsAfterAGapInResults(t *testing.T) {
	device := &fakeProbeDevice{}
	p, err := NewProbe(device, 10*time.Millisecond, 20*time.Millisecond, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}

	p.recordSuccess(sbdprotocol.PerNodeHeartbeat{Sequence: 1})
	first := p.Status().HealthySince
	if first.IsZero() {
		t.Fatal("a successful probe must start a healthy run")
	}

	// The host went away: the previous result is older than Timeout+Interval.
	p.mu.Lock()
	p.lastResult = time.Now().Add(-time.Hour)
	p.mu.Unlock()

	p.recordSuccess(sbdprotocol.PerNodeHeartbeat{Sequence: 2})
	second := p.Status().HealthySince
	if !second.After(first) {
		t.Fatalf("a result after a long gap must restart the healthy run: first=%v second=%v", first, second)
	}
	if status := p.Status(); !status.Healthy || status.Failures != 0 {
		t.Fatalf("the probe is answering again and must read healthy: %+v", status)
	}
}

// RHWA-2076: the healthy run a caller reads must be fresh. Once no result has
// arrived for longer than a probe can take, Status reports no healthy run at
// all, so the recovery window cannot be advanced on evidence that stopped
// arriving.
func TestProbeStatusDropsAHealthyRunWithNoRecentResult(t *testing.T) {
	device := &fakeProbeDevice{}
	p, err := NewProbe(device, 10*time.Millisecond, 20*time.Millisecond, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}

	p.recordSuccess(sbdprotocol.PerNodeHeartbeat{Sequence: 1})
	if p.Status().HealthySince.IsZero() {
		t.Fatal("a fresh success must report a healthy run")
	}

	// One nanosecond inside the window: still fresh.
	p.mu.Lock()
	p.lastResult = time.Now().Add(-(p.Timeout + p.Interval) + 5*time.Millisecond)
	p.mu.Unlock()
	if p.Status().HealthySince.IsZero() {
		t.Fatal("a result inside the window must keep the healthy run")
	}

	// Past the window: no healthy run is reported.
	p.mu.Lock()
	p.lastResult = time.Now().Add(-(p.Timeout + p.Interval) - time.Millisecond)
	p.mu.Unlock()
	if got := p.Status().HealthySince; !got.IsZero() {
		t.Fatalf("HealthySince = %v, want none: no result arrived in time", got)
	}
}
