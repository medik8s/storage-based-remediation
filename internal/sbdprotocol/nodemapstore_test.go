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

package sbdprotocol

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
)

func TestFileNodeMapStore_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nodemap")
	store := NewFileNodeMapStore(path)

	// Create a table, marshal it, save, load, and verify
	table := NewNodeMapTable("test-cluster")
	hasher := NewNodeHasher("test-cluster")
	if _, err := table.AssignSlot("node-1", hasher); err != nil {
		t.Fatalf("AssignSlot failed: %v", err)
	}

	data, err := table.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	if err := store.Save(data); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if !bytes.Equal(data, loaded) {
		t.Error("loaded data does not match saved data")
	}

	// Verify the loaded data can be unmarshaled
	loadedTable, err := UnmarshalNodeMapTable(loaded)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
	}
	if loadedTable.ClusterName != "test-cluster" {
		t.Errorf("cluster name mismatch: expected test-cluster, got %s", loadedTable.ClusterName)
	}
	if _, found := loadedTable.GetNodeIDForNode("node-1"); !found {
		t.Error("node-1 not found in loaded table")
	}
}

func TestFileNodeMapStore_LoadNonExistent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "does-not-exist")
	store := NewFileNodeMapStore(path)

	_, err := store.Load()
	if err == nil {
		t.Fatal("expected error loading non-existent file")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected fs.ErrNotExist, got: %v", err)
	}
}

func TestFileNodeMapStore_SaveCreatesDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subdir", "deep", "nodemap")
	store := NewFileNodeMapStore(path)

	data := []byte("test data")
	if err := store.Save(data); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load after save failed: %v", err)
	}
	if !bytes.Equal(data, loaded) {
		t.Error("loaded data does not match saved data")
	}
}

func TestFileNodeMapStore_SaveOverwrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nodemap")
	store := NewFileNodeMapStore(path)

	// Save first version
	data1 := []byte("version 1")
	if err := store.Save(data1); err != nil {
		t.Fatalf("first Save failed: %v", err)
	}

	// Save second version
	data2 := []byte("version 2")
	if err := store.Save(data2); err != nil {
		t.Fatalf("second Save failed: %v", err)
	}

	// Load should return second version
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !bytes.Equal(data2, loaded) {
		t.Errorf("expected %q, got %q", data2, loaded)
	}
}

func TestFileNodeMapStore_AtomicRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nodemap")
	store := NewFileNodeMapStore(path)

	data := []byte("atomic test data")
	if err := store.Save(data); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	// Verify no .tmp file remains after save
	tmpPath := path + ".tmp"
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Error("temporary file should not exist after successful save")
	}

	// Verify the final file exists with correct content
	loaded, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if !bytes.Equal(data, loaded) {
		t.Error("file content mismatch")
	}
}

func TestFileNodeMapStore_ImplementsInterface(t *testing.T) {
	// Compile-time check that FileNodeMapStore implements NodeMapStore
	var _ NodeMapStore = (*FileNodeMapStore)(nil)
}

func TestNodeManager_WithCustomStore(t *testing.T) {
	// Verify that NodeManager uses an injected store
	dir := t.TempDir()
	storePath := filepath.Join(dir, "custom-store")
	store := NewFileNodeMapStore(storePath)

	device := NewMockSBDDevice("/dev/test", SBD_SLOT_SIZE*10)
	config := NodeManagerConfig{
		ClusterName:        "custom-store-cluster",
		SyncInterval:       time.Minute,
		StaleNodeTimeout:   10 * time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Assign a node and sync
	slot, err := nm.GetNodeIDForNode("test-node")
	if err != nil {
		t.Fatalf("GetNodeIDForNode failed: %v", err)
	}

	if err := nm.Sync(); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	// Verify data was written to the custom store path (not the default device-derived path)
	data, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load failed: %v", err)
	}

	table, err := UnmarshalNodeMapTable(data)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
	}

	loadedSlot, found := table.GetNodeIDForNode("test-node")
	if !found {
		t.Fatal("test-node not found in stored data")
	}
	if loadedSlot != slot {
		t.Errorf("slot mismatch: expected %d, got %d", slot, loadedSlot)
	}
}

