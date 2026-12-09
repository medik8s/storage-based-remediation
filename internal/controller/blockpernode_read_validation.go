package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

const (
	rawReadReceiptLimit                          = 4096
	storageReadValidated corev1.PodConditionType = "SBRStorageReadValidated"
)

// The watcher records raw I/O completion separately from heartbeat decoding and operational Ready.
type rawReadReceipt struct {
	ConfigurationUID types.UID `json:"configurationUID"`
	StorageClassName string    `json:"storageClassName"`
	StorageClassUID  types.UID `json:"storageClassUID"`
	TargetNodeName   string    `json:"targetNodeName"`
	TargetNodeUID    types.UID `json:"targetNodeUID"`
	ClaimName        string    `json:"claimName"`
	ClaimUID         types.UID `json:"claimUID"`
}

type acceptedRead struct {
	success   bool
	completed metav1.Time
	entry     string
}

// These additional probe fields are the RHWA-2171 receipt contract. Its producer is separate work.
type validationTargets struct {
	Version   int       `json:"version"`
	ConfigUID types.UID `json:"configUID"`
	Group     string    `json:"group"`
	Targets   []struct {
		Name  string    `json:"name"`
		UID   types.UID `json:"uid"`
		Probe *struct {
			AgentPodUID      types.UID `json:"agentPodUID"`
			ClaimName        string    `json:"claimName"`
			ClaimUID         types.UID `json:"claimUID"`
			DevicePath       string    `json:"devicePath"`
			StorageClassName string    `json:"storageClassName"`
			StorageClassUID  types.UID `json:"storageClassUID"`
		} `json:"probe"`
	} `json:"targets"`
}

func (r *StorageBasedRemediationConfigReconciler) writeConcurrentReadable(ctx context.Context, expected *api.StorageBasedRemediationConfig, class *storagev1.StorageClass, storageErr error) error {
	resource := api.GroupVersion.WithResource("storagebasedremediationconfigs").GroupResource()
	for attempt := 0; attempt < 3; attempt++ {
		current := &api.StorageBasedRemediationConfig{}
		if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(expected), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != expected.UID || current.Generation != expected.Generation || !apiequality.Semantic.DeepEqual(current.Spec, expected.Spec) {
			return apierrors.NewConflict(resource, current.Name, fmt.Errorf("configuration changed while collecting concurrent read evidence"))
		}
		if current.DeletionTimestamp != nil {
			return nil
		}
		if attempt > 0 {
			class, storageErr = r.checkBlockPerNodeStorage(ctx, current)
		}
		before := current.Status.StorageValidation.DeepCopy()
		result := r.updateConcurrentReadable(ctx, current, class, storageErr == nil)
		validation := current.Status.StorageValidation
		if apiequality.Semantic.DeepEqual(before, validation) {
			return nil
		}
		if err := r.Status().Update(ctx, current); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		logger := ctrl.LoggerFrom(ctx).WithValues("configuration", client.ObjectKeyFromObject(current),
			"storageClass", validation.StorageClassName, "storageClassUID", validation.StorageClassUID)
		if result == nil {
			logger.Info("BlockPerNode concurrent read validation pending")
		} else {
			logger.Info("BlockPerNode watcher read result accepted", "success", result.success, "probe", result.entry)
		}
		return nil
	}
	return apierrors.NewConflict(resource, expected.Name, fmt.Errorf("concurrent read status update conflicted repeatedly"))
}

