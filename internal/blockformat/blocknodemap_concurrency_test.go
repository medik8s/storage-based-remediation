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

package blockformat

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// syncDevice is an in-memory DeviceReadWriterAt whose operations are serialized,
// modelling a real block device that completes one I/O at a time. The mutex keeps
// the concurrent registrations below racing on the node-map protocol rather than on
// the backing byte slice.
type syncDevice struct {
	mu   sync.Mutex
	data []byte
}

func newSyncDevice(size int64) *syncDevice {
	return &syncDevice{data: make([]byte, size)}
}

func (d *syncDevice) ReadAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off >= int64(len(d.data)) {
		return 0, errors.New("offset out of range")
	}
	return copy(p, d.data[off:]), nil
}

func (d *syncDevice) WriteAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(d.data)) {
		return 0, errors.New("write out of range")
	}
	return copy(d.data[off:], p), nil
}

func (d *syncDevice) Sync() error { return nil }

// stubSBDDevice satisfies sbdprotocol.SBDDevice for NodeManager construction.
// Registration persists exclusively through the injected NodeMapStore, so this
// device is never exercised for node-map data.
type stubSBDDevice struct {
	data []byte
}

func newStubSBDDevice() *stubSBDDevice {
	return &stubSBDDevice{data: make([]byte, BlockMinDeviceSize)}
}

func (s *stubSBDDevice) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(s.data)) {
		return 0, nil
	}
	return copy(p, s.data[off:]), nil
}

func (s *stubSBDDevice) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(s.data)) {
		return 0, nil
	}
	return copy(s.data[off:], p), nil
}

func (s *stubSBDDevice) Sync() error  { return nil }
func (s *stubSBDDevice) Close() error { return nil }
func (s *stubSBDDevice) Path() string { return "" }

const testClusterName = "sbr-test-cluster"

// newRegistrar returns a NodeManager backed by its own BlockNodeMapStore over the
// shared device — one instance per simulated node, matching how independent agents
// each open the same block device in block mode.
func newRegistrar(t *testing.T, dev DeviceReadWriterAt) *sbdprotocol.NodeManager {
	t.Helper()
	return newRegistrarWithLogger(t, dev, logr.Discard())
}

func newRegistrarWithLogger(t *testing.T, dev DeviceReadWriterAt, logger logr.Logger) *sbdprotocol.NodeManager {
	t.Helper()
	nm, err := sbdprotocol.NewNodeManager(newStubSBDDevice(), sbdprotocol.NodeManagerConfig{
		ClusterName:        testClusterName,
		StaleNodeTimeout:   time.Hour,
		FileLockingEnabled: false, // forced off in block mode; the write-verify protocol coordinates
		NodeMapStore:       NewBlockNodeMapStore(dev, logr.Discard()),
		Logger:             logger,
	})
	if err != nil {
		t.Fatalf("NewNodeManager: %v", err)
	}
	return nm
}

// storedTable reads the persisted map directly from the shared device.
func storedTable(t *testing.T, dev DeviceReadWriterAt) *sbdprotocol.NodeMapTable {
	t.Helper()
	data, err := NewBlockNodeMapStore(dev, logr.Discard()).Load()
	if err != nil {
		t.Fatalf("Load converged map: %v", err)
	}
	table, err := sbdprotocol.UnmarshalNodeMapTable(data)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable: %v", err)
	}
	return table
}

// convergedNodes returns the sorted set of node names present in the persisted map.
func convergedNodes(t *testing.T, dev DeviceReadWriterAt) []string {
	t.Helper()
	table := storedTable(t, dev)
	names := make([]string, 0, len(table.Entries))
	for n := range table.Entries {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// registerConcurrently fires one registration per node name at the same instant
// (a shared start gate) and waits for all to return. The read/write interleaving
// emerges from the scheduler, not the test.
func registerConcurrently(t *testing.T, dev DeviceReadWriterAt, names []string) {
	t.Helper()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func(nodeName string) {
			defer wg.Done()
			nm := newRegistrar(t, dev)
			<-start
			if _, err := nm.GetNodeIDForNode(nodeName); err != nil {
				t.Logf("registration of %s returned error: %v", nodeName, err)
			}
		}(name)
	}
	close(start)
	wg.Wait()
}

// Control: without concurrency the store accumulates every node.
func TestBlockNodeMapStore_SequentialRegistrationConverges(t *testing.T) {
	dev := newSyncDevice(BlockMinDeviceSize)

	want := []string{"node-a", "node-b", "node-c"}
	for _, name := range want {
		if _, err := newRegistrar(t, dev).GetNodeIDForNode(name); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}

	got := convergedNodes(t, dev)
	if !equalStrings(got, want) {
		t.Fatalf("sequential registration lost nodes: want %v, got %v", want, got)
	}
}

// Edge case: concurrent writers carrying the SAME entry re-write an identical
// payload, so the map must still converge to that one node.
func TestBlockNodeMapStore_ConcurrentSameNodeIdempotent(t *testing.T) {
	dev := newSyncDevice(BlockMinDeviceSize)

	registerConcurrently(t, dev, []string{"node-x", "node-x", "node-x"})

	got := convergedNodes(t, dev)
	if !equalStrings(got, []string{"node-x"}) {
		t.Fatalf("same-node concurrent registration corrupted map: want [node-x], got %v", got)
	}
}

// Concurrent distinct nodes registering at once against an empty device must all
// converge into the shared map; a lost update on the double-buffered write-verify
// protocol would drop one of them.
func TestBlockNodeMapStore_ConcurrentRegistrationConverges(t *testing.T) {
	dev := newSyncDevice(BlockMinDeviceSize)

	want := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		want = append(want, fmt.Sprintf("node-%02d", i))
	}
	registerConcurrently(t, dev, want)

	got := convergedNodes(t, dev)
	if !equalStrings(got, want) {
		t.Fatalf("lost update on concurrent registration: want %d nodes %v, got %d %v",
			len(want), want, len(got), got)
	}
}

