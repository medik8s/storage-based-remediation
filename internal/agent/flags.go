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

package agent

// SBR Agent command line flag constants
// These constants define the command line flags accepted by the sbr-agent.
// They are shared between the agent implementation and the controller
// to ensure consistency and prevent mismatches.
const (
	// FlagWatchdogPath specifies the path to the watchdog device
	FlagWatchdogPath = "watchdog-path"

	// FlagSBRDevice specifies the path to the SBR block device
	FlagSBRDevice = "sbr-device"

	// FlagSBRFileLocking enables file locking for SBR device operations
	FlagSBRFileLocking = "sbr-file-locking"

	// FlagNodeName specifies the name of this Kubernetes node
	FlagNodeName = "node-name"

	// FlagClusterName specifies the name of the cluster for node mapping
	FlagClusterName = "cluster-name"

	// FlagNodeID specifies the unique numeric ID for this node (deprecated)
	FlagNodeID = "node-id"

	// FlagSBRTimeoutSeconds specifies the SBR timeout in seconds
	FlagSBRTimeoutSeconds = "sbr-timeout-seconds"

	// FlagSBRUpdateInterval specifies the interval for updating SBR device with node status
	FlagSBRUpdateInterval = "sbr-update-interval"

	// FlagPeerCheckInterval specifies the interval for checking peer heartbeats
	FlagPeerCheckInterval = "peer-check-interval"
	// The future per-node agent and existing shared agents use the same I/O timeout flag name.
	FlagIOTimeout = "io-timeout"

	// FlagMaxConsecutiveFailures caps consecutive failures before self-fence and peer timing.
	FlagMaxConsecutiveFailures = "max-consecutive-failures"

	// FlagLogLevel specifies the log level (debug, info, warn, error)
	FlagLogLevel = "log-level"

	// FlagRebootMethod specifies the method to use for self-fencing
	FlagRebootMethod = "reboot-method"

	// FlagMetricsPort specifies the port for Prometheus metrics endpoint
	FlagMetricsPort = "metrics-port"

	// FlagStaleNodeTimeout specifies the timeout for considering nodes stale
	FlagStaleNodeTimeout = "stale-node-timeout"

	// FlagDetectOnlyMode disables remediation: watchdog is disarmed, no self-fence
	FlagDetectOnlyMode = "detect-only-mode"

	// FlagSBRConfigName specifies the name of the StorageBasedRemediationConfig CR that owns
	// this agent. The controller passes this explicitly via the DaemonSet pod spec so the agent
	// does not have to discover it by listing config objects in its namespace.
	FlagSBRConfigName = "sbr-config-name"

	// FlagJournalEnabled enables the node-local host-state journal. The controller
	// derives it from the configuration's IsJournalEnabled(); the agent obeys the
	// flag and keeps no volume-mode logic of its own.
	FlagJournalEnabled = "journal-enabled"

	// FlagBootUnitEnabled enables installing and gating the pre-kubelet boot unit.
	// It implies FlagJournalEnabled: the unit's arming tiers read the journal.
	FlagBootUnitEnabled = "boot-unit-enabled"
	FlagBootUnitTimeout = "boot-unit-timeout"

	// FlagAutonomousRebootRecoveryPeriod specifies how long this node's storage
	// must stay healthy before the agent releases the boot unit's cordon when
	// no remediation CR ever claimed the node. The controller derives it from
	// the configuration; the default matches the API default (5 minutes).
	FlagAutonomousRebootRecoveryPeriod = "autonomous-reboot-recovery-period"

	// FlagTotalOutageGracePeriod specifies how long the combined
	// storage-plus-API outage must persist - storage unhealthy AND the API
	// unreachable together - before the BlockPerNode agent may commit an
	// autonomous reset (design 5.6). The controller derives it from the
	// configuration's totalOutageGracePeriod; the default matches the API
	// default (60 seconds).
	FlagTotalOutageGracePeriod = "total-outage-grace-period"

	// FlagBlockPerNode selects the private per-node probe runtime. It is not
	// valid for shared Filesystem or shared Block configurations.
	FlagBlockPerNode = "block-per-node"

	// FlagWatchdogTestOnly permits a non-watchdog character device for tests.
	// The production DaemonSet never sets it.
	FlagWatchdogTestOnly = "watchdog-test-only"

	// FlagInit runs block device initialization (write superblock) and exits.
	FlagInit = "init"
)

// Default values for SBR Agent flags
// These constants define the default values used by the sbr-agent
const (
	// DefaultWatchdogPath is the default path to the watchdog device
	DefaultWatchdogPath = "/dev/watchdog"

	// DefaultSBRDevice is the default SBR device path (empty means no SBR device)
	DefaultSBRDevice = ""

	// DefaultSBRFileLocking is the default SBR file locking setting
	DefaultSBRFileLocking = true

	// DefaultNodeName is the default node name (empty means get from environment)
	DefaultNodeName = ""

	// DefaultClusterName is the default cluster name
	DefaultClusterName = "default-cluster"

	// DefaultNodeID is the default node ID (0 means use hash-based mapping)
	DefaultNodeID = 0

	// DefaultSBRTimeoutSeconds is the default SBR timeout in seconds
	DefaultSBRTimeoutSeconds = 30

	// DefaultSBRUpdateInterval is the default SBR update interval
	DefaultSBRUpdateInterval = "5s"

	// DefaultPeerCheckInterval is the default peer check interval
	DefaultPeerCheckInterval = "5s"

	// DefaultMaxConsecutiveFailures is the default max consecutive failures when the flag is omitted.
	DefaultMaxConsecutiveFailures = 7

	// DefaultLogLevel is the default log level
	DefaultLogLevel = "info"

	// DefaultRebootMethod is the default reboot method
	DefaultRebootMethod = "systemctl-reboot"

	// DefaultMetricsPort is the default metrics port
	DefaultMetricsPort = 8082

	// DefaultStaleNodeTimeout is the default stale node timeout
	DefaultStaleNodeTimeout = "1h"

	// DefaultSBRConfigName is the default StorageBasedRemediationConfig name (empty means the
	// agent falls back to discovering it by listing config objects in its namespace)
	DefaultSBRConfigName = ""
)

// Shared storage constants
const (
	// SharedStorageSBRDeviceFile is the filename for the SBR device within shared storage
	SharedStorageSBRDeviceFile = "sbr-device"

	// SharedStorageFenceDeviceFile is the filename for the fence device within shared storage
	SharedStorageFenceDeviceSuffix = "-fence"

	// SharedStorageNodeMappingFile is the filename for the node mapping within shared storage
	SharedStorageNodeMappingSuffix = "-nodemap"

	// SharedStorageSBRDeviceDirectory is the directory for the SBR device within shared storage
	SharedStorageSBRDeviceDirectory = "/dev/sbr"

	// SharedStorageBlockDevicePath is the device path where a raw block PVC is exposed in the container.
	// Used as volumeDevices[].devicePath for block mode PVCs.
	// This path must NOT be under /dev to avoid being shadowed by the host /dev hostPath mount.
	SharedStorageBlockDevicePath = "/sbr-block"
)
