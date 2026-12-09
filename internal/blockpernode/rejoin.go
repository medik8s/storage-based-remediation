package blockpernode

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
)

const outOfServiceTaint = "node.kubernetes.io/out-of-service"

// ArmingClearer removes the journal decision after a successful release.
type ArmingClearer interface {
	ClearArmingState(context.Context) error
}

// RejoinReleaser releases the boot unit's keyed cordon after sustained healthy
// storage when no remediation CR claimed the Node. A peer owns the release
// whenever a CR exists, so this path must do nothing in that case.
type RejoinReleaser struct {
	Client         client.Client
	NodeName       string
	NodeUID        string
	Journal        ArmingClearer
	RecoveryPeriod time.Duration
	HealthyFor     func() (time.Duration, bool)
	Log            logr.Logger
}

// Release returns true only after it removed the condition, the keyed cordon
// and the journal arming state. Every interrupted write leaves a state the
// next cycle can safely redo.
func (r *RejoinReleaser) Release(ctx context.Context) (bool, error) {
	if r.Client == nil || r.NodeName == "" {
		return false, fmt.Errorf("rejoin releaser has no client or node name")
	}
	node := &corev1.Node{}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.NodeName}, node); err != nil {
		return false, fmt.Errorf("read node %s: %w", r.NodeName, err)
	}
	if !node.Spec.Unschedulable {
		return false, nil
	}
	if _, keyed := node.Annotations[bootunit.RejoinCordonAnnotation]; !keyed {
		return false, nil
	}
	if r.NodeUID != "" && string(node.UID) != r.NodeUID {
		return false, nil
	}
	for _, taint := range node.Spec.Taints {
		if taint.Key == outOfServiceTaint {
			return false, nil
		}
	}
	// A remediation CR owns a restriction on this Node when the owner record
	// names it (design: the release postpones while a cordon owner is
	// present). The CR's peer releases what the CR owns; an unreadable owner
	// record is unknown ownership, and unknown never releases.
	if raw, found := node.Annotations[noderestrictions.AnnotationKey]; found {
		record, err := noderestrictions.Decode(raw)
		if err != nil || record.CordonOwnerUID != "" {
			return false, nil
		}
	}
	claimed, err := r.claimedByRemediation(ctx, node)
	if err != nil {
		return false, err
	}
	if claimed {
		return false, nil
	}
	if !r.healthyForPeriod() {
		return false, nil
	}

	conditions := make([]corev1.NodeCondition, 0, len(node.Status.Conditions))
	removed := false
	for _, condition := range node.Status.Conditions {
		if condition.Type == bootunit.RejoinConditionType {
			removed = true
			continue
		}
		conditions = append(conditions, condition)
	}
	if removed {
		node.Status.Conditions = conditions
		if err := r.Client.Status().Update(ctx, node); err != nil {
			return false, fmt.Errorf("clear %s: %w", bootunit.RejoinConditionType, err)
		}
	}
	// The status write takes time; a storage failure while it was in flight
	// invalidates the recovery evidence. Keep the cordon and retry.
	if !r.healthyForPeriod() {
		return false, nil
	}
	node.Spec.Unschedulable = false
	delete(node.Annotations, bootunit.RejoinCordonAnnotation)
	if err := r.Client.Update(ctx, node); err != nil {
		return false, fmt.Errorf("uncordon %s and remove %s: %w",
			r.NodeName, bootunit.RejoinCordonAnnotation, err)
	}
	if r.Journal != nil {
		if err := r.Journal.ClearArmingState(ctx); err != nil {
			// The cordon is already released; a failed clear self-heals by
			// re-cordoning on the next boot and releasing again.
			r.Log.Error(err, "Released the cordon but could not clear the arming state")
		}
	}
	return true, nil
}

func (r *RejoinReleaser) healthyForPeriod() bool {
	if r.HealthyFor == nil {
		return false
	}
	healthyFor, ok := r.HealthyFor()
	return ok && healthyFor >= r.RecoveryPeriod
}

func (r *RejoinReleaser) claimedByRemediation(ctx context.Context, node *corev1.Node) (bool, error) {
	list := &v1alpha1.StorageBasedRemediationList{}
	if err := r.Client.List(ctx, list); err != nil {
		return false, fmt.Errorf("list remediation CRs: %w", err)
	}
	for _, cr := range list.Items {
		if cr.Name == r.NodeName {
			return true, nil
		}
		if r.NodeUID != "" && string(cr.Status.NodeUID) == r.NodeUID {
			return true, nil
		}
		if node.UID != "" && string(cr.Status.NodeUID) == string(node.UID) {
			return true, nil
		}
	}
	return false, nil
}