func (r *StorageBasedRemediationConfigReconciler) updateConcurrentReadable(ctx context.Context, config *api.StorageBasedRemediationConfig, class *storagev1.StorageClass, storageValid bool) *acceptedRead {
	if config.Status.StorageValidation == nil {
		config.Status.StorageValidation = &api.StorageValidationStatus{}
	}
	status := config.Status.StorageValidation
	selected := config.Spec.SharedStorageClass
	classChanged := class != nil && status.StorageClassUID != class.UID
	rejectedBinding := class != nil && !storageValid && status.StorageClassUID != ""
	changed := status.StorageClassName != selected || classChanged || rejectedBinding
	unbound := status.ConcurrentReadable != nil && (status.StorageClassName == "" || status.StorageClassUID == "")
	if changed || unbound {
		clearReadValidation(status)
		status.ProbedNodeCount = 0
		status.LastProbeTime = nil
		status.Message = ""
		status.StorageClassName = selected
		if class != nil && storageValid {
			status.StorageClassUID = class.UID
		}
	}
	if ptr.Deref(status.ConcurrentReadable, false) || class == nil || !storageValid || class.UID == "" {
		return nil
	}
	var pods corev1.PodList
	if err := r.liveReader().List(ctx, &pods, client.InNamespace(config.Namespace)); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Cannot list Pods for BlockPerNode concurrent read validation",
			"configuration", client.ObjectKeyFromObject(config), "storageClass", class.Name)
		return nil
	}
	var result *acceptedRead
	for i := range pods.Items {
		candidate := r.validateRawReadReceipt(ctx, config, class, &pods.Items[i])
		if candidate == nil {
			continue
		}
		if candidate.success {
			result = candidate
			break
		}
		if result == nil && status.ConcurrentReadable == nil {
			result = candidate
		}
	}
	if result == nil {
		return nil
	}
	status.ConcurrentReadable = ptr.To(result.success)
	status.LastProbeTime = result.completed.DeepCopy()
	status.ProbedNodeCount = 0
	if result.success {
		status.ProbedNodeCount = 1
	}
	return result
}