func TestNodeManager_DefaultStoreUsesDevicePath(t *testing.T) {
	// Verify that NewNodeManager with nil NodeMapStore creates a FileNodeMapStore
	// using the device-derived path
	devicePath := filepath.Join(t.TempDir(), "sbr-device")
	device := NewMockSBDDevice(devicePath, SBD_SLOT_SIZE*10)

	config := NodeManagerConfig{
		ClusterName:        "default-store-cluster",
		SyncInterval:       time.Second,
		StaleNodeTimeout:   time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		// NodeMapStore intentionally nil — should default to FileNodeMapStore
	}

	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Assign a node and sync
	if _, err := nm.GetNodeIDForNode("default-node"); err != nil {
		t.Fatalf("GetNodeIDForNode failed: %v", err)
	}
	if err := nm.Sync(); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	// Verify data was written to the expected device-derived path
	expectedPath := fmt.Sprintf("%s%s", devicePath, SBD_NODE_MAP_FILE_SUFFIX)
	data, err := os.ReadFile(expectedPath)
	if err != nil {
		t.Fatalf("expected node map file at %s, got error: %v", expectedPath, err)
	}

	table, err := UnmarshalNodeMapTable(data)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
	}
	if _, found := table.GetNodeIDForNode("default-node"); !found {
		t.Error("default-node not found in stored data at device-derived path")
	}
}

func TestNodeManager_ClearCorruptedSlotSavesViaStore(t *testing.T) {
	// Verify that clearCorruptedSlot writes a clean table via the store
	// instead of deleting the file
	dir := t.TempDir()
	storePath := filepath.Join(dir, "nodemap")
	store := NewFileNodeMapStore(storePath)

	device := NewMockSBDDevice("", SBD_SLOT_SIZE*10)
	config := NodeManagerConfig{
		ClusterName:        "corruption-test",
		SyncInterval:       time.Second,
		StaleNodeTimeout:   time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Write some corrupt data directly to the store
	if err := store.Save([]byte("corrupt garbage data")); err != nil {
		t.Fatalf("failed to write corrupt data: %v", err)
	}

	// clearCorruptedSlot is unexported, so trigger it via ReloadFromDevice
	// which calls loadFromDeviceWithRecovery → attemptTableRecovery → clearCorruptedSlot
	if err := nm.ReloadFromDevice(); err != nil {
		t.Fatalf("ReloadFromDevice failed: %v", err)
	}

	// Verify the store now has a valid clean table (not deleted)
	data, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load failed after recovery — file should exist, got: %v", err)
	}

	table, err := UnmarshalNodeMapTable(data)
	if err != nil {
		t.Fatalf("stored data is not a valid table after recovery: %v", err)
	}
	if table.ClusterName != "corruption-test" {
		t.Errorf("recovered table has wrong cluster: expected corruption-test, got %s", table.ClusterName)
	}
	if len(table.Entries) != 0 {
		t.Errorf("recovered table should be empty, has %d entries", len(table.Entries))
	}
}

// mockFailStore is a NodeMapStore that can be configured to fail.
type mockFailStore struct {
	data     []byte
	failLoad bool
	failSave bool
}

func (m *mockFailStore) Load() ([]byte, error) {
	if m.failLoad {
		return nil, errors.New("mock store load failure")
	}
	if m.data == nil {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), m.data...), nil
}

func (m *mockFailStore) Save(data []byte) error {
	if m.failSave {
		return errors.New("mock store save failure")
	}
	m.data = make([]byte, len(data))
	copy(m.data, data)
	return nil
}

