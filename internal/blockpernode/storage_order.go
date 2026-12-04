package blockpernode

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// StorageOrderAnnotation is the Node metadata key both publishers update with their storage condition.
const StorageOrderAnnotation = "sbr.medik8s.io/storage-order"

// ProbeWriter binds the future agent process to the exact Node, configuration, Pod and claim monitored by the watcher.
type ProbeWriter struct {
	NodeUID     types.UID `json:"nodeUID"`
	ConfigUID   types.UID `json:"configUID"`
	AgentPodUID types.UID `json:"agentPodUID"`
	ClaimUID    types.UID `json:"pvcUID"`
	sbdprotocol.Producer
}

func (w ProbeWriter) matches(a HeartbeatAssignment) bool {
	return w.Producer.Valid() && w.NodeUID == a.NodeUID && w.ConfigUID == a.ConfigUID &&
		w.AgentPodUID != "" && w.AgentPodUID == a.AgentPodUID && w.ClaimUID != "" && w.ClaimUID == a.ClaimUID
}

// StorageOrder records the failure revision for the watcher and future agent.
// Both compare sequence numbers only within the process that submitted the probe.
type StorageOrder struct {
	Writer            ProbeWriter          `json:"writer"`
	FailureRevision   string               `json:"failureRevision"`
	FailureProducer   sbdprotocol.Producer `json:"failureProducer"`
	FailureSequence   uint64               `json:"failureSequence"`
	CompletedSequence uint64               `json:"completedSequence"`
}

func CurrentOrder(node *corev1.Node) (StorageOrder, bool) {
	var order StorageOrder
	if node == nil || json.Unmarshal([]byte(node.Annotations[StorageOrderAnnotation]), &order) != nil {
		return order, false
	}
	return order, order.FailureRevision != "" && order.Writer.matches(AssignedProbe(node))
}

// RegisterWriter lets the future agent identify its process before the watcher accepts its first probe.
// The Node version also guards against Pod or PVC replacement during startup.
func RegisterWriter(ctx context.Context, c client.Client, node *corev1.Node, owner ConfigurationOwner, podUID types.UID, producer sbdprotocol.Producer) (ProbeWriter, error) {
	a := AssignedProbe(node)
	w := ProbeWriter{NodeUID: node.UID, ConfigUID: owner.ConfigUID, AgentPodUID: podUID, ClaimUID: a.ClaimUID, Producer: producer}
	if !w.matches(a) || node.ResourceVersion == "" {
		return ProbeWriter{}, fmt.Errorf("probe has no current writer assignment for Pod %s", podUID)
	}
	// Preserve the failure that the effective condition describes. Sequence
	// numbers only have meaning within the process that submitted them.
	var order StorageOrder
	if raw := node.Annotations[StorageOrderAnnotation]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &order); err != nil {
			return ProbeWriter{}, fmt.Errorf("read storage order: %w", err)
		}
	}
	if order.FailureRevision != "" && order.Writer == w {
		return w, nil
	}
	if order.Writer.NodeUID != node.UID || order.Writer.ConfigUID != w.ConfigUID || order.FailureRevision == "" {
		order = StorageOrder{FailureRevision: uuid.NewString()}
	}
	order.Writer, order.CompletedSequence = w, 0
	value, err := json.Marshal(order)
	if err != nil {
		return ProbeWriter{}, err
	}
	metadata := map[string]any{
		"uid":             node.UID,
		"resourceVersion": node.ResourceVersion,
		"annotations": map[string]any{
			StorageOrderAnnotation:     string(value),
			AgentObservationAnnotation: nil,
		},
	}
	patch, err := json.Marshal(map[string]any{"metadata": metadata})
	if err != nil {
		return ProbeWriter{}, err
	}
	err = c.Status().Patch(ctx, node, client.RawPatch(types.MergePatchType, patch))
	return w, err
}

func (o StorageOrder) Accepts(status corev1.ConditionStatus, sequence uint64) bool {
	if sequence == 0 || sequence < o.CompletedSequence {
		return false
	}
	if o.Writer.Producer != o.FailureProducer {
		return status == corev1.ConditionTrue || status == corev1.ConditionFalse
	}
	if status == corev1.ConditionTrue {
		return sequence >= o.FailureSequence
	}
	return status == corev1.ConditionFalse && sequence > o.FailureSequence
}

func (o *StorageOrder) record(status corev1.ConditionStatus, sequence uint64, revision string) {
	if status == corev1.ConditionTrue {
		if o.NewFailure(sequence) {
			o.FailureProducer = o.Writer.Producer
			o.FailureSequence, o.FailureRevision = sequence, revision
		}
	} else {
		o.CompletedSequence = sequence
	}
}

func (o StorageOrder) NewFailure(sequence uint64) bool {
	return o.FailureProducer != o.Writer.Producer || sequence > o.FailureSequence
}
