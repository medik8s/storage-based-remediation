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

package main

// Implements the docs/testplan.md section 5 rows that cmd/sbr-agent can satisfy
// on its own, one test per plan row. Rows skipped because they belong to
// internal/controller and not to the agent: the per-node probe claim template,
// the absence of the shared PVC, and the effective probe deadline reaching the
// agent from the config.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	mocks "github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/probe"
	testutils "github.com/medik8s/storage-based-remediation/v5/test/utils"
)

// probeWiringWriter is the opaque writer identity handed to the prober.
var probeWiringWriter = []byte("worker-1")

// wiringFakeDevice is a probe.Device that can fail every operation or block a
// write until it is released, simulating hung kernel I/O.
type wiringFakeDevice struct {
	mu sync.Mutex

	storage []byte
	err     error
	gate    chan struct{} // if non-nil, WriteAt blocks until it is closed

	writeCalls int
}

func (d *wiringFakeDevice) WriteAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	d.writeCalls++
	d.mu.Unlock()
	if d.gate != nil {
		<-d.gate
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return 0, d.err
	}
	if end := int(off) + len(p); end > len(d.storage) {
		grown := make([]byte, end)
		copy(grown, d.storage)
		d.storage = grown
	}
	copy(d.storage[off:], p)
	return len(p), nil
}

func (d *wiringFakeDevice) ReadAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return 0, d.err
	}
	return copy(p, d.storage[off:]), nil
}

func (d *wiringFakeDevice) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func (d *wiringFakeDevice) writes() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.writeCalls
}

// setJournalEnabled selects BlockPerNode for one test and restores the flag.
func setJournalEnabled(t *testing.T, enabled bool) {
	t.Helper()
	previous := *journalEnabled
	*journalEnabled = enabled
	t.Cleanup(func() { *journalEnabled = previous })
}

// newWiringTestAgent builds an agent through the production constructor, on
// temporary files that stand in for the probe and the shared devices.
func newWiringTestAgent(t *testing.T, metricsPort int) *SBRAgent {
	t.Helper()
	tmpDir := t.TempDir()
	sbrPath := filepath.Join(tmpDir, "test-sbr")
	for _, path := range []string{sbrPath, sbrPath + "-fence"} {
		if err := os.WriteFile(path, make([]byte, 1024*1024), 0644); err != nil {
			t.Fatalf("failed to create %s: %v", path, err)
		}
	}

	agent, err := NewSBRAgentWithWatchdog(
		mocks.NewMockWatchdog(filepath.Join(tmpDir, "watchdog")),
		sbrPath, "worker-1", "test-cluster", 1,
		time.Second, time.Second, time.Second, time.Second, 30, "panic", metricsPort,
		10*time.Minute, true, 2*time.Second,
		testutils.NewFakeClient(t), &rest.Config{}, createManagerPrefix(), false)
	if err != nil {
		t.Fatalf("failed to create SBR agent: %v", err)
	}
	t.Cleanup(func() { _ = agent.Stop() })
	return agent
}

// newProbeLoopAgent returns an agent carrying only what probePerNodeLoop uses.
func newProbeLoopAgent(ctx context.Context, dev probe.Device, interval, ioTimeout time.Duration) *SBRAgent {
	return &SBRAgent{
		ctx:               ctx,
		sbrUpdateInterval: interval,
		ioTimeout:         ioTimeout,
		prober:            probe.New(dev, probeWiringWriter, interval, 7),
	}
}

func waitForWrites(t *testing.T, dev *wiringFakeDevice, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if dev.writes() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("probe loop made %d writes, want at least %d", dev.writes(), want)
}

// --- 5. Agent wiring -------------------------------------------------------

// "With BlockPerNode, the private prober is selected before shared-storage
// initialisation, and the shared heartbeat writer, peer heartbeat checks and
// fence-slot reads are not started."
func TestBlockPerNodeSelectsPrivateProberAndSkipsSharedStorage(t *testing.T) {
	setJournalEnabled(t, true)

	agent := newWiringTestAgent(t, 8097)

	if agent.prober == nil {
		t.Error("prober is nil, want the private prober to be selected")
	}
	if agent.heartbeatDevice != nil {
		t.Error("heartbeatDevice is set, want shared heartbeat writes not initialised")
	}
	if agent.fenceDevice != nil {
		t.Error("fenceDevice is set, want fence-slot reads not initialised")
	}
	if agent.nodeManager != nil {
		t.Error("nodeManager is set, want shared slot assignment not initialised")
	}
	if agent.peerMonitor != nil {
		t.Error("peerMonitor is set, want peer heartbeat checks not started")
	}
}

// "With the other modes the existing start order is unchanged (regression)."
func TestSharedStorageModesKeepExistingStartOrder(t *testing.T) {
	setJournalEnabled(t, false)

	agent := newWiringTestAgent(t, 8098)

	if agent.prober != nil {
		t.Error("prober is set, want no private prober outside BlockPerNode")
	}
	if agent.heartbeatDevice == nil {
		t.Error("heartbeatDevice is nil, want shared heartbeat writes initialised")
	}
	if agent.fenceDevice == nil {
		t.Error("fenceDevice is nil, want fence-slot reads initialised")
	}
	if agent.nodeManager == nil {
		t.Error("nodeManager is nil, want shared slot assignment initialised")
	}
	if agent.peerMonitor == nil {
		t.Error("peerMonitor is nil, want peer heartbeat checks started")
	}
}

// "A failing or blocked probe must not stop the rest of the agent process from
// running" — a failing probe.
func TestFailingProbeDoesNotStopTheProbeLoop(t *testing.T) {
	dev := &wiringFakeDevice{err: errors.New("io")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newProbeLoopAgent(ctx, dev, 10*time.Millisecond, time.Second)

	done := make(chan struct{})
	go func() {
		agent.probePerNodeLoop()
		close(done)
	}()

	waitForWrites(t, dev, 3)
	if got := agent.prober.Failures(); got == 0 {
		t.Error("Failures() = 0, want the failing probes to be counted")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("probe loop did not return after the agent context was cancelled")
	}
}

// "A failing or blocked probe must not stop the rest of the agent process from
// running" — a blocked probe.
func TestBlockedProbeDoesNotStopTheProbeLoop(t *testing.T) {
	dev := &wiringFakeDevice{gate: make(chan struct{})}
	t.Cleanup(func() { close(dev.gate) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent := newProbeLoopAgent(ctx, dev, 10*time.Millisecond, 20*time.Millisecond)

	done := make(chan struct{})
	go func() {
		agent.probePerNodeLoop()
		close(done)
	}()

	waitForWrites(t, dev, 1)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("probe loop did not return after the agent context was cancelled")
	}
}