// Node-pool scale-up: many nodes joining concurrently against a device that
// already holds an entry must accumulate, preserving the existing entry and every
// joiner.
func TestBlockNodeMapStore_ConcurrentJoinConverges(t *testing.T) {
	dev := newSyncDevice(BlockMinDeviceSize)

	if _, err := newRegistrar(t, dev).GetNodeIDForNode("node-existing"); err != nil {
		t.Fatalf("seed registration: %v", err)
	}

	joiners := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		joiners = append(joiners, fmt.Sprintf("node-j%02d", i))
	}
	registerConcurrently(t, dev, joiners)

	want := append([]string{"node-existing"}, joiners...)
	sort.Strings(want)
	got := convergedNodes(t, dev)
	if !equalStrings(got, want) {
		t.Fatalf("lost update on concurrent join: want %d nodes, got %d %v",
			len(want), len(got), got)
	}
}

// Agents whose refreshes overlap must each save once per refresh. An agent that saves on top
// of another agent's save, while that one still waits to verify, does not undo it. Treating
// that as a lost write made the agents repeat their saves against each other until they ran
// out of retries, and raised the map version with every attempt.
func TestBlockNodeMapStore_OverlappingRefreshesSaveOnce(t *testing.T) {
	const (
		interval = 30 * time.Second
		rounds   = 5
		// Shorter than verifyDelayMin, so each refresh starts while the previous one verifies.
		spacing = time.Second
	)

	for _, agents := range []int{2, 4, 12} {
		t.Run(fmt.Sprintf("%d agents", agents), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dev := newSyncDevice(BlockMinDeviceSize)

				var gaveUp atomic.Int64
				logger := funcr.New(func(_, args string) {
					if strings.Contains(args, "Failed to update last seen timestamp") {
						gaveUp.Add(1)
					}
				}, funcr.Options{})

				managers := make(map[string]*sbdprotocol.NodeManager, agents)
				for i := range agents {
					name := fmt.Sprintf("node-%02d", i)
					managers[name] = newRegistrarWithLogger(t, dev, logger)
					if _, err := managers[name].GetNodeIDForNode(name); err != nil {
						t.Fatalf("register %s: %v", name, err)
					}
				}

				before := storedTable(t, dev).Version
				var wg sync.WaitGroup
				offset := time.Duration(0)
				begin := time.Now()
				for name, nm := range managers {
					start := offset
					offset += spacing
					wg.Go(func() {
						for round := range rounds {
							// Fixed times, so that the refreshes overlap however long one takes.
							time.Sleep(time.Until(begin.Add(start + time.Duration(round)*interval)))
							// For a registered node this refreshes LastSeen, like the periodic sync.
							if _, err := nm.GetNodeIDForNode(name); err != nil {
								t.Errorf("refresh %s: %v", name, err)
							}
						}
					})
				}
				wg.Wait()

				if n := gaveUp.Load(); n != 0 {
					t.Errorf("%d of %d refreshes ran out of retries", n, agents*rounds)
				}
				if got, want := storedTable(t, dev).Version-before, uint64(agents*rounds); got != want {
					t.Errorf("map version rose by %d, want %d (one per refresh)", got, want)
				}
			})
		})
	}
}

// readHookDevice calls onRead before every read.
type readHookDevice struct {
	*syncDevice
	onRead func(off int64) error
}

func (d *readHookDevice) ReadAt(p []byte, off int64) (int, error) {
	if err := d.onRead(off); err != nil {
		return 0, err
	}
	return d.syncDevice.ReadAt(p, off)
}

