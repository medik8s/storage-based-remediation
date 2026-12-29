/*
Copyright 2025.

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

// Package sbdprotocol implements node mapping management for SBD devices
package sbdprotocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
)

// Error types for node manager operations
var (
	ErrVersionMismatch    = errors.New("version mismatch during atomic update")
	ErrMaxRetriesExceeded = errors.New("maximum retry attempts exceeded")
)

// Constants for atomic operations
const (
	// MaxAtomicRetries is the maximum number of retries for atomic operations
	MaxAtomicRetries = 5
	// AtomicRetryDelay is the base delay between retries (will be randomized)
	AtomicRetryDelay = 100 * time.Millisecond

	// File locking constants
	// FileLockTimeout is the maximum time to wait for acquiring a file lock
	FileLockTimeout = 5 * time.Second
	// FileLockRetryInterval is the interval between file lock acquisition attempts
	FileLockRetryInterval = 100 * time.Millisecond
)

// PathProvider interface for getting device path (needed for file locking)
type PathProvider interface {
	Path() string
}

// SBDDevice interface for block device operations
type SBDDevice interface {
	io.ReaderAt
	io.WriterAt
	Sync() error
	Close() error
	PathProvider
}

// NodeManager manages node-to-slot mappings with persistence to a separate file
type NodeManager struct {
	device             SBDDevice
	store              NodeMapStore
	nodeMapFilePath    string // Path to the separate node mapping file (used for locking and diagnostics)
	clusterName        string
	table              *NodeMapTable
	hasher             *NodeHasher
	mutex              sync.RWMutex
	dirty              bool
	lastSync           time.Time
	logger             logr.Logger
	syncInterval       time.Duration
	staleNodeTimeout   time.Duration
	fileLockingEnabled bool
	ownNodeName        string // set via SetOwnNodeName; refreshed each sync tick to prevent stale-node eviction
}

// NodeManagerConfig holds configuration for the node manager
type NodeManagerConfig struct {
	ClusterName      string
	SyncInterval     time.Duration
	StaleNodeTimeout time.Duration
	Logger           logr.Logger
	// File locking configuration
	FileLockingEnabled bool
	// NodeMapStore provides the persistence layer for node map data.
	// If nil, a FileNodeMapStore is created using the derived node map path.
	NodeMapStore NodeMapStore
}

// DefaultNodeManagerConfig returns a default configuration
func DefaultNodeManagerConfig() NodeManagerConfig {
	return NodeManagerConfig{
		ClusterName:        "default-cluster",
		SyncInterval:       30 * time.Second,
		StaleNodeTimeout:   10 * time.Minute,
		Logger:             logr.Discard(),
		FileLockingEnabled: true, // Default to enabled
	}
}

// NewNodeManager creates a new node manager with the specified SBD device
func NewNodeManager(device SBDDevice, config NodeManagerConfig) (*NodeManager, error) {
	if device == nil {
		return nil, fmt.Errorf("SBD device cannot be nil")
	}

	if config.ClusterName == "" {
		config.ClusterName = "default-cluster"
	}

	if config.SyncInterval == 0 {
		config.SyncInterval = 30 * time.Second
	}

	if config.StaleNodeTimeout == 0 {
		config.StaleNodeTimeout = 10 * time.Minute
	}

	// Determine the node mapping file path based on the SBD device path
	devicePath := device.Path()
	var nodeMapFilePath string
	if devicePath == "" {
		// If no device path, use a temporary directory for node mapping file
		nodeMapFilePath = fmt.Sprintf("/tmp/sbd-node-map-%s%s", config.ClusterName, SBD_NODE_MAP_FILE_SUFFIX)
	} else {
		nodeMapFilePath = fmt.Sprintf("%s%s", devicePath, SBD_NODE_MAP_FILE_SUFFIX)
	}

	// Use provided store or default to FileNodeMapStore
	store := config.NodeMapStore
	if store == nil {
		store = NewFileNodeMapStore(nodeMapFilePath)
	}

	manager := &NodeManager{
		device:             device,
		store:              store,
		nodeMapFilePath:    nodeMapFilePath,
		clusterName:        config.ClusterName,
		logger:             config.Logger,
		syncInterval:       config.SyncInterval,
		staleNodeTimeout:   config.StaleNodeTimeout,
		hasher:             NewNodeHasher(config.ClusterName),
		fileLockingEnabled: config.FileLockingEnabled,
	}

	// Try to load existing mapping table from file
	if err := manager.loadFromDeviceWithRecovery(); err != nil {
		manager.logger.Info("Failed to load existing node mapping even after recovery, creating new table", "error", err)
		manager.table = NewNodeMapTable(config.ClusterName)
		manager.dirty = true
	}

	return manager, nil
}

// SetOwnNodeName records the name of the local node so that
// StartPeriodicSync can refresh its LastSeen timestamp before
// each stale-node cleanup, preventing live nodes from being evicted.
func (nm *NodeManager) SetOwnNodeName(name string) {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()
	nm.ownNodeName = name
}

// GetNodeIDForNode returns the node ID for a given node name, assigning one if necessary
// This is the main API for obtaining a node's ID for SBD protocol operations
func (nm *NodeManager) GetNodeIDForNode(nodeName string) (uint16, error) {
	nm.mutex.RLock()

	// Check if we already have a node ID assignment
	if nodeID, found := nm.table.GetNodeIDForNode(nodeName); found {
		nm.mutex.RUnlock()
		// Update last seen timestamp atomically
		if err := nm.atomicUpdateLastSeen(nodeName); err != nil {
			nm.logger.Error(err, "Failed to update last seen timestamp atomically", "nodeName", nodeName)
		}
		return nodeID, nil
	}
	nm.mutex.RUnlock()
	return nm.atomicAssignSlot(nodeName)
}

func (nm *NodeManager) LookupNodeIDForNode(nodeName string) (uint16, error) {
	nm.mutex.RLock()

	// Check if we already have a node ID assignment
	if nodeID, found := nm.table.GetNodeIDForNode(nodeName); found {
		nm.mutex.RUnlock()
		return nodeID, nil
	}
	nm.mutex.RUnlock()
	return 0, fmt.Errorf("node %s not found in mapping", nodeName)
}

// atomicAssignSlot assigns a slot using Compare-and-Swap operations
func (nm *NodeManager) atomicAssignSlot(nodeName string) (uint16, error) {
	lockFile, err := nm.acquireDeviceLock()
	if err != nil {
		return 0, fmt.Errorf("failed to acquire device lock: %w", err)
	}
	defer func() { _ = nm.releaseDeviceLock(lockFile) }()

	for attempt := 0; attempt < MaxAtomicRetries; attempt++ {
		// Step 1: Load current state from device with recovery
		table, err := nm.loadForUpdate()
		if err != nil {
			return 0, fmt.Errorf("failed to load node mapping: %w", err)
		}

		// Step 2: Check if node already exists (another node might have assigned it)
		if slot, found := table.GetNodeIDForNode(nodeName); found {
			nm.logger.Info("Node found in mapping during atomic assignment", "nodeName", nodeName, "slotID", slot)
			return slot, nil
		}
		originalVersion := table.Version

		// Step 3: Assign slot locally
		slot, err := table.AssignSlot(nodeName, nm.hasher)
		if err != nil {
			return 0, fmt.Errorf("failed to assign slot for node %s: %w", nodeName, err)
		}

		// Step 4: Attempt atomic write with version check
		if err := nm.atomicSyncToDeviceWithLock(table, originalVersion, lockFile); err != nil {
			if errors.Is(err, ErrVersionMismatch) {
				nm.logger.V(1).Info("Version mismatch during atomic assignment, retrying",
					"nodeName", nodeName,
					"attempt", attempt+1,
					"maxAttempts", MaxAtomicRetries)

				// Add randomized exponential backoff to reduce contention
				baseDelay := AtomicRetryDelay * time.Duration(1<<attempt) // Exponential backoff
				jitter := time.Duration(rand.Intn(int(baseDelay / 2)))    // Add up to 50% jitter
				totalDelay := baseDelay + jitter

				nm.logger.V(2).Info("Retrying with exponential backoff",
					"baseDelay", baseDelay,
					"jitter", jitter,
					"totalDelay", totalDelay)

				time.Sleep(totalDelay)
				continue
			}
			return 0, fmt.Errorf("failed to sync node mapping atomically: %w", err)
		}

		// Success!
		nm.logger.Info("Assigned new slot to node atomically",
			"nodeName", nodeName, "nodeID", slot, "entries", len(table.Entries))
		return slot, nil
	}

	return 0, fmt.Errorf("%w: failed to assign slot for node %s after %d attempts",
		ErrMaxRetriesExceeded, nodeName, MaxAtomicRetries)
}

// atomicUpdateLastSeen updates the last seen timestamp using atomic operations
func (nm *NodeManager) atomicUpdateLastSeen(nodeName string) error {
	var written time.Time // LastSeen of our latest save attempt
	for attempt := 0; ; attempt++ {
		// Step 1: Load current state
		table, err := nm.loadForUpdate()
		if err != nil {
			return fmt.Errorf("failed to load current state: %w", err)
		}
		// A conflict only says that another agent saved after us. If it built on our save, the
		// stored map already holds our timestamp. Saving again would then supersede that agent's
		// save, and the two could keep doing this to each other until both run out of retries.
		if entry, found := table.Entries[nodeName]; found && attempt > 0 && !entry.LastSeen.Before(written) {
			return nil
		}
		if attempt == MaxAtomicRetries {
			return fmt.Errorf("%w: failed to update last seen for node %s", ErrMaxRetriesExceeded, nodeName)
		}
		originalVersion := table.Version

		// Step 2: Update timestamp locally
		if err := table.UpdateLastSeen(nodeName); err != nil {
			return err
		}
		written = table.Entries[nodeName].LastSeen

		// Step 3: Attempt atomic write
		if err := nm.atomicSyncToDevice(table, originalVersion); err != nil {
			if errors.Is(err, ErrVersionMismatch) {
				time.Sleep(AtomicRetryDelay)
				continue
			}
			return fmt.Errorf("failed to sync timestamp update atomically: %w", err)
		}

		return nil
	}
}

// GetNodeForNodeID returns the node name for a given slot ID
func (nm *NodeManager) GetNodeForNodeID(slotID uint16) (string, bool) {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	return nm.table.GetNodeForNodeID(slotID)
}

// GetActiveNodes returns a list of nodes that have been seen recently
func (nm *NodeManager) GetActiveNodes() []string {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	return nm.table.GetActiveNodes(nm.staleNodeTimeout)
}

// GetStats returns statistics about the node mapping
func (nm *NodeManager) GetStats() map[string]interface{} {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	stats := nm.table.GetStats()
	stats["last_sync"] = nm.lastSync
	stats["sync_interval"] = nm.syncInterval
	stats["stale_timeout"] = nm.staleNodeTimeout
	stats["node_map_file"] = nm.nodeMapFilePath

	return stats
}

// Sync forces an immediate synchronization of the mapping table to the SBD device
func (nm *NodeManager) Sync() error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	return nm.syncToDevice()
}

// ReloadFromDevice forces a reload of the node mapping table from the device
func (nm *NodeManager) ReloadFromDevice() error {
	// Use coordinated read with file locking to prevent reading during writes.
	// The mutex comes after the file lock, as in atomicAssignSlot. The other way round, both could wait
	// for each other until the file lock times out.
	return nm.ReadWithLock("reload node mapping", func() error {
		nm.mutex.Lock()
		defer nm.mutex.Unlock()
		return nm.loadFromDeviceWithRecovery()
	})
}

// CleanupStaleNodes removes nodes that haven't been seen for the configured timeout
func (nm *NodeManager) CleanupStaleNodes() ([]string, error) {
	for attempt := 0; attempt < MaxAtomicRetries; attempt++ {
		// Step 1: Load current state from device with recovery
		table, err := nm.loadForUpdate()
		if err != nil {
			return nil, fmt.Errorf("failed to load current state for cleanup: %w", err)
		}
		originalVersion := table.Version

		// Step 2: Clean up stale nodes locally
		removedNodes := table.CleanupStaleNodes(nm.staleNodeTimeout)
		if len(removedNodes) == 0 {
			// No nodes to clean up
			return removedNodes, nil
		}

		// Step 3: Attempt atomic write
		if err := nm.atomicSyncToDevice(table, originalVersion); err != nil {
			if errors.Is(err, ErrVersionMismatch) {
				nm.logger.V(1).Info("Version mismatch during cleanup, retrying",
					"attempt", attempt+1,
					"maxAttempts", MaxAtomicRetries,
					"removedNodes", removedNodes)
				time.Sleep(AtomicRetryDelay)
				continue
			}
			return nil, fmt.Errorf("failed to sync after cleanup atomically: %w", err)
		}

		// Success!
		nm.logger.Info("Cleaned up stale nodes atomically", "count", len(removedNodes), "nodes", removedNodes)
		return removedNodes, nil
	}

	return nil, fmt.Errorf("%w: failed to cleanup stale nodes after %d attempts", ErrMaxRetriesExceeded, MaxAtomicRetries)
}

// StartPeriodicSync starts a background goroutine that periodically syncs and cleans up
func (nm *NodeManager) StartPeriodicSync() chan struct{} {
	stopChan := make(chan struct{})

	go func() {
		// Agents that a rollout starts together would otherwise write the shared map at the
		// same moment in every interval, and use up their retries against each other. The first
		// refresh comes right after the delay, so it is never later than without the delay.
		firstTick := min(nm.syncInterval, nm.staleNodeTimeout/2)
		select {
		case <-stopChan:
			return
		case <-time.After(time.Duration(rand.Int63n(int64(firstTick)))):
		}
		nm.refreshOwnLastSeen()

		ticker := time.NewTicker(nm.syncInterval)
		defer ticker.Stop()

		cleanupTicker := time.NewTicker(nm.staleNodeTimeout / 2) // Cleanup twice as often as stale timeout
		defer cleanupTicker.Stop()

		for {
			select {
			case <-stopChan:
				nm.logger.Info("Stopping periodic sync")
				return
			case <-ticker.C:
				nm.refreshOwnLastSeen()
				if err := nm.Sync(); err != nil {
					nm.logger.Error(err, "Periodic sync failed")
				}
			case <-cleanupTicker.C:
				nm.refreshOwnLastSeen()
				if _, err := nm.CleanupStaleNodes(); err != nil {
					nm.logger.Error(err, "Periodic cleanup failed")
				}
			}
		}
	}()

	nm.logger.Info("Started periodic sync", "syncInterval", nm.syncInterval, "staleTimeout", nm.staleNodeTimeout)
	return stopChan
}

// refreshOwnLastSeen updates the local node's LastSeen timestamp on
// the shared device so that CleanupStaleNodes never evicts a live agent.
func (nm *NodeManager) refreshOwnLastSeen() {
	nm.mutex.RLock()
	name := nm.ownNodeName
	nm.mutex.RUnlock()

	if name == "" {
		return
	}
	if err := nm.atomicUpdateLastSeen(name); err != nil {
		nm.logger.Error(err, "Failed to refresh own node LastSeen", "nodeName", name)
	}
}

// loadFromDevice loads the node mapping table from the separate node mapping file
func (nm *NodeManager) loadFromDevice() error {
	// Read from the node map store
	data, err := nm.store.Load()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("node mapping does not exist (store %T)", nm.store)
		}
		return fmt.Errorf("failed to read node mapping via %T: %w", nm.store, err)
	}

	// Unmarshal the data
	table, err := UnmarshalNodeMapTable(data)
	if err != nil {
		return fmt.Errorf("failed to unmarshal node mapping table from %T: %w", nm.store, err)
	}

	// Verify cluster name matches
	if table.ClusterName != nm.clusterName {
		return fmt.Errorf("cluster name mismatch: expected %s, got %s", nm.clusterName, table.ClusterName)
	}

	nm.table = table
	nm.lastSync = time.Now()
	nm.dirty = false

	nm.logger.Info("Loaded node mapping from store",
		"nodeCount", len(table.Entries),
		"clusterName", table.ClusterName,
		"lastUpdate", table.LastUpdate,
		"storeType", fmt.Sprintf("%T", nm.store))

	return nil
}

// loadFromDeviceWithRecovery attempts to load the node mapping table with recovery strategies
func (nm *NodeManager) loadFromDeviceWithRecovery() error {
	// First, try the normal load process
	if err := nm.loadFromDevice(); err != nil {
		nm.logger.Info("Primary load failed, attempting recovery", "error", err)

		// Attempt recovery strategies
		if recoveryErr := nm.attemptTableRecovery(err); recoveryErr != nil {
			nm.logger.Error(recoveryErr, "All recovery attempts failed, creating new table")

			// Last resort: create a new clean table
			nm.table = NewNodeMapTable(nm.clusterName)
			nm.dirty = true

			// Try to immediately sync the new table to clear corruption
			if syncErr := nm.syncToDevice(); syncErr != nil {
				nm.logger.Error(syncErr, "Failed to sync new clean table")
				return fmt.Errorf("failed to create clean table after corruption: %w", syncErr)
			}

			nm.logger.Info("Created new clean node mapping table to replace corrupted data",
				"clusterName", nm.clusterName)
			return nil
		}
	}

	return nil
}

// attemptTableRecovery tries multiple strategies to recover from corruption
func (nm *NodeManager) attemptTableRecovery(originalErr error) error {
	nm.logger.Info("Attempting node mapping table recovery", "originalError", originalErr)

	// Strategy 1: Check if corruption is due to partial write (try reading multiple times)
	if err := nm.retryLoadWithDelay(); err == nil {
		nm.logger.Info("Recovery successful: corruption was due to timing/partial write")
		return nil
	}

	// Strategy 2: Try to read raw data and diagnose corruption
	if err := nm.diagnoseAndFixCorruption(); err == nil {
		nm.logger.Info("Recovery successful: corruption was detected and fixed")
		return nil
	}

	// Strategy 3: Clear the corrupted slot and start fresh
	if err := nm.clearCorruptedSlot(); err == nil {
		nm.logger.Info("Recovery successful: cleared corrupted slot and created new table")
		return nil
	}

	return fmt.Errorf("all recovery strategies failed")
}

// retryLoadWithDelay attempts to load the table multiple times with delays
func (nm *NodeManager) retryLoadWithDelay() error {
	for attempt := 1; attempt <= 3; attempt++ {
		nm.logger.V(1).Info("Retry attempt to load node mapping", "attempt", attempt)

		// Add delay to allow any concurrent writes to complete
		time.Sleep(time.Duration(attempt*100) * time.Millisecond)

		if err := nm.loadFromDevice(); err == nil {
			nm.logger.Info("Retry load successful", "attempt", attempt)
			return nil
		} else {
			nm.logger.V(1).Info("Retry load failed", "attempt", attempt, "error", err)
		}
	}

	return fmt.Errorf("all retry attempts failed")
}

// diagnoseAndFixCorruption attempts to diagnose and fix specific corruption patterns
func (nm *NodeManager) diagnoseAndFixCorruption() error {
	// Read the raw data for analysis
	fileData, err := nm.store.Load()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			nm.logger.Info("Corruption diagnosis: no node mapping found, creating new table")
			nm.table = NewNodeMapTable(nm.clusterName)
			nm.dirty = true
			return nil
		}
		return fmt.Errorf("failed to read node mapping via %T for diagnosis: %w", nm.store, err)
	}

	// Check if it's completely empty
	if len(fileData) == 0 {
		nm.logger.Info("Corruption diagnosis: file is empty, creating new table")
		nm.table = NewNodeMapTable(nm.clusterName)
		nm.dirty = true
		return nil
	}

	// Check if we have at least a checksum
	if len(fileData) >= 4 {
		expectedChecksum := binary.LittleEndian.Uint32(fileData[:4])
		jsonData := fileData[4:]

		// Files don't have null padding like slots, so use full JSON data
		if len(jsonData) > 0 {
			actualChecksum := crc32.ChecksumIEEE(jsonData)

			nm.logger.Info("Corruption diagnosis details",
				"expectedChecksum", fmt.Sprintf("0x%08x", expectedChecksum),
				"actualChecksum", fmt.Sprintf("0x%08x", actualChecksum),
				"jsonDataLength", len(jsonData),
				"checksumMatch", expectedChecksum == actualChecksum)

			// If checksums match, try to unmarshal
			if expectedChecksum == actualChecksum {
				nm.logger.Info("Attempting to unmarshal with file data")

				// Try to unmarshal the data
				table, err := UnmarshalNodeMapTable(fileData)
				if err == nil {
					nm.logger.Info("Successfully recovered table from file",
						"nodeCount", len(table.Entries),
						"clusterName", table.ClusterName)

					// Verify cluster name matches
					if table.ClusterName == nm.clusterName {
						nm.table = table
						nm.lastSync = time.Now()
						nm.dirty = false
						return nil
					} else {
						nm.logger.Info("Recovered table has wrong cluster name",
							"expected", nm.clusterName, "actual", table.ClusterName)
					}
				}
			}
		}
	}

	return fmt.Errorf("unable to diagnose or fix corruption")
}

// clearCorruptedSlot clears the corrupted slot and creates a new table
func (nm *NodeManager) clearCorruptedSlot() error {
	nm.logger.Info("Clearing corrupted node mapping slot")

	// Acquire lock to prevent interference
	lockFile, err := nm.acquireDeviceLock()
	if err != nil {
		return fmt.Errorf("failed to acquire lock for slot clearing: %w", err)
	}
	defer func() { _ = nm.releaseDeviceLock(lockFile) }()

	// Create new table and save it immediately to replace corrupted data
	nm.table = NewNodeMapTable(nm.clusterName)
	data, err := nm.table.Marshal()
	if err != nil {
		return fmt.Errorf("failed to marshal new table: %w", err)
	}
	if err := nm.store.Save(data); err != nil {
		return fmt.Errorf("failed to save new table to replace corrupted data: %w", err)
	}
	nm.dirty = false

	nm.logger.Info("Successfully cleared corrupted slot and created new table")
	return nil
}

// syncToDevice writes the node mapping table to the SBD device.
// If the store returns a write-verify conflict (e.g. BlockNodeMapStore),
// syncToDevice reloads the device state and returns nil — the caller's
// local changes (typically timestamp updates) will be re-applied on the
// next sync cycle.
func (nm *NodeManager) syncToDevice() error {
	if !nm.dirty {
		return nil // Nothing to sync
	}

	// Marshal the table
	data, err := nm.table.Marshal()
	if err != nil {
		return fmt.Errorf("failed to marshal node mapping table: %w", err)
	}

	if err := nm.store.Save(data); err != nil {
		if isSaveConflict(err) {
			nm.logger.Info("Write-verify conflict in syncToDevice, reloading device state", "error", err)
			if loadErr := nm.loadFromDeviceWithRecovery(); loadErr != nil {
				return fmt.Errorf("failed to reload after write conflict: %w", loadErr)
			}
			return nil
		}
		return fmt.Errorf("failed to save node mapping: %w", err)
	}

	nm.lastSync = time.Now()
	nm.dirty = false

	nm.logger.V(1).Info("Synced node mapping to device",
		"dataSize", len(data),
		"nodeCount", len(nm.table.Entries))

	return nil
}

// isSaveConflict reports whether err is a storage-level write-verify conflict.
// Uses duck-typing to avoid importing the blockformat package (which would
// create a circular dependency via test imports).
func isSaveConflict(err error) bool {
	type conflictChecker interface {
		IsConflict() bool
	}
	var ce conflictChecker
	return errors.As(err, &ce) && ce.IsConflict()
}

// IsEmptySlot reports whether the slot data is all zeros or uninitialized.
func IsEmptySlot(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

// Close closes the node manager and syncs any pending changes
func (nm *NodeManager) Close() error {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	// Sync any pending changes
	if nm.dirty {
		if err := nm.syncToDevice(); err != nil {
			nm.logger.Error(err, "Failed to sync during close")
			return err
		}
	}

	nm.logger.Info("Node manager closed")
	return nil
}

// ValidateIntegrity checks the integrity of the node mapping
func (nm *NodeManager) ValidateIntegrity() error {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()

	// Check for duplicate slots
	slotCount := make(map[uint16]int)
	for _, entry := range nm.table.Entries {
		slotCount[entry.NodeID]++
	}

	for nodeID, count := range slotCount {
		if count > 1 {
			return fmt.Errorf("duplicate slot assignment detected: slot %d assigned to %d nodes", nodeID, count)
		}
	}

	// Check for orphaned slots in SlotUsage
	for nodeID, nodeName := range nm.table.NodeUsage {
		if entry, exists := nm.table.Entries[nodeName]; !exists {
			return fmt.Errorf("orphaned slot usage: slot %d points to non-existent node %s", nodeID, nodeName)
		} else if entry.NodeID != nodeID {
			return fmt.Errorf("slot usage mismatch: slot %d points to node %s, but node has slot %d",
				nodeID, nodeName, entry.NodeID)
		}
	}

	// Check for orphaned entries
	for nodeName, entry := range nm.table.Entries {
		if usedNode, exists := nm.table.NodeUsage[entry.NodeID]; !exists {
			return fmt.Errorf("orphaned entry: node %s has slot %d, but slot is not in usage map",
				nodeName, entry.NodeID)
		} else if usedNode != nodeName {
			return fmt.Errorf("entry mismatch: node %s has slot %d, but slot is assigned to %s",
				nodeName, entry.NodeID, usedNode)
		}
	}

	return nil
}

// GetClusterName returns the cluster name
func (nm *NodeManager) GetClusterName() string {
	return nm.clusterName
}

// IsDirty returns whether the mapping table has unsaved changes
func (nm *NodeManager) IsDirty() bool {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()
	return nm.dirty
}

// GetLastSync returns the timestamp of the last successful sync
func (nm *NodeManager) GetLastSync() time.Time {
	nm.mutex.RLock()
	defer nm.mutex.RUnlock()
	return nm.lastSync
}

// loadForUpdate loads the stored table and returns a private copy of it to change. The table that others
// see keeps the stored state until atomicSyncToDevice has saved the copy. A change that could not be
// saved is therefore neither seen nor written later, over nodes that were added in the meantime.
func (nm *NodeManager) loadForUpdate() (*NodeMapTable, error) {
	nm.mutex.Lock()
	defer nm.mutex.Unlock()

	if err := nm.loadFromDeviceWithRecovery(); err != nil {
		return nil, err
	}
	nm.dirty = false // an empty table that the recovery made is saved with the change
	data, err := nm.table.Marshal()
	if err != nil {
		return nil, err
	}
	return UnmarshalNodeMapTable(data)
}

// atomicSyncToDevice writes a table from loadForUpdate to the SBD device with version checking
// This implements Compare-and-Swap semantics to prevent race conditions
func (nm *NodeManager) atomicSyncToDevice(table *NodeMapTable, expectedVersion uint64) error {
	return nm.atomicSyncToDeviceWithLock(table, expectedVersion, nil)
}

// atomicSyncToDeviceWithLock writes a table from loadForUpdate to the SBD device with version checking
// using an optional existing lockFile. If lockFile is nil, a new lock will be acquired.
// This implements Compare-and-Swap semantics to prevent race conditions
func (nm *NodeManager) atomicSyncToDeviceWithLock(
	table *NodeMapTable, expectedVersion uint64, lockFile *os.File,
) error {
	// Marshal the table
	data, err := table.Marshal()
	if err != nil {
		return fmt.Errorf("failed to marshal node mapping table: %w", err)
	}

	// Note: No size limit check needed for file-based storage (files can grow beyond slot size)

	// Use advisory locking to prevent concurrent physical writes
	// This prevents data corruption when multiple nodes write to slot 0 simultaneously
	if lockFile == nil {
		// No existing lock provided, acquire a new one
		lockFile, err = nm.acquireDeviceLock()
		if err != nil {
			return fmt.Errorf("failed to acquire device lock: %w", err)
		}

		defer func() {
			if unlockErr := nm.releaseDeviceLock(lockFile); unlockErr != nil {
				nm.logger.Error(unlockErr, "Failed to release device lock")
			}
		}()
	}

	// Read current version from store to check for conflicts
	// This read happens under the same lock as the write to prevent race conditions
	currentFileData, err := nm.store.Load()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to read current node mapping for version check: %w", err)
	}

	// Check if data exists and has content (not first time write)
	if err == nil && len(currentFileData) > 0 {
		// Parse current version
		currentTable, err := UnmarshalNodeMapTable(currentFileData)
		if err != nil {
			// If we can't parse the current data, it might be corrupted
			// This could happen if we're reading during another node's write
			nm.logger.Info("Warning: failed to parse current node mapping during version check",
				"error", err,
				"expectedVersion", expectedVersion,
				"attempting", "corruption recovery")

			// Try a brief retry in case we caught a write in progress
			time.Sleep(50 * time.Millisecond)

			// Re-read and try again
			retryData, retryErr := nm.store.Load()
			if retryErr == nil && len(retryData) > 0 {
				currentFileData = retryData
				currentTable, err = UnmarshalNodeMapTable(retryData)
				if err != nil {
					nm.logger.Info("Corruption persists after retry, proceeding with write to clear it", "error", err)
					// Proceed with write to potentially fix corruption
				}
			}
		}

		// If we successfully parsed the table, check version
		if err == nil && currentTable != nil {
			if currentTable.Version != expectedVersion {
				nm.logger.V(1).Info("Version mismatch detected",
					"expectedVersion", expectedVersion,
					"currentVersion", currentTable.Version,
					"clusterName", currentTable.ClusterName)
				return ErrVersionMismatch
			}
		}
	}

	if store, ok := nm.store.(conditionalStore); ok {
		err = store.SaveOver(currentFileData, data) // another agent may have saved since the check above
	} else {
		err = nm.store.Save(data)
	}
	if err != nil {
		if isSaveConflict(err) {
			nm.logger.V(1).Info("Write-verify conflict during atomic save, treating as version mismatch", "error", err)
			return ErrVersionMismatch
		}
		return fmt.Errorf("failed to save node mapping: %w", err)
	}

	nm.mutex.Lock()
	if table.Version >= nm.table.Version { // a reload may have read a newer one already
		nm.table = table
	}
	nm.lastSync = time.Now()
	nm.mutex.Unlock()

	nm.logger.V(1).Info("Synced node mapping to device atomically",
		"dataSize", len(data),
		"nodeCount", len(table.Entries),
		"version", table.Version)

	return nil
}

// applyJitterDelay applies a randomized delay with the specified maximum duration and logs the action
func (nm *NodeManager) applyJitterDelay(maxDelayMs int, reason string) {
	jitter := time.Duration(rand.Intn(maxDelayMs)) * time.Millisecond
	time.Sleep(jitter)
	nm.logger.V(2).Info("Applied jitter delay for coordination",
		"jitter", jitter,
		"reason", reason)
}

// acquireDeviceLock attempts to acquire an exclusive file lock on the node mapping file
// This prevents concurrent writes to the node mapping file which can cause corruption
func (nm *NodeManager) acquireDeviceLock() (*os.File, error) {
	// Check if file locking is disabled - use jitter-only coordination
	if !nm.fileLockingEnabled {
		nm.applyJitterDelay(100, "file locking disabled")
		return nil, nil // No lock file when using jitter-only approach
	}

	// File locking is enabled - proceed with file locking on the node mapping file
	// Add small jitter before lock acquisition to reduce contention during cluster events
	nm.applyJitterDelay(50, "reducing file lock contention")

	nm.logger.V(1).Info("Attempting to acquire file lock on node mapping file", "filePath", nm.nodeMapFilePath)

	// Ensure the directory exists
	if err := os.MkdirAll(filepath.Dir(nm.nodeMapFilePath), 0755); err != nil {
		return nil, fmt.Errorf("failed to create directory for node mapping file: %w", err)
	}

	// Open/create the node mapping file directly for locking
	lockFile, err := os.OpenFile(nm.nodeMapFilePath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open node mapping file for locking %s: %w", nm.nodeMapFilePath, err)
	}

	// Try to acquire an exclusive lock with timeout
	lockCtx, cancel := context.WithTimeout(context.Background(), FileLockTimeout)
	defer cancel()

	lockAcquired := make(chan error, 1)
	go func() {
		err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX)
		lockAcquired <- err
	}()

	select {
	case err := <-lockAcquired:
		if err != nil {
			_ = lockFile.Close()
			return nil, fmt.Errorf("failed to acquire file lock: %w", err)
		}
		nm.logger.V(1).Info("Successfully acquired file lock on node mapping file", "filePath", nm.nodeMapFilePath)
		return lockFile, nil

	case <-lockCtx.Done():
		// Timeout occurred, try to close the file and return error
		_ = lockFile.Close()
		return nil, fmt.Errorf("timeout waiting for file lock on node mapping file after %v", FileLockTimeout)
	}
}

// releaseDeviceLock releases the file lock by closing the file handle
func (nm *NodeManager) releaseDeviceLock(lockFile *os.File) error {
	if lockFile == nil {
		// No lock was acquired (either jitter approach or no device path)
		return nil
	}

	devicePath := nm.device.Path()
	nm.logger.V(1).Info("Releasing file lock on SBD device", "devicePath", devicePath)
	if err := lockFile.Close(); err != nil {
		return fmt.Errorf("failed to release file lock on %s: %w", devicePath, err)
	}
	return nil
}

// WriteWithLock executes a write operation using the configured coordination strategy.
// When file locking is enabled and a device path is available, it uses POSIX file locking.
// When file locking is disabled or no device path is available, it uses randomized jitter
// to reduce write contention between nodes.
func (nm *NodeManager) WriteWithLock(operation string, fn func() error) error {
	lockFile, err := nm.acquireDeviceLock()
	if err != nil {
		return fmt.Errorf("failed to acquire device coordination for %s: %w", operation, err)
	}
	defer func() {
		if unlockErr := nm.releaseDeviceLock(lockFile); unlockErr != nil {
			nm.logger.Error(unlockErr, "Failed to release device coordination", "operation", operation)
		}
	}()

	if nm.fileLockingEnabled && lockFile != nil {
		nm.logger.V(1).Info("Executing operation with file lock",
			"operation", operation,
			"lockingEnabled", nm.fileLockingEnabled,
			"devicePath", nm.device.Path())
	} else {
		nm.logger.V(1).Info("Executing operation with jitter coordination",
			"operation", operation,
			"lockingEnabled", nm.fileLockingEnabled)
	}

	return fn()
}

// IsFileLockingEnabled returns whether file locking is enabled
func (nm *NodeManager) IsFileLockingEnabled() bool {
	return nm.fileLockingEnabled
}

// GetCoordinationStrategy returns a string describing the coordination strategy being used
func (nm *NodeManager) GetCoordinationStrategy() string {
	if nm.fileLockingEnabled {
		devicePath := nm.device.Path()
		if devicePath != "" {
			return "file-locking"
		}
		return "jitter-fallback" // File locking enabled but no device path
	}
	return "jitter-only"
}

// ReadWithLock executes a read operation using the same coordination strategy as writes.
// This ensures reads don't happen while writes are in progress, preventing corruption.
func (nm *NodeManager) ReadWithLock(operation string, fn func() error) error {
	lockFile, err := nm.acquireDeviceLock()
	if err != nil {
		return fmt.Errorf("failed to acquire device coordination for read %s: %w", operation, err)
	}
	defer func() {
		if unlockErr := nm.releaseDeviceLock(lockFile); unlockErr != nil {
			nm.logger.Error(unlockErr, "Failed to release device coordination", "operation", operation)
		}
	}()

	if nm.fileLockingEnabled && lockFile != nil {
		nm.logger.V(1).Info("Executing read operation with file lock",
			"operation", operation,
			"lockingEnabled", nm.fileLockingEnabled,
			"devicePath", nm.device.Path())
	} else {
		nm.logger.V(1).Info("Executing read operation with jitter coordination",
			"operation", operation,
			"lockingEnabled", nm.fileLockingEnabled)
	}

	return fn()
}
