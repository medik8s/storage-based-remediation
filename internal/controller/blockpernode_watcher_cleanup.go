package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
	retirement := config.Status.Retirement
	pending := deleting && retirement != nil && retirement.Phase != blockpernode.Released
	retiringGroups, activeGroups := map[string]bool{}, map[string]bool{}
	var retiring []*corev1.Node
	for i := range nodes.Items {
		node := &nodes.Items[i]
		owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		if err != nil || owner.ConfigUID != config.UID || owner.NodeUID != node.UID || owner.Phase == blockpernode.Released {
			continue
		}
		group := node.Annotations[blockpernode.GroupAnnotation]
		if selected[node.UID] && owner.Phase == blockpernode.Active && !recordedNodeRetirement(retirement, owner) {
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
		if err := r.saveProbeAssignment(ctx, updated, config, nil, ""); err != nil {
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
	waitingGroups := map[string]bool{}
	watcherTemplates := map[string][]corev1.PodSpec{}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		group := d.Labels[watcherGroupLabel]
		if group == "" || !ownedBy(d, config.UID) {
			continue
		}
		if !deleting && !retiringGroups[group] {
			continue
		}
		if !deleting && activeGroups[group] {
			watcherTemplates[group] = append(watcherTemplates[group], d.Spec.Template.Spec)
			continue
		}
		waitingGroups[group] = true
		if d.DeletionTimestamp.IsZero() {
			err := r.Delete(ctx, d, client.PropagationPolicy(metav1.DeletePropagationForeground), client.Preconditions{UID: &d.UID, ResourceVersion: &d.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				return retry, err
			}
		}
	}
	var daemons appsv1.DaemonSetList
	if err := r.liveReader().List(ctx, &daemons, client.InNamespace(config.Namespace)); err != nil {
		return retry, err
	}
	producerUIDs := map[types.UID]bool{}
	for _, daemon := range daemons.Items {
		if daemon.Labels[blockpernode.ConfigurationUIDLabel] == string(config.UID) || ownedBy(&daemon, config.UID) {
			producerUIDs[daemon.UID] = true
		}
	}
	var pods corev1.PodList
	if err := r.liveReader().List(ctx, &pods, client.InNamespace(config.Namespace)); err != nil {
		return retry, err
	}
	producerNodes := map[string][]*corev1.Pod{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOfNoCopy(pod)
		label := pod.Labels[blockpernode.ConfigurationUIDLabel]
		belongs := label == string(config.UID)
		group := pod.Labels[watcherGroupLabel]
		if group != "" && belongs {
			if deleting || retiringGroups[group] && !activeGroups[group] {
				waitingGroups[group] = true
			} else if retiringGroups[group] {
				watcherTemplates[group] = append(watcherTemplates[group], pod.Spec)
			}
		} else if group == "" && (belongs || owner != nil && owner.Kind == "DaemonSet" && producerUIDs[owner.UID]) {
			producerNodes[pod.Spec.NodeName] = append(producerNodes[pod.Spec.NodeName], pod)
		}
	}
	if deleting && (pending || len(producerUIDs) != 0 || len(producerNodes) != 0 || len(waitingGroups) != 0) {
		result := newStructuralResult()
		result.failures["RetirementPending"] = true
		return retry, r.writeWatcherStatus(ctx, config, result)
	}
	waiting := false
	for _, node := range retiring {
		group := node.Annotations[blockpernode.GroupAnnotation]
		owner, _ := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		hasProducer := slices.ContainsFunc(producerNodes[node.Name], func(pod *corev1.Pod) bool { return !pod.CreationTimestamp.Before(&node.CreationTimestamp) })
		if !deleting && (hasProducer || nodeRetirementPending(retirement, owner) || waitingGroups[group] ||
			slices.ContainsFunc(watcherTemplates[group], func(spec corev1.PodSpec) bool { return watcherReferencesNode(spec, node.UID) })) {
			waiting = true
			continue
		}
		if _, err := r.updateNodeAssignment(ctx, config, node, blockpernode.Released, ""); err != nil {
			return retry, err
		}
	}
	if deleting {
		if err := r.removeWatcherPermissions(ctx, config); err != nil {
			return retry, err
		}
		if err := r.removeLegacyAgentBinding(ctx, config); err != nil {
			return retry, err
		}
		delete(r.watcherWarnings, config.UID)
		if controllerutil.RemoveFinalizer(config, StorageBasedRemediationConfigFinalizerName) {
			return ctrl.Result{}, r.Update(ctx, config)
		}
	}
	if waiting {
		return retry, nil
	}
	return ctrl.Result{}, nil
}

func recordedNodeRetirement(retirement *api.RetirementStatus, owner blockpernode.ConfigurationOwner) bool {
	if retirement == nil || retirement.Phase == blockpernode.Released {
		return false
	}
	return slices.ContainsFunc(retirement.ReleaseChecks, func(check api.RetirementReleaseCheck) bool {
		return check.NodeUID == string(owner.NodeUID) && check.OwnershipGeneration == owner.OwnershipGeneration && !check.Completed
	}) || slices.ContainsFunc(retirement.ShutdownChecks, func(check api.RetirementShutdownCheck) bool {
		return check.NodeUID == string(owner.NodeUID) && shutdownPending(check)
	})
}

func nodeRetirementPending(retirement *api.RetirementStatus, owner blockpernode.ConfigurationOwner) bool {
	if retirement == nil || retirement.Phase == blockpernode.Released {
		return false
	}
	if !retirement.InventoryComplete {
		return true
	}
	for _, check := range retirement.ReleaseChecks {
		if check.NodeUID == string(owner.NodeUID) && check.OwnershipGeneration == owner.OwnershipGeneration && !check.Completed {
			return true
		}
	}
	return slices.ContainsFunc(retirement.ShutdownChecks, func(check api.RetirementShutdownCheck) bool {
		return check.NodeUID == string(owner.NodeUID) && shutdownPending(check)
	})
}

func shutdownPending(check api.RetirementShutdownCheck) bool {
	evidence := check.TerminationEvidence
	return evidence == nil || evidence.PodUID != check.PodUID || evidence.ContainerID != check.ContainerID ||
		!check.DisarmConfirmed && (check.DisarmRequired == nil || *check.DisarmRequired)
}

func watcherReferencesNode(spec corev1.PodSpec, uid types.UID) bool {
	for _, container := range spec.Containers {
		if container.Name != watcherAccountName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == blockpernode.TargetsEnv {
				var targets blockpernode.WatcherTargets
				if json.Unmarshal([]byte(env.Value), &targets) != nil {
					return true
				}
				return slices.ContainsFunc(targets.Targets, func(target blockpernode.WatcherTarget) bool { return target.UID == uid && target.Probe != nil })
			}
		}
	}
	return true
}

func (r *StorageBasedRemediationConfigReconciler) removeWatcherPermissions(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	for _, entry := range []struct{ name, role string }{{watcherAccountName, watcherRoleName}, {watcherSCCBindingName(config.Namespace), privilegedSCCRole}} {
		binding := &rbacv1.ClusterRoleBinding{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Name: entry.name}, binding); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}
		if binding.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
			continue
		}
		if !bindingGrantsRole(binding, entry.role, watcherAccountName, config.Namespace) {
			return fmt.Errorf("watcher binding %s identity does not match", binding.Name)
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

func (r *StorageBasedRemediationConfigReconciler) removeLegacyAgentBinding(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	binding := &rbacv1.ClusterRoleBinding{}
	name := fmt.Sprintf("sbr-agent-%s-%s", config.Namespace, config.Name)
	if err := r.liveReader().Get(ctx, client.ObjectKey{Name: name}, binding); err != nil {
		return client.IgnoreNotFound(err)
	}
	uid := binding.Labels[blockpernode.ConfigurationUIDLabel]
	if (uid != "" && uid != string(config.UID)) || binding.Labels["sbrconfig"] != config.Name || binding.Labels["sbrconfig-namespace"] != config.Namespace ||
		!bindingGrantsRole(binding, "sbr-operator-sbr-agent-role", "sbr-agent", config.Namespace) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}))
}

func bindingGrantsRole(binding *rbacv1.ClusterRoleBinding, role, account, namespace string) bool {
	return binding.RoleRef == (rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role}) &&
		len(binding.Subjects) == 1 && binding.Subjects[0] == (rbacv1.Subject{Kind: "ServiceAccount", Name: account, Namespace: namespace})
}
