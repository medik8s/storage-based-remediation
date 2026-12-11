package blockpernode

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// ProbeIODevice is the minimal device contract used by the private probe. The
// production implementation is the O_DIRECT Device above; tests use a fake.
type ProbeIODevice interface {
	Read() (sbdprotocol.PerNodeHeartbeat, error)
	WriteFrame(sbdprotocol.PerNodeHeartbeat) error
	Close() error
}

const (
	ProbeReasonNotProvisioned   = "ProbeNotProvisioned"
	ProbeReasonNotAttached      = "ProbeNotAttached"
	ProbeReasonIOFailed         = "ProbeIOFailed"
	ProbeReasonStorageUnhealthy = "StoragePathUnhealthy"
)

// OpenProbe classifies probe attachment before the probe loop starts.
// A missing path is ProbeNotProvisioned; an open failure is ProbeNotAttached.
func OpenProbe(path string, writable bool) (ProbeIODevice, string, error) {
	if path == "" {
		return nil, ProbeReasonNotProvisioned, fmt.Errorf("probe device path is empty")
	}
	device, err := OpenDevice(path, writable)
	if err != nil {
		return nil, ProbeReasonNotAttached, err
	}
	return device, "", nil
}

// ProbeStatus is a point-in-time view for the agent's health publisher and
// metrics. It is deliberately small: the full reboot decision is elsewhere.
type ProbeStatus struct {
	Healthy  bool
	Failures int
	// Reason is the aggregate state. Once Failures reaches the threshold it is
	// ProbeReasonStorageUnhealthy.
	Reason string
	// Cause is the specific failure that produced the current streak. It stays
	// set after Reason becomes the aggregate ProbeReasonStorageUnhealthy so the
	// health publisher can report why storage failed.
	Cause string
	// HealthySince is the start of the current successful streak. Zero means
	// the probe is not healthy, or the streak began before this process
	// started. The recovery clocks (rejoin release, reset-budget epoch) use
	// this value so a failure and recovery occurring between two evaluations
	// cannot keep a stale health window.
	HealthySince  time.Time
	LastError     string
	Sequence      uint64
	Submitted     uint64
	Completed     uint64
	LastAttemptAt time.Time
}

// Probe performs one private per-node probe operation at a time.
//
// It writes a heartbeat with the next sequence and the last verified
// completed sequence, then reads the same slot back and verifies it. A
// successful read-back advances Completed. A write, sync, read or validation
// failure counts one failure. It never queues a second operation behind a
// blocked one; a timed-out operation stays in flight and a late result is
// discarded.
type Probe struct {
	Device                 ProbeIODevice
	Interval               time.Duration
	Timeout                time.Duration
	MaxConsecutiveFailures int
	Producer               sbdprotocol.Producer

	// startedAt supplies a monotonic clock for frame timestamps. The value is
	// boot-local and never moves backwards within this process.
	startedAt time.Time

	mu           sync.Mutex
	sequence     uint64
	submitted    uint64
	completed    uint64
	failures     int
	healthy      bool
	healthySince time.Time
	reason       string
	cause        string
	lastError    string
	lastAttempt  time.Time
	lastFailure  time.Time
	// lastResult is when the last probe result (success or failure) was recorded.
	lastResult time.Time
}

type probeResult struct {
	frame       sbdprotocol.PerNodeHeartbeat
	err         error
	completedAt time.Time
}

func NewProbe(device ProbeIODevice, interval, timeout time.Duration, maxFailures int, producer sbdprotocol.Producer) (*Probe, error) {
	if device == nil {
		return nil, fmt.Errorf("probe device is nil")
	}
	if interval <= 0 || timeout <= 0 {
		return nil, fmt.Errorf("probe interval and timeout must be positive")
	}
	if maxFailures < 1 {
		return nil, fmt.Errorf("maxConsecutiveFailures must be at least one")
	}
	if !producer.Valid() {
		return nil, fmt.Errorf("probe producer identity is incomplete")
	}
	return &Probe{
		Device: device, Interval: interval, Timeout: timeout,
		MaxConsecutiveFailures: maxFailures, Producer: producer,
		startedAt: time.Now(),
		reason:    ProbeReasonNotProvisioned,
	}, nil
}

func (p *Probe) Status() ProbeStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	// No result for longer than a probe can take: the healthy streak is not fresh.
	if !p.lastResult.IsZero() && time.Since(p.lastResult) > p.Timeout+p.Interval {
		p.healthySince = time.Time{}
	}
	return ProbeStatus{
		Healthy: p.healthy, Failures: p.failures, Reason: p.reason, Cause: p.cause,
		HealthySince: p.healthySince,
		LastError:    p.lastError, Sequence: p.sequence, Submitted: p.submitted,
		Completed: p.completed, LastAttemptAt: p.lastAttempt,
	}
}