func (r *StorageBasedRemediationConfigReconciler) validateRawReadReceipt(ctx context.Context, config *api.StorageBasedRemediationConfig, class *storagev1.StorageClass, watcher *corev1.Pod) *acceptedRead {
	if watcher.UID == "" || watcher.Spec.NodeName == "" || watcher.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
		return nil
	}
	var condition *corev1.PodCondition
	for i := range watcher.Status.Conditions {
		if watcher.Status.Conditions[i].Type == storageReadValidated {
			if condition != nil {
				return nil
			}
			condition = &watcher.Status.Conditions[i]
		}
	}
	if condition == nil || len(condition.Message) > rawReadReceiptLimit || condition.LastProbeTime.IsZero() {
		return nil
	}
	success := condition.Status == corev1.ConditionTrue && condition.Reason == "RawReadSucceeded"
	if !success && !(condition.Status == corev1.ConditionFalse && condition.Reason == "RawReadFailed") {
		return nil
	}
	var receipt rawReadReceipt
	if json.Unmarshal([]byte(condition.Message), &receipt) != nil || receipt.ConfigurationUID != config.UID || receipt.StorageClassName != class.Name || receipt.StorageClassUID != class.UID || receipt.TargetNodeName == "" || receipt.TargetNodeUID == "" || receipt.ClaimName == "" || receipt.ClaimUID == "" {
		return nil
	}
	if !r.ownedValidationWatcher(ctx, config, watcher) {
		return nil
	}
	target, host := &corev1.Node{}, &corev1.Node{}
	if r.liveReader().Get(ctx, client.ObjectKey{Name: receipt.TargetNodeName}, target) != nil || r.liveReader().Get(ctx, client.ObjectKey{Name: watcher.Spec.NodeName}, host) != nil || target.UID != receipt.TargetNodeUID || host.UID == "" || host.UID == target.UID || host.Name == target.Name {
		return nil
	}
	if condition.LastProbeTime.Before(&watcher.CreationTimestamp) || condition.LastProbeTime.Before(&target.CreationTimestamp) || condition.LastProbeTime.Before(&host.CreationTimestamp) {
		return nil
	}
	var container *corev1.Container
	for i := range watcher.Spec.Containers {
		if watcher.Spec.Containers[i].Name == "sbr-watcher" {
			container = &watcher.Spec.Containers[i]
		}
	}
	if container == nil {
		return nil
	}
	var targets validationTargets
	count := 0
	for _, env := range container.Env {
		if env.Name == blockpernode.TargetsEnv {
			count++
			if env.ValueFrom != nil || json.Unmarshal([]byte(env.Value), &targets) != nil {
				return nil
			}
		}
	}
	if count != 1 || targets.Version != 1 || targets.ConfigUID != config.UID || targets.Group == "" {
		return nil
	}
	agentUID := types.UID("")
	for _, target := range targets.Targets {
		probe := target.Probe
		if target.Name != receipt.TargetNodeName || target.UID != receipt.TargetNodeUID || probe == nil || probe.ClaimName != receipt.ClaimName || probe.ClaimUID != receipt.ClaimUID || probe.StorageClassName != class.Name || probe.StorageClassUID != class.UID || probe.AgentPodUID == "" {
			continue
		}
		mapped := false
		for _, device := range container.VolumeDevices {
			if device.DevicePath != probe.DevicePath || probe.DevicePath == "" {
				continue
			}
			mapped = slices.ContainsFunc(watcher.Spec.Volumes, func(v corev1.Volume) bool {
				return v.Name == device.Name && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == receipt.ClaimName && v.PersistentVolumeClaim.ReadOnly
			})
			if mapped {
				break
			}
		}
		if mapped {
			if agentUID != "" {
				return nil
			}
			agentUID = probe.AgentPodUID
		}
	}
	if agentUID == "" {
		return nil
	}
	claim := &corev1.PersistentVolumeClaim{}
	if r.liveReader().Get(ctx, client.ObjectKey{Namespace: watcher.Namespace, Name: receipt.ClaimName}, claim) != nil || claim.UID != receipt.ClaimUID || claim.Annotations[probeClassUIDMarker] != string(class.UID) || claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" || !ownedBy(claim, agentUID) || !validProbeSpec(claim.Spec.StorageClassName, claim.Spec.VolumeMode, claim.Spec.AccessModes, class.Name) || condition.LastProbeTime.Before(&claim.CreationTimestamp) {
		return nil
	}
	owner := metav1.GetControllerOf(claim)
	if owner == nil || owner.Kind != "Pod" {
		return nil
	}
	agent := &corev1.Pod{}
	if r.liveReader().Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: owner.Name}, agent) != nil || agent.UID != agentUID || agent.Spec.NodeName != target.Name || claim.Name != agent.Name+"-"+blockpernode.ProbeVolume {
		return nil
	}
	daemonRef := metav1.GetControllerOf(agent)
	if daemonRef == nil || daemonRef.Kind != "DaemonSet" {
		return nil
	}
	daemon := &appsv1.DaemonSet{}
	if r.liveReader().Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: daemonRef.Name}, daemon) != nil || daemon.UID != daemonRef.UID || !ownedBy(daemon, config.UID) || daemon.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
		return nil
	}
	markedTemplate := slices.ContainsFunc(agent.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == blockpernode.ProbeVolume && v.Ephemeral != nil && v.Ephemeral.VolumeClaimTemplate.Annotations[probeClassUIDMarker] == string(class.UID) && validProbeSpec(v.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName, v.Ephemeral.VolumeClaimTemplate.Spec.VolumeMode, v.Ephemeral.VolumeClaimTemplate.Spec.AccessModes, class.Name)
	})
	if !markedTemplate {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if r.liveReader().Get(ctx, client.ObjectKey{Name: claim.Spec.VolumeName}, pv) != nil || pv.UID == "" || pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != claim.UID || pv.Spec.ClaimRef.Name != claim.Name || pv.Spec.ClaimRef.Namespace != claim.Namespace || !validProbeSpec(&pv.Spec.StorageClassName, pv.Spec.VolumeMode, pv.Spec.AccessModes, class.Name) {
		return nil
	}
	entry := fmt.Sprintf("Node=%s uid=%s Pod=%s/%s uid=%s PVC=%s/%s uid=%s watcher=%s/%s uid=%s", target.Name, target.UID, agent.Namespace, agent.Name, agent.UID, claim.Namespace, claim.Name, claim.UID, watcher.Namespace, watcher.Name, watcher.UID)
	return &acceptedRead{success: success, completed: condition.LastProbeTime, entry: entry}
}

func (r *StorageBasedRemediationConfigReconciler) ownedValidationWatcher(ctx context.Context, config *api.StorageBasedRemediationConfig, pod *corev1.Pod) bool {
	ref := metav1.GetControllerOf(pod)
	if ref == nil || ref.Kind != "ReplicaSet" {
		return false
	}
	replica := &appsv1.ReplicaSet{}
	if r.liveReader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}, replica) != nil || replica.UID != ref.UID {
		return false
	}
	ref = metav1.GetControllerOf(replica)
	if ref == nil || ref.Kind != "Deployment" {
		return false
	}
	deployment := &appsv1.Deployment{}
	return r.liveReader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}, deployment) == nil && deployment.UID == ref.UID && ownedBy(deployment, config.UID) && deployment.Labels[blockpernode.ConfigurationUIDLabel] == string(config.UID) && deployment.Labels[watcherGroupLabel] != ""
}