// A refresh must not write back a map that lacks a node which registered in the meantime. The agent
// can hold such a map because the node registered just before the save, or because the newest buffer
// could not be read for a moment.
func TestNodeManager_RefreshKeepsRegisteredNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		onRead func(read int, join func()) error // reads of buffer B: load, version check, save
	}{
		{"registered just before the save", func(read int, join func()) error {
			if read == 3 {
				join()
			}
			return nil
		}},
		{"newest buffer unreadable", func(read int, join func()) error {
			if read == 1 {
				join()
			}
			if read <= 2 {
				return errors.New("mock read error")
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dev := &readHookDevice{newSyncDevice(BlockMinDeviceSize), func(int64) error { return nil }}
				agent := newRegistrar(t, dev)
				if _, err := agent.GetNodeIDForNode("node-a"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)

				joiner := newRegistrar(t, dev.syncDevice)
				reads := 0
				dev.onRead = func(off int64) error {
					if off != BlockNodeMapBOffset {
						return nil
					}
					reads++
					return tc.onRead(reads, func() {
						if _, err := joiner.GetNodeIDForNode("node-b"); err != nil {
							t.Errorf("register node-b: %v", err)
						}
					})
				}
				if _, err := agent.GetNodeIDForNode("node-a"); err != nil { // refreshes LastSeen
					t.Fatal(err)
				}

				stored := storedTable(t, dev.syncDevice).Entries
				if stored["node-b"] == nil {
					t.Error("the refresh of node-a erased node-b")
				}
				if age := time.Since(stored["node-a"].LastSeen); age > 30*time.Second {
					t.Errorf("node-a was last refreshed %s ago", age)
				}
			})
		})
	}
}

// slowDevice adds a small delay to every I/O, so that another agent can write
// between an agent's read and its own write.
type slowDevice struct{ *syncDevice }

func (d slowDevice) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(2 * time.Millisecond)
	return d.syncDevice.ReadAt(p, off)
}

func (d slowDevice) WriteAt(p []byte, off int64) (int, error) {
	time.Sleep(2 * time.Millisecond)
	return d.syncDevice.WriteAt(p, off)
}

// Agents that start together must not keep failing each other's periodic
// LastSeen refresh, and the refreshes must not erase a node that joins meanwhile.
// The clock is simulated, so the real verify delay is used and an hour passes in
// well under a second.
func TestNodeManager_PeriodicRefreshInStep(t *testing.T) {
	for _, tc := range []struct {
		agents int
		offset time.Duration // delay between the start of one agent and the next
	}{
		{agents: 2, offset: time.Second},
		{agents: 4},
		{agents: 12},
	} {
		t.Run(fmt.Sprintf("%d agents, offset %s", tc.agents, tc.offset), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dev := slowDevice{newSyncDevice(BlockMinDeviceSize)}
				var failures atomic.Int64
				logger := funcr.New(func(_, args string) {
					if strings.Contains(args, "Failed to refresh own node LastSeen") {
						failures.Add(1)
					}
				}, funcr.Options{})

				agents := make([]*sbdprotocol.NodeManager, tc.agents)
				for i := range agents {
					name := fmt.Sprintf("node-%02d", i)
					agents[i] = newRegistrarWithLogger(t, dev, logger)
					if _, err := agents[i].GetNodeIDForNode(name); err != nil {
						t.Fatalf("register %s: %v", name, err)
					}
					agents[i].SetOwnNodeName(name)
				}
				stops := make([]chan struct{}, 0, tc.agents)
				for _, nm := range agents {
					stops = append(stops, nm.StartPeriodicSync())
					time.Sleep(tc.offset)
				}

				// One node joins every minute, each time at another point of the interval.
				var lost []string
				for i := range 60 {
					time.Sleep(time.Duration(i) * 500 * time.Millisecond)
					joiner := fmt.Sprintf("joiner-%02d", i)
					if _, err := newRegistrar(t, dev).GetNodeIDForNode(joiner); err != nil {
						t.Errorf("register %s: %v", joiner, err)
						continue
					}
					time.Sleep(time.Minute - time.Duration(i)*500*time.Millisecond)
					if !slices.Contains(convergedNodes(t, dev), joiner) {
						lost = append(lost, joiner)
					}
				}

				// Let running refreshes finish; the simulated clock stops with this function.
				for _, stop := range stops {
					close(stop)
				}
				time.Sleep(5 * time.Minute)

				stored := storedTable(t, dev).Entries
				for i := range agents {
					name := fmt.Sprintf("node-%02d", i)
					if age := time.Since(stored[name].LastSeen); age > 7*time.Minute {
						t.Errorf("%s was last refreshed %s ago", name, age)
					}
				}
				if n := failures.Load(); n > 0 {
					t.Errorf("%d LastSeen refreshes failed in one hour", n)
				}
				if len(lost) > 0 {
					t.Errorf("joined nodes erased from the map: %v", lost)
				}
			})
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	sort.Strings(as)
	sort.Strings(bs)
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}
