package watcher

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

const readReceiptRetryInterval = 5 * time.Second

type readReceipt struct {
	data      blockpernode.RawReadReceipt
	completed time.Time
	succeeded bool
}

// At most two results enter the channel. Publishing them never blocks a probe worker.
type readReceipts struct {
	failure sync.Once
	success sync.Once
	pending chan readReceipt
}

func (r *readReceipts) record(configUID types.UID, target blockpernode.WatcherTarget, completed time.Time, succeeded bool) {
	probe := target.Probe
	if probe.StorageClassName == "" || probe.StorageClassUID == "" {
		return
	}
	once := &r.failure
	if succeeded {
		once = &r.success
	}
	once.Do(func() {
		r.pending <- readReceipt{
			data: blockpernode.RawReadReceipt{
				ConfigurationUID: configUID,
				StorageClassName: probe.StorageClassName,
				StorageClassUID:  probe.StorageClassUID,
				TargetNodeName:   target.Name,
				TargetNodeUID:    target.UID,
				ClaimName:        probe.ClaimName,
				ClaimUID:         probe.ClaimUID,
			},
			completed: completed,
			succeeded: succeeded,
		}
	})
}

func (r *Runtime) publishReadReceipts(ctx context.Context, receipts <-chan readReceipt) {
	retry := time.NewTicker(readReceiptRetryInterval)
	defer retry.Stop()
	var pending *readReceipt
	for {
		select {
		case <-ctx.Done():
			return
		case receipt := <-receipts:
			if pending == nil || receipt.succeeded {
				pending = &receipt
			}
		case <-retry.C:
		}
		if pending == nil {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, readReceiptRetryInterval)
		done, err := r.publishReadReceipt(attempt, *pending)
		cancel()
		if err != nil {
			r.Log.Error(err, "Cannot publish probe read result", "pod", r.PodKey)
			continue
		}
		if done {
			return
		}
		pending = nil
	}
}

func (r *Runtime) publishReadReceipt(ctx context.Context, receipt readReceipt) (bool, error) {
	pod := &corev1.Pod{}
	if err := r.Client.Get(ctx, r.PodKey, pod); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if pod.UID != r.PodUID || pod.DeletionTimestamp != nil || pod.Labels[blockpernode.ConfigurationUIDLabel] != string(r.Assignment.ConfigUID) ||
		pod.Spec.NodeName == "" || pod.Spec.NodeName == receipt.data.TargetNodeName {
		return true, nil
	}
	index := slices.IndexFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == blockpernode.StorageReadValidated
	})
	if index >= 0 {
		previous := pod.Status.Conditions[index]
		if previous.Status == corev1.ConditionTrue && previous.Reason == blockpernode.RawReadSucceeded {
			return true, nil
		}
		if previous.Status == corev1.ConditionFalse && previous.Reason == blockpernode.RawReadFailed && !receipt.succeeded {
			return false, nil
		}
	}
	message, err := json.Marshal(receipt.data)
	if err != nil {
		return false, err
	}
	if len(message) > blockpernode.RawReadReceiptLimit {
		r.Log.Info("Probe read result exceeds the message limit", "pod", r.PodKey)
		return false, nil
	}
	completed := metav1.NewTime(receipt.completed)
	condition := corev1.PodCondition{
		Type:               blockpernode.StorageReadValidated,
		Status:             corev1.ConditionFalse,
		Reason:             blockpernode.RawReadFailed,
		Message:            string(message),
		LastProbeTime:      completed,
		LastTransitionTime: completed,
	}
	if receipt.succeeded {
		condition.Status = corev1.ConditionTrue
		condition.Reason = blockpernode.RawReadSucceeded
	}
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if index < 0 {
		pod.Status.Conditions = append(pod.Status.Conditions, condition)
	} else {
		if current := pod.Status.Conditions[index]; current.Status == condition.Status {
			condition.LastTransitionTime = current.LastTransitionTime
		}
		pod.Status.Conditions[index] = condition
	}
	if err := r.Client.Status().Patch(ctx, pod, patch); err != nil {
		return false, err
	}
	return receipt.succeeded, nil
}
