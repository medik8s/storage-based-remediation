package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

const probeClassUIDMarker = "sbr.medik8s.io/probe-storage-class-uid"

// The status writer records the class UID after setup passes, even while the remote read is pending.
func validatedStorageClassUID(config *api.StorageBasedRemediationConfig) types.UID {
	validation := config.Status.StorageValidation
	if validation == nil || validation.StorageClassName != config.Spec.SharedStorageClass {
		return ""
	}
	return validation.StorageClassUID
}

func (r *StorageBasedRemediationConfigReconciler) checkBlockPerNodeStorage(ctx context.Context, config *api.StorageBasedRemediationConfig) (*storagev1.StorageClass, error) {
	className := config.Spec.SharedStorageClass
	logger := ctrl.LoggerFrom(ctx).WithValues("configuration", client.ObjectKeyFromObject(config), "storageClass", className)
	validatedUID := validatedStorageClassUID(config)
	class := &storagev1.StorageClass{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Name: className}, class); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("The selected StorageClass does not exist for BlockPerNode", "error", err.Error())
			return nil, err
		}
		if validatedUID != "" {
			logger.Info("BlockPerNode cannot read the selected StorageClass and will use the saved setup result", "error", err.Error(), "storageClassUID", validatedUID)
			return nil, nil
		}
		logger.Info("BlockPerNode cannot read the selected StorageClass", "error", err.Error())
		return nil, err
	}
	if validatedUID != "" && class.UID == validatedUID {
		return class, nil
	}
	if err := config.Spec.ValidateAll(); err != nil {
		logger.Info("BlockPerNode storage configuration check failed", "error", err.Error())
		return class, err
	}
	if class.Provisioner == "kubernetes.io/no-provisioner" {
		err := fmt.Errorf("BlockPerNode requires dynamic provisioning")
		logger.Info("BlockPerNode storage configuration check failed", "error", err.Error())
		return class, err
	}
	logger.V(1).Info("BlockPerNode storage configuration check passed", "storageClassUID", class.UID)
	if (class.VolumeBindingMode == nil || *class.VolumeBindingMode == storagev1.VolumeBindingImmediate) && len(class.AllowedTopologies) != 0 {
		logger.Info("Immediate binding with allowedTopologies can limit BlockPerNode probe placement")
	}
	return class, nil
}

func probeClaimTemplate(daemon *appsv1.DaemonSet) *corev1.PersistentVolumeClaimTemplate {
	for _, volume := range daemon.Spec.Template.Spec.Volumes {
		if volume.Name == blockpernode.ProbeVolume && volume.Ephemeral != nil {
			return volume.Ephemeral.VolumeClaimTemplate
		}
	}
	return nil
}

func setProbeClassMarker(daemon *appsv1.DaemonSet, uid types.UID) {
	claim := probeClaimTemplate(daemon)
	if claim == nil {
		return
	}
	if uid == "" {
		delete(claim.Annotations, probeClassUIDMarker)
		if len(claim.Annotations) == 0 {
			claim.Annotations = nil
		}
		return
	}
	if claim.Annotations == nil {
		claim.Annotations = map[string]string{}
	}
	claim.Annotations[probeClassUIDMarker] = string(uid)
}

func clearReadValidation(status *api.StorageValidationStatus) {
	status.ConcurrentReadable = nil
	status.StorageClassName = ""
	status.StorageClassUID = ""
}

func (r *StorageBasedRemediationConfigReconciler) clearConcurrentReadable(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	if config.Status.StorageValidation == nil {
		return nil
	}
	previous := config.Status.StorageValidation
	if previous.ConcurrentReadable == nil && previous.StorageClassName == "" && previous.StorageClassUID == "" {
		return nil
	}
	clearReadValidation(config.Status.StorageValidation)
	return r.Status().Update(ctx, config)
}