func TestNodeManager_StoreErrorPropagation(t *testing.T) {
	store := &mockFailStore{}
	device := NewMockSBDDevice("", SBD_SLOT_SIZE*10)

	config := NodeManagerConfig{
		ClusterName:        "error-test",
		SyncInterval:       time.Second,
		StaleNodeTimeout:   time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	// Initial creation succeeds (load fails → new table created)
	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Assign a node — this saves internally via atomicSyncToDevice
	if _, err := nm.GetNodeIDForNode("test-node"); err != nil {
		t.Fatalf("GetNodeIDForNode failed: %v", err)
	}

	// Make a local change so dirty=true, then test that Save failure propagates
	store.failSave = true
	nm.mutex.Lock()
	_ = nm.table.UpdateLastSeen("test-node")
	nm.dirty = true
	nm.mutex.Unlock()

	if err := nm.Sync(); err == nil {
		t.Error("expected Sync to fail when store.Save fails")
	}
	store.failSave = false

	// Successful sync
	if err := nm.Sync(); err != nil {
		t.Fatalf("Sync should succeed after clearing failSave: %v", err)
	}

	// Load failure should propagate through ReloadFromDevice
	// (recovery will also fail, resulting in a new clean table being saved)
	store.failLoad = true
	store.failSave = true
	err = nm.ReloadFromDevice()
	// Both load and save fail — recovery can't save clean table
	if err == nil {
		t.Error("expected ReloadFromDevice to fail when both load and save fail")
	}
}

func TestNodeManager_CorruptStoreDataRecovery(t *testing.T) {
	// Test that recovery works through a mock store returning corrupt bytes,
	// verifying the recovery path is backend-agnostic (not filesystem-specific).
	store := &mockFailStore{
		data: []byte("garbage corrupt data that is not valid marshal output"),
	}
	device := NewMockSBDDevice("", SBD_SLOT_SIZE*10)

	config := NodeManagerConfig{
		ClusterName:        "corrupt-mock-test",
		SyncInterval:       time.Second,
		StaleNodeTimeout:   time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	// NewNodeManager should recover from corrupt store data by creating a new table
	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Assign a node — proves the manager is functional after recovery
	slot, err := nm.GetNodeIDForNode("recovery-node")
	if err != nil {
		t.Fatalf("GetNodeIDForNode failed after recovery: %v", err)
	}
	if slot == 0 {
		t.Error("expected valid slot assignment after recovery")
	}

	// Now inject corrupt data into the store and reload
	store.data = []byte("more garbage after initial recovery")

	if err := nm.ReloadFromDevice(); err != nil {
		t.Fatalf("ReloadFromDevice failed: %v", err)
	}

	// After recovery, store should contain a valid clean table
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load failed after reload recovery: %v", err)
	}

	table, err := UnmarshalNodeMapTable(loaded)
	if err != nil {
		t.Fatalf("stored data invalid after reload recovery: %v", err)
	}
	if table.ClusterName != "corrupt-mock-test" {
		t.Errorf("wrong cluster name after recovery: expected corrupt-mock-test, got %s", table.ClusterName)
	}
}

// mockConflictError satisfies the isSaveConflict duck-type interface.
type mockConflictError struct{ msg string }

func (e *mockConflictError) Error() string    { return e.msg }
func (e *mockConflictError) IsConflict() bool { return true }

// mockConflictStore is a NodeMapStore that returns a conflict error on the
// first N Save calls, then succeeds. When conflictData is set, the store
// replaces its internal data with conflictData on conflict, simulating a
// concurrent writer that won the race.
type mockConflictStore struct {
	data          []byte
	conflictData  []byte // injected as the "winner's" data on conflict
	conflictsLeft int
	saveCallCount int
}

func (m *mockConflictStore) Load() ([]byte, error) {
	if m.data == nil {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), m.data...), nil
}

func (m *mockConflictStore) Save(data []byte) error {
	m.saveCallCount++
	if m.conflictsLeft > 0 {
		m.conflictsLeft--
		// Simulate the concurrent writer's data landing on the device
		if m.conflictData != nil {
			m.data = append([]byte(nil), m.conflictData...)
		}
		return &mockConflictError{msg: "mock write-verify conflict"}
	}
	m.data = make([]byte, len(data))
	copy(m.data, data)
	return nil
}

func TestIsSaveConflict(t *testing.T) {
	// Verify the duck-type interface check works
	if !isSaveConflict(&mockConflictError{msg: "test"}) {
		t.Error("expected isSaveConflict to return true for mockConflictError")
	}
	if isSaveConflict(errors.New("regular error")) {
		t.Error("expected isSaveConflict to return false for regular error")
	}
	if isSaveConflict(nil) {
		t.Error("expected isSaveConflict to return false for nil")
	}
}

