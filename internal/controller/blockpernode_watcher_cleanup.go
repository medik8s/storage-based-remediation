package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

// cleanupWatcherConfiguration revokes publication before removing any watcher workload.
// Earlier controllers shared the configuration finalizer with the agent and peer.
func (r *StorageBasedRemediationConfigReconciler) cleanupWatcherConfiguration(ctx context.Context, config *api.StorageBasedRemediationConfig, deleting bool) (ctrl.Result, error) {
	retry := ctrl.Result{RequeueAfter: 30 * time.Second}
	live := &api.StorageBasedRemediationConfig{}
	if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(config), live); err != nil {
		return retry, err
	}
	if live.UID != config.UID || live.ResourceVersion != config.ResourceVersion {
		return retry, apierrors.NewConflict(api.GroupVersion.WithResource("storagebasedremediationconfigs").GroupResource(), config.Name, fmt.Errorf("configuration changed before watcher cleanup"))
	}
	var nodes corev1.NodeList
	if err := r.liveReader().List(ctx, &nodes); err != nil {
		return retry, err
	}
	selected := map[types.UID]bool{}
	if !deleting {
		for _, node := range selectedNodes(config, nodes.Items) {
			selected[node.UID] = true
		}
	}
	pending := config.Status.Retirement != nil && config.Status.Retirement.Phase != blockpernode.Released
	retained := map[string]bool{}
	if pending {
		for _, check := range config.Status.Retirement.ReleaseChecks {
			retained[check.NodeUID] = true
		}
	}
	retiringGroups, activeGroups := map[string]bool{}, map[string]bool{}
	var retiring []*corev1.Node
	for i := range nodes.Items {
		node := &nodes.Items[i]
		owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		if err != nil || owner.ConfigUID != config.UID || owner.NodeUID != node.UID || owner.Phase == blockpernode.Released {
			continue
		}
		group := node.Annotations[blockpernode.GroupAnnotation]
		if selected[node.UID] && !retained[string(node.UID)] && owner.Phase == blockpernode.Active {
			activeGroups[group] = true
			continue
		}
		phase := blockpernode.Retiring
		if owner.Phase == blockpernode.Shutdown {
			phase = blockpernode.Shutdown
		}
		updated := node
		if owner.Phase != phase {
			updated, err = r.updateNodeAssignment(ctx, config, node, phase, group)
			if err != nil {
				return retry, err
			}
		}
		if err := r.saveProbeAssignment(ctx, updated, config.UID, nil, ""); err != nil {
			return retry, err
		}
		retiringGroups[group] = true
		retiring = append(retiring, updated)
	}

	scope := []client.ListOption{client.InNamespace(config.Namespace), client.MatchingLabels{blockpernode.ConfigurationUIDLabel: string(config.UID)}}
	var deployments appsv1.DeploymentList
	if err := r.liveReader().List(ctx, &deployments, scope...); err != nil {
		return retry, err
	}
	waiting := false
	for i := range deployments.Items {
		d := &deployments.Items[i]
		group := d.Labels[watcherGroupLabel]
		if group == "" || !ownedBy(d, config.UID) || (!deleting && (!retiringGroups[group] || activeGroups[group])) {
			continue
		}
		waiting = true
		if d.DeletionTimestamp.IsZero() {
			err := r.Delete(ctx, d, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &d.UID, ResourceVersion: &d.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				return retry, err
			}
		}
	}
	var daemons appsv1.DaemonSetList
	if err := r.liveReader().List(ctx, &daemons, scope...); err != nil {
		return retry, err
	}
	for i := range daemons.Items {
		d := &daemons.Items[i]
		if d.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) || !ownedBy(d, config.UID) {
			continue
		}
		waiting = true
		if d.DeletionTimestamp.IsZero() {
			err := r.Delete(ctx, d, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &d.UID, ResourceVersion: &d.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				return retry, err
			}
		}
	}
	var pods corev1.PodList
	if err := r.liveReader().List(ctx, &pods, scope...); err != nil {
		return retry, err
	}
	for _, pod := range pods.Items {
		group := pod.Labels[watcherGroupLabel]
		if group == "" {
			pending = true
		} else if deleting || retiringGroups[group] && !activeGroups[group] {
			waiting = true
		}
	}
	if deleting {
		if err := r.removeWatcherPermissions(ctx, config); err != nil {
			return retry, err
		}
	}
	if pending || len(daemons.Items) > 0 {
		result := newStructuralResult()
		result.failures["RetirementPending"] = true
		return retry, r.writeWatcherStatus(ctx, config, result)
	}
	if waiting {
		return retry, nil
	}
	for _, node := range retiring {
		if _, err := r.updateNodeAssignment(ctx, config, node, blockpernode.Released, ""); err != nil {
			return retry, err
		}
	}
	if deleting {
		if err := r.removeAgentPermissions(ctx, config); err != nil {
			return retry, err
		}
	}
	if deleting && controllerutil.RemoveFinalizer(config, StorageBasedRemediationConfigFinalizerName) {
		return ctrl.Result{}, r.Update(ctx, config)
	}
	return ctrl.Result{}, nil
}

// removeAgentPermissions removes the per-configuration binding created by
// ensureAgentRBAC. The shared sbr-agent ServiceAccount remains because
// another configuration in the namespace may still use it.
func (r *StorageBasedRemediationConfigReconciler) removeAgentPermissions(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	name := fmt.Sprintf("sbr-agent-%s-%s", config.Namespace, config.Name)
	binding := &rbacv1.ClusterRoleBinding{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Name: name}, binding); err != nil {
		return client.IgnoreNotFound(err)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != "ServiceAccount" ||
		binding.Subjects[0].Name != "sbr-agent" || binding.Subjects[0].Namespace != config.Namespace {
		return fmt.Errorf("agent binding identity does not match %s", name)
	}
	return client.IgnoreNotFound(r.Delete(ctx, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}))
}

func (r *StorageBasedRemediationConfigReconciler) removeWatcherPermissions(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	binding := &rbacv1.ClusterRoleBinding{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Name: watcherAccountName}, binding); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	} else if binding.Labels[blockpernode.ConfigurationUIDLabel] == string(config.UID) {
		if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != "ServiceAccount" || binding.Subjects[0].Name != watcherAccountName || binding.Subjects[0].Namespace != config.Namespace {
			return fmt.Errorf("watcher binding identity does not match")
		}
		if err := r.Delete(ctx, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	sa := &corev1.ServiceAccount{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: watcherAccountName}, sa); err != nil {
		return client.IgnoreNotFound(err)
	}
	if sa.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, sa, client.Preconditions{UID: &sa.UID, ResourceVersion: &sa.ResourceVersion}))
}
