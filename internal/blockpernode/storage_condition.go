package blockpernode

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const AgentObservationAnnotation = "sbr.medik8s.io/agent-storage-observation"

// AgentStorageObservation is the future agent report that invalidates earlier watcher evidence.
type AgentStorageObservation struct {
	Revision  string `json:"revision"`
	Unhealthy bool   `json:"unhealthy"`
	Sequence  uint64 `json:"sequence"`
}

func AgentObservation(node *corev1.Node) string {
	if node == nil {
		return ""
	}
	return node.Annotations[AgentObservationAnnotation]
}

// SameStorageState compares the fields that order agent and watcher reports.
func SameStorageState(a, b *corev1.Node) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UID == b.UID && a.Annotations[OwnerAnnotation] == b.Annotations[OwnerAnnotation] &&
		a.Annotations[AssignmentAnnotation] == b.Annotations[AssignmentAnnotation] && a.Annotations[StorageOrderAnnotation] == b.Annotations[StorageOrderAnnotation] && a.Annotations[GroupAnnotation] == b.Annotations[GroupAnnotation] && AgentObservation(a) == AgentObservation(b) && SameCondition(Condition(a), Condition(b))
}

// PatchAgentObservation lets the future agent use the same conditional nodes/status update as the watcher.
func PatchAgentObservation(ctx context.Context, c client.Client, node *corev1.Node, observation AgentStorageObservation, sequence uint64, now time.Time) error {
	if observation.Revision == "" {
		return fmt.Errorf("agent storage observation revision is missing")
	}
	value, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	status, reason := corev1.ConditionFalse, "Recovered"
	if observation.Unhealthy {
		status, reason = corev1.ConditionTrue, "StorageProbeFailed"
	}
	if old := Condition(node); old != nil && old.Status == status && AgentObservation(node) == string(value) {
		return nil
	}
	return patchOrderedObservation(ctx, c, node, status, reason, "Local storage probe for "+node.Name, now, sequence, observation.Revision, map[string]string{AgentObservationAnnotation: string(value)})
}

func PatchWatcherObservation(ctx context.Context, c client.Client, node *corev1.Node, status corev1.ConditionStatus, reason string, now time.Time, sequence uint64) error {
	return patchOrderedObservation(ctx, c, node, status, reason, "Storage probe for target "+node.Name+": "+reason, now, sequence, string(uuid.NewUUID()), map[string]string{})
}

func patchOrderedObservation(ctx context.Context, c client.Client, node *corev1.Node, status corev1.ConditionStatus, reason, message string, now time.Time, sequence uint64, revision string, annotations map[string]string) error {
	order, ok := CurrentOrder(node)
	if !ok || !order.Accepts(status, sequence) {
		return fmt.Errorf("invalid producer or out-of-order storage observation for %s", node.Name)
	}
	order.record(status, sequence, revision)
	value, err := json.Marshal(order)
	if err != nil {
		return err
	}
	annotations[StorageOrderAnnotation] = string(value)
	return patchStorageState(ctx, c, node, status, reason, message, now, annotations)
}

func patchStorageState(ctx context.Context, c client.Client, node *corev1.Node, status corev1.ConditionStatus, reason, message string, now time.Time, annotations map[string]string) error {
	if node.UID == "" || node.ResourceVersion == "" {
		return fmt.Errorf("Node identity or resource version is missing")
	}
	patch := struct {
		Metadata struct {
			UID             types.UID         `json:"uid"`
			ResourceVersion string            `json:"resourceVersion"`
			Annotations     map[string]string `json:"annotations,omitempty"`
		} `json:"metadata"`
		Status struct {
			Conditions []corev1.NodeCondition `json:"conditions"`
		} `json:"status"`
	}{}
	patch.Metadata.UID, patch.Metadata.ResourceVersion, patch.Metadata.Annotations = node.UID, node.ResourceVersion, annotations
	condition := corev1.NodeCondition{Type: corev1.NodeConditionType(StorageCondition), Status: status, Reason: reason, Message: message, LastTransitionTime: metav1.NewTime(now)}
	if old := Condition(node); old != nil && old.Status == status {
		condition = *old
	}
	patch.Status.Conditions = []corev1.NodeCondition{condition}
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return c.Status().Patch(ctx, node, client.RawPatch(types.StrategicMergePatchType, data))
}