func TestNodeManager_SyncToDeviceConflictReloads(t *testing.T) {
	// Set up a store with initial valid data
	store := &mockConflictStore{}
	device := NewMockSBDDevice("", SBD_SLOT_SIZE*10)

	config := NodeManagerConfig{
		ClusterName:        "conflict-test",
		SyncInterval:       time.Minute,
		StaleNodeTimeout:   10 * time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// Assign a node — this saves successfully via atomicSyncToDevice
	if _, err := nm.GetNodeIDForNode("node-a"); err != nil {
		t.Fatalf("GetNodeIDForNode failed: %v", err)
	}

	// Simulate another writer saving a different table to the store
	otherTable := NewNodeMapTable("conflict-test")
	otherHasher := NewNodeHasher("conflict-test")
	if _, err := otherTable.AssignSlot("node-b", otherHasher); err != nil {
		t.Fatalf("AssignSlot failed: %v", err)
	}
	otherData, err := otherTable.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	store.data = otherData

	// Make local state dirty
	nm.mutex.Lock()
	_ = nm.table.UpdateLastSeen("node-a")
	nm.dirty = true
	nm.mutex.Unlock()

	// Next Save will conflict, syncToDevice should handle it by reloading
	store.conflictsLeft = 1

	if err := nm.Sync(); err != nil {
		t.Fatalf("Sync should succeed after conflict reload, got: %v", err)
	}

	// After conflict handling, the table should have the other writer's data
	// (reloaded from store), not our stale local data
	nm.mutex.RLock()
	_, hasNodeB := nm.table.GetNodeIDForNode("node-b")
	nm.mutex.RUnlock()

	if !hasNodeB {
		t.Error("after conflict reload, table should contain node-b from the winning writer")
	}
}

func TestNodeManager_AtomicSyncConflictRetries(t *testing.T) {
	// Verify that atomicSyncToDevice maps ConflictError to ErrVersionMismatch,
	// allowing the existing retry loop in atomicAssignSlot to handle it.
	//
	// This test simulates a concurrent writer that adds "rival-node" to the
	// store during the conflict. After retry, both the rival's node and our
	// node must be present — proving that the retry reloaded the winner's
	// data before re-applying the local mutation.
	store := &mockConflictStore{}
	device := NewMockSBDDevice("", SBD_SLOT_SIZE*10)

	config := NodeManagerConfig{
		ClusterName:        "atomic-conflict-test",
		SyncInterval:       time.Minute,
		StaleNodeTimeout:   10 * time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: false,
		NodeMapStore:       store,
	}

	nm, err := NewNodeManager(device, config)
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	defer func() { _ = nm.Close() }()

	// First assignment succeeds normally
	_, err = nm.GetNodeIDForNode("first-node")
	if err != nil {
		t.Fatalf("GetNodeIDForNode(first-node) failed: %v", err)
	}

	// Build a competing table that a "rival writer" would have saved.
	// It contains first-node (from the current state) plus rival-node.
	rivalTable := NewNodeMapTable("atomic-conflict-test")
	rivalHasher := NewNodeHasher("atomic-conflict-test")
	if _, err := rivalTable.AssignSlot("first-node", rivalHasher); err != nil {
		t.Fatalf("rival AssignSlot(first-node) failed: %v", err)
	}
	if _, err := rivalTable.AssignSlot("rival-node", rivalHasher); err != nil {
		t.Fatalf("rival AssignSlot(rival-node) failed: %v", err)
	}
	rivalData, err := rivalTable.Marshal()
	if err != nil {
		t.Fatalf("rival Marshal failed: %v", err)
	}

	// Configure store: next Save conflicts once, injecting the rival's table.
	// On conflict, the store's data becomes rivalData (simulating the rival
	// winning the write race). The retry loop reloads this state.
	store.conflictsLeft = 1
	store.conflictData = rivalData

	// Assign second-node. The first attempt conflicts (rival wins),
	// the retry reloads rival's data (first-node + rival-node),
	// re-applies second-node assignment, and saves successfully.
	_, err = nm.GetNodeIDForNode("second-node")
	if err != nil {
		t.Fatalf("GetNodeIDForNode(second-node) should succeed after retry, got: %v", err)
	}

	// Verify ALL three nodes are persisted: first-node (ours), rival-node
	// (from the competing writer), and second-node (re-applied after conflict).
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load failed: %v", err)
	}
	table, err := UnmarshalNodeMapTable(loaded)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
	}
	if _, found := table.GetNodeIDForNode("first-node"); !found {
		t.Error("first-node not found in persisted table")
	}
	if _, found := table.GetNodeIDForNode("rival-node"); !found {
		t.Error("rival-node not found — competing writer's data was lost after conflict retry")
	}
	if _, found := table.GetNodeIDForNode("second-node"); !found {
		t.Error("second-node not found in persisted table")
	}
}

