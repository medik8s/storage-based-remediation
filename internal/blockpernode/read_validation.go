package blockpernode

import (
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const StorageReadValidated corev1.PodConditionType = "SBRStorageReadValidated"

const (
	RawReadSucceeded    = "RawReadSucceeded"
	RawReadFailed       = "RawReadFailed"
	RawReadReceiptLimit = 4096
)

// ErrHeartbeatDecode marks a complete block read whose heartbeat could not be decoded.
var ErrHeartbeatDecode = errors.New("probe heartbeat decode failed")

// RawReadReceipt identifies the probe and class used in one watcher read.
type RawReadReceipt struct {
	ConfigurationUID types.UID `json:"configurationUID"`
	StorageClassName string    `json:"storageClassName"`
	StorageClassUID  types.UID `json:"storageClassUID"`
	TargetNodeName   string    `json:"targetNodeName"`
	TargetNodeUID    types.UID `json:"targetNodeUID"`
	ClaimName        string    `json:"claimName"`
	ClaimUID         types.UID `json:"claimUID"`
}