// Run evaluates the probe once per interval. It returns when ctx ends. The
// caller owns the device and must close it after Run returns.
func (p *Probe) Run(ctx context.Context) {
	requests := make(chan chan<- probeResult, 1)
	go p.worker(ctx, requests)

	ticker := time.NewTicker(p.Interval)
	defer ticker.Stop()
	var result <-chan probeResult
	var timer *time.Timer
	var timeout <-chan time.Time
	var deadline time.Time
	inFlight := false
	timedOut := false

	start := func() {
		if inFlight {
			return
		}
		ch := make(chan probeResult, 1)
		result = ch
		inFlight, timedOut = true, false
		p.mu.Lock()
		p.lastAttempt = time.Now()
		p.mu.Unlock()
		deadline = time.Now().Add(p.Timeout)
		timer = time.NewTimer(p.Timeout)
		timeout = timer.C
		requests <- ch
	}

	start()
	for {
		var sample *probeResult
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-ticker.C:
			if inFlight {
				// A blocked operation is already occupying the single slot.
				// Count one failure per eligible interval while it remains
				// overdue, but never start a second operation behind it.
				if timedOut {
					p.recordFailure(ProbeReasonIOFailed, fmt.Errorf("probe operation remains blocked"))
				}
			} else {
				start()
			}
		case <-timeout:
			timedOut = true
			timeout = nil
			if timer != nil {
				timer.Stop()
			}
			p.recordFailure(ProbeReasonIOFailed, fmt.Errorf("probe operation timed out"))
		case got := <-result:
			sample = &got
		}
		if sample == nil {
			continue
		}
		if timer != nil {
			timer.Stop()
		}
		timeout = nil
		result = nil
		inFlight = false
		// A result that completed after the deadline is late even when select
		// happens to choose it over the timeout case. A result that completed
		// before the deadline is accepted even when Run observes it late.
		onTime := !sample.completedAt.After(deadline)
		switch {
		case sample.err == nil && onTime:
			p.recordSuccess(sample.frame)
		case !timedOut:
			// The timeout case already counted this operation as a failure.
			// Do not count it twice when its result arrives afterwards.
			reason := sample.err
			if reason == nil {
				reason = fmt.Errorf("probe operation timed out")
			}
			p.recordFailure(ProbeReasonIOFailed, reason)
		}
		timedOut = false
	}
}

func (p *Probe) worker(ctx context.Context, requests <-chan chan<- probeResult) {
	for {
		select {
		case <-ctx.Done():
			return
		case result := <-requests:
			frame, err := p.attempt()
			result <- probeResult{frame: frame, err: err, completedAt: time.Now()}
		}
	}
}

func (p *Probe) attempt() (sbdprotocol.PerNodeHeartbeat, error) {
	p.mu.Lock()
	next := p.sequence + 1
	completed := p.completed
	p.submitted = next
	p.mu.Unlock()

	frame := sbdprotocol.PerNodeHeartbeat{
		Producer:          p.Producer,
		Timestamp:         uint64(time.Since(p.startedAt).Nanoseconds()),
		Sequence:          next,
		CompletedSequence: completed,
	}
	if err := p.Device.WriteFrame(frame); err != nil {
		return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("write probe frame: %w", err)
	}
	readBack, err := p.Device.Read()
	if err != nil {
		return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("read probe frame: %w", err)
	}
	if readBack != frame {
		return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("probe read-back does not match the written frame")
	}
	return frame, nil
}

func (p *Probe) recordSuccess(frame sbdprotocol.PerNodeHeartbeat) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sequence = frame.Sequence
	// The verified frame proves that this submission completed. The next
	// write publishes it, so watchers observe the completion one cycle after
	// it happened.
	p.completed = frame.Sequence
	// The successful streak starts when health is re-established after a
	// failure, or after no result arrived for longer than a probe can take.
	// A process that starts healthy keeps its startup time: the fresh
	// observation at startup satisfies the observation standard, and the
	// recovery clocks treat this process's own evidence as the window.
	now := time.Now()
	stale := !p.lastResult.IsZero() && now.Sub(p.lastResult) > p.Timeout+p.Interval

	if !p.healthy || p.healthySince.IsZero() || stale {
		p.healthySince = time.Now()
	}
	p.lastResult = now

	p.failures = 0
	p.healthy = true
	p.reason = ""
	p.cause = ""
	p.lastError = ""
	p.lastFailure = time.Time{}
}

func (p *Probe) recordFailure(reason string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	// The design counts at most one failure per probe interval. A timeout and
	// the following ticker tick can fall closer together than the interval, so
	// gate every increment after the first one of a failed streak.
	if p.failures > 0 && now.Sub(p.lastFailure) < p.Interval {
		return
	}
	p.lastFailure = now
	p.lastResult = now
	p.failures++
	p.healthy = false
	p.healthySince = time.Time{}
	p.lastError = ""
	if err != nil {
		p.lastError = err.Error()
	}
	p.reason = reason
	p.cause = reason
	if p.failures >= p.MaxConsecutiveFailures {
		p.reason = ProbeReasonStorageUnhealthy
	}
}

// ResultReasons documents the intended mapping for callers. A failed open is
// classified by the caller as ProbeNotAttached; an empty path is
// ProbeNotProvisioned.
func ResultReasons() []string {
	return []string{ProbeReasonNotProvisioned, ProbeReasonNotAttached, ProbeReasonIOFailed, ProbeReasonStorageUnhealthy}
}