// failingSaveStore is a NodeMapStore whose Save returns saveErr while it is set.
type failingSaveStore struct {
	mockConflictStore
	saveErr error
}

func (m *failingSaveStore) Save(data []byte) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	return m.mockConflictStore.Save(data)
}

// A refresh that could not be saved leaves a table that is older than the stored map. The
// next Sync or Close must not write it, or a node that registered in between is erased.
func TestNodeManager_FailedRefreshDoesNotOverwriteMap(t *testing.T) {
	for name, saveErr := range map[string]error{
		"all retries conflict": &mockConflictError{msg: "mock write-verify conflict"},
		"write error":          errors.New("mock write error"),
	} {
		t.Run(name, func(t *testing.T) {
			store := &failingSaveStore{}
			newManager := func(nodeName string) *NodeManager {
				nm, err := NewNodeManager(NewMockSBDDevice("", SBD_SLOT_SIZE*10), NodeManagerConfig{
					ClusterName:  "stale-table-test",
					Logger:       logr.Discard(),
					NodeMapStore: store,
				})
				if err != nil {
					t.Fatalf("NewNodeManager failed: %v", err)
				}
				if _, err := nm.GetNodeIDForNode(nodeName); err != nil {
					t.Fatalf("register %s: %v", nodeName, err)
				}
				return nm
			}
			nm := newManager("node-a")

			store.saveErr = saveErr
			if err := nm.atomicUpdateLastSeen("node-a"); err == nil {
				t.Fatal("refresh should fail while the store rejects every save")
			}
			store.saveErr = nil
			newManager("joiner")

			// The periodic loop calls Sync right after a refresh, and shutdown calls Close.
			if err := nm.Sync(); err != nil {
				t.Fatalf("Sync failed: %v", err)
			}
			if err := nm.Close(); err != nil {
				t.Fatalf("Close failed: %v", err)
			}

			table, err := UnmarshalNodeMapTable(store.data)
			if err != nil {
				t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
			}
			if _, found := table.GetNodeIDForNode("joiner"); !found {
				t.Error("joiner was erased from the stored map")
			}
		})
	}
}

// saveHookStore runs onSave after each save, and returns its error.
type saveHookStore struct {
	mockFailStore
	mutex  sync.Mutex // for data, tests read it while a refresh runs
	onSave func(previous []byte) error
}

func (m *saveHookStore) Load() ([]byte, error) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.mockFailStore.Load()
}

func (m *saveHookStore) Save(data []byte) error {
	m.mutex.Lock()
	previous := m.data
	err := m.mockFailStore.Save(data)
	m.mutex.Unlock()
	if err != nil || m.onSave == nil {
		return err
	}
	return m.onSave(previous)
}

