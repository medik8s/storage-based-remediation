// Package probe runs the BlockPerNode storage probe: one write, flush, read,
// and verification of the node's private probe volume under one deadline.
package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockdevice"
)

var (
	// ErrBusy means an earlier probe on this device has not finished yet.
	ErrBusy = errors.New("probe: previous probe operation still running")
	// ErrMismatch means the data read back differs from the data written.
	ErrMismatch = errors.New("probe: read data differs from written data")
)

// Reason identifies why the probe storage is not healthy.
type Reason string

const (
	ReasonProbeNotProvisioned  Reason = "ProbeNotProvisioned"
	ReasonProbeNotAttached     Reason = "ProbeNotAttached"
	ReasonProbeIOFailed        Reason = "ProbeIOFailed"
	ReasonStoragePathUnhealthy Reason = "StoragePathUnhealthy"
	ReasonBackendUnqualified   Reason = "BackendUnqualified"
)

// Device is the part of a block device that a probe uses.
type Device interface {
	WriteAt(p []byte, off int64) (int, error)
	ReadAt(p []byte, off int64) (int, error)
	Sync() error
}

// Prober runs probes on one device. It allows only one unfinished
// probe operation at a time, even after a probe has passed its deadline.
type Prober struct {
	device Device

	// busy is true while a probe operation runs on dev, including an
	// operation whose deadline has already passed. It is atomic because
	// Run and the probe goroutine change it from different goroutines.
	busy atomic.Bool

	// interval is P: the minimum time between two increments of failures.
	interval time.Duration

	// threshold is M: the number of failures at which storage is unhealthy.
	threshold int

	// failures is the number of failed evaluations. Zero means healthy.
	failures int

	// lastIncremented is the earliest time at which failures can rise again.
	lastIncremented time.Time

	// writer is an opaque writer identity from the agent. Prober copies it
	// into every heartbeat without interpreting it.
	writer []byte

	// submitted is the sequence of the latest probe that was started.
	submitted uint64

	// completed is the sequence of the latest probe that fully succeeded.
	// The next heartbeat publishes it.
	completed uint64

	// now returns the current time. It is time.Now, whose result carries a
	// monotonic clock reading. Tests in this package can replace it.
	now func() time.Time
}

// New returns a Prober that runs probes on dev, with probe interval P and
// failure threshold M.
//
// Prober keeps its fields unexported so that code outside this package
// cannot replace the device, clear the flag that marks an unfinished probe
// operation, or change the count. Use New to create a Prober.
func New(dev Device, writer []byte, interval time.Duration, threshold int) *Prober {
	return &Prober{device: dev,
		writer:    append([]byte(nil), writer...),
		interval:  interval,
		threshold: threshold,
		now:       time.Now}
}

// Failures returns the current number of failed evaluations.
func (p *Prober) Failures() int {
	return p.failures
}

// Run runs one probe and updates the failure count with its result.
//
// The probe writes data at offset 0, flushes it, reads it back, and checks
// that the read matches the write. The deadline of ctx covers all four
// steps, including any retries inside the device. If the deadline passes
// first, Run counts a failure and returns ctx.Err() at once. The blocked
// operation keeps the Prober busy until it ends, and calls to Run in the
// meantime count a failure and return ErrBusy.
//
// The length of data must be a positive multiple of
// blockdevice.DirectIOAlignment, because the device uses O_DIRECT.
func (p *Prober) Run(ctx context.Context) error {
	err := p.probe(ctx)
	if err == nil {
		p.completed = p.submitted
	}
	p.recordFailures(err)
	return err
}

// Unhealthy reports whether the number of failures reached the threshold.
func (p *Prober) Unhealthy() bool {
	return p.failures >= p.threshold
}

func (p *Prober) probe(ctx context.Context) error {
	if !p.busy.CompareAndSwap(false, true) {
		return ErrBusy
	}

	// Temporary heartbeat layout: submitted, completed, opaque writer.
	p.submitted++
	data := make([]byte, blockdevice.DirectIOAlignment)
	binary.LittleEndian.PutUint64(data[0:8], p.submitted)
	binary.LittleEndian.PutUint64(data[8:16], p.completed)
	copy(data[16:], p.writer)

	done := make(chan error, 1)
	go func() {
		defer p.busy.Store(false)
		done <- p.writeAndVerify(data)
	}()

	// Return whichever comes first: the probe result or the deadline.
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Prober) writeAndVerify(data []byte) error {
	size := len(data)
	if size == 0 || size%blockdevice.DirectIOAlignment != 0 {
		return fmt.Errorf("probe: data size must be a non-zero multiple of %d bytes",
			blockdevice.DirectIOAlignment)
	}

	out := blockdevice.DirectIOAlloc(size)
	copy(out, data)

	// Step 1: write.
	if _, err := p.device.WriteAt(out, 0); err != nil {
		return fmt.Errorf("probe write: %w", err)
	}

	// Step 2: flush, so the data reaches the storage before the read.
	if err := p.device.Sync(); err != nil {
		return fmt.Errorf("probe flush: %w", err)
	}

	// Step 3: read back into a separate aligned buffer.
	in := blockdevice.DirectIOAlloc(size)
	if _, err := p.device.ReadAt(in, 0); err != nil {
		return fmt.Errorf("probe read: %w", err)
	}

	// Step 4: verify that the storage returned what was written.
	if !bytes.Equal(in, out) {
		return ErrMismatch
	}
	return nil
}

// recordFailures updates the failure count with the result of one evaluation.
func (p *Prober) recordFailures(err error) {
	if err == nil {
		p.failures = 0
		return
	}
	now := p.now()

	if p.failures == 0 {
		p.failures = 1
		p.lastIncremented = now
		return
	}
	// While the failure continues, add one at most once per interval:
	// only when at least one interval has passed since the last increment.
	if p.failures < p.threshold && now.Sub(p.lastIncremented) >= p.interval {
		p.failures++
		p.lastIncremented = now
	}

}

// Reason returns the reason that the probe results support. The caller sets
// ProbeNotProvisioned, ProbeNotAttached, and BackendUnqualified, because they
// occur before a Prober exists.
func (p *Prober) Reason() Reason {
	switch {
	case p.Unhealthy():
		return ReasonStoragePathUnhealthy
	case p.failures > 0:
		return ReasonProbeIOFailed
	}
	return ""
}