func newSaveHookManager(t *testing.T, store *saveHookStore, staleNodeTimeout time.Duration) *NodeManager {
	t.Helper()
	nm, err := NewNodeManager(NewMockSBDDevice("", SBD_SLOT_SIZE*10), NodeManagerConfig{
		ClusterName:      "save-hook-test",
		StaleNodeTimeout: staleNodeTimeout,
		Logger:           logr.Discard(),
		NodeMapStore:     store,
	})
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	for _, name := range []string{"node-a", "node-b"} {
		if _, err := nm.GetNodeIDForNode(name); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	return nm
}

func storedEntries(t *testing.T, store *saveHookStore) map[string]*NodeMapEntry {
	t.Helper()
	data, err := store.Load()
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	table, err := UnmarshalNodeMapTable(data)
	if err != nil {
		t.Fatalf("UnmarshalNodeMapTable failed: %v", err)
	}
	return table.Entries
}

// An assignment that could not be saved must not be remembered. The next call would return a slot
// that other agents do not know, and could give to another node.
func TestNodeManager_FailedAssignmentIsForgotten(t *testing.T) {
	store := &saveHookStore{}
	nm := newSaveHookManager(t, store, 0)
	store.failSave = true
	if _, err := nm.GetNodeIDForNode("node-c"); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := nm.LookupNodeIDForNode("node-c"); err == nil {
		t.Error("found an assignment that was not saved")
	}
	store.failSave = false

	nodeID, err := nm.GetNodeIDForNode("node-c")
	if err != nil {
		t.Fatalf("second attempt failed: %v", err)
	}
	if entry := storedEntries(t, store)["node-c"]; entry == nil || entry.NodeID != nodeID {
		t.Errorf("stored entry = %+v, want node ID %d", entry, nodeID)
	}
}

// Other agents replace the first saves, and build on the last one. The refresh is stored then,
// so it did not fail.
func TestNodeManager_LastRetryFindsRefreshStored(t *testing.T) {
	store := &saveHookStore{}
	nm := newSaveHookManager(t, store, 0)
	before := storedEntries(t, store)["node-a"].LastSeen
	saves := 0
	store.onSave = func(previous []byte) error {
		if saves++; saves < MaxAtomicRetries {
			store.data = previous
		}
		return &mockConflictError{msg: "mock write-verify conflict"}
	}
	if err := nm.atomicUpdateLastSeen("node-a"); err != nil {
		t.Errorf("refresh failed: %v", err)
	}
	if saves != MaxAtomicRetries {
		t.Errorf("saved %d times, want %d", saves, MaxAtomicRetries)
	}
	if !storedEntries(t, store)["node-a"].LastSeen.After(before) {
		t.Error("the refresh is not stored")
	}
}

// The random delay before the first refresh must not make a live node look stale.
func TestNodeManager_FirstRefreshBeforeStale(t *testing.T) {
	const staleNodeTimeout = 40 * time.Second // little more than the sync interval
	for range 50 {                            // the delay is random
		synctest.Test(t, func(t *testing.T) {
			store := &saveHookStore{}
			nm := newSaveHookManager(t, store, staleNodeTimeout)
			nm.SetOwnNodeName("node-a")
			stop := nm.StartPeriodicSync()
			oldest := time.Duration(0)
			for range 120 {
				time.Sleep(time.Second)
				synctest.Wait()
				oldest = max(oldest, time.Since(storedEntries(t, store)["node-a"].LastSeen))
			}
			close(stop)
			time.Sleep(time.Minute) // let a running refresh finish before the simulated clock stops
			if oldest >= staleNodeTimeout {
				t.Errorf("LastSeen was up to %s old, stale after %s", oldest, staleNodeTimeout)
			}
		})
	}
}

// A reload that starts while a slot is being assigned must wait for it, and neither may block
// the other until the file lock times out.
func TestNodeManager_ReloadDuringAssignment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device")
	store := &saveHookStore{}
	nm, err := NewNodeManager(NewMockSBDDevice(path, SBD_SLOT_SIZE*10), NodeManagerConfig{
		ClusterName:        "lock-order-test",
		Logger:             logr.Discard(),
		NodeMapStore:       store,
		FileLockingEnabled: true,
	})
	if err != nil {
		t.Fatalf("NewNodeManager failed: %v", err)
	}
	reloaded := make(chan error, 1)
	store.onSave = func([]byte) error {
		store.onSave = nil
		go func() { reloaded <- nm.ReloadFromDevice() }()
		time.Sleep(150 * time.Millisecond) // the reload waits for the file lock now
		return nil
	}
	if _, err := nm.GetNodeIDForNode("node-a"); err != nil {
		t.Errorf("assignment failed: %v", err)
	}
	if err := <-reloaded; err != nil {
		t.Errorf("reload failed: %v", err)
	}
}
