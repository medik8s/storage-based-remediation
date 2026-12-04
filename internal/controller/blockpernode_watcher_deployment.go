package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func (r *StorageBasedRemediationConfigReconciler) reconcileWatcherGroup(ctx context.Context, config *api.StorageBasedRemediationConfig, group watcherGroup, nodes []corev1.Node, daemon *appsv1.DaemonSet, name, image string, result *structuralResult) error {
	assignment := blockpernode.WatcherTargets{Version: 1, ConfigUID: config.UID, Group: group.ID}
	var pvs []*corev1.PersistentVolume
	var discoveryErr error
	known := make([]bool, len(group.Nodes))
	for i := range group.Nodes {
		node := &group.Nodes[i]
		owner, _ := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		target := blockpernode.WatcherTarget{Name: node.Name, UID: node.UID, OwnershipGeneration: owner.OwnershipGeneration}
		mapping, timing, pv, err := r.discoverProbe(ctx, config, daemon, node, i)
		if err != nil {
			discoveryErr = err
		} else {
			known[i] = true
			target.Probe, target.Timing = mapping, timing
			scope := "Target Node " + node.Name
			if mapping == nil {
				result.warn("ProbeClaimUnavailable", scope, "No usable bound probe claim")
			} else {
				result.mapped++
				pvs = append(pvs, pv)
				if timing == nil {
					result.warn("AssignmentIncomplete", scope, "Producer Pod has no valid literal probe timing")
				}
			}
		}
		assignment.Targets = append(assignment.Targets, target)
	}
	// Revoke a confirmed identity change before changing volume references.
	for i, target := range assignment.Targets {
		node := &group.Nodes[i]
		if known[i] && node.Annotations[blockpernode.AssignmentAnnotation] != "" && !sameProbeIdentity(node, config.UID, target.Probe) {
			if err := r.saveProbeAssignment(ctx, node, config, nil, ""); err != nil {
				return err
			}
		}
	}
	if discoveryErr != nil {
		return discoveryErr
	}

	deployment := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: config.Namespace, Name: name}
	err := r.liveReader().Get(ctx, key, deployment)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := err == nil
	if exists && !ownedBy(deployment, config.UID) {
		return fmt.Errorf("watcher Deployment owner does not match")
	}
	placement, placementErr := r.eligibleWatcherHosts(ctx, group, nodes, pvs, deployment.Spec.Template.Spec.Tolerations)
	var pods []watcherPod
	var podErr error
	if exists && deployment.DeletionTimestamp.IsZero() {
		pods, podErr = r.readWatcherPods(ctx, deployment)
	}
	if err := errors.Join(placementErr, podErr); err != nil {
		// Incomplete reads can preserve a previous assignment. They cannot grant authority.
		if pods != nil {
			for i, target := range assignment.Targets {
				node := &group.Nodes[i]
				uid := blockpernode.AssignedProbe(node).WatcherPodUID
				if uid != "" && !existingWatcherValid(pods, placement, assignment, target, uid, true) {
					if err := r.saveProbeAssignment(ctx, node, config, target.Probe, ""); err != nil {
						return err
					}
				}
			}
		}
		return err
	}

	var uid types.UID
	groupResult := newStructuralResult()
	if !exists || deployment.DeletionTimestamp.IsZero() {
		desired, err := buildWatcherDeployment(config, assignment, placement.schedulable, image)
		if err != nil {
			return err
		}
		if !exists {
			deployment = desired
			if err := controllerutil.SetControllerReference(config, deployment, r.Scheme); err != nil {
				return err
			}
			if err := r.Create(ctx, deployment); err != nil {
				return err
			}
		} else if err := r.updateWatcherDeployment(ctx, deployment, desired, placement, pods); err != nil {
			return err
		}
		uid = readyWatcherUID(deployment, pods, placement, group, groupResult)
	}
	allMappedReady := len(pvs) > 0 || uid != ""
	for i, target := range assignment.Targets {
		node := &group.Nodes[i]
		chosen := uid
		if target.Timing == nil {
			chosen = ""
		} else if chosen != "" && !existingWatcherValid(pods, placement, assignment, target, chosen, false) {
			chosen = ""
		}
		if chosen == "" && target.Timing != nil {
			previous := blockpernode.AssignedProbe(node).WatcherPodUID
			if deployment.DeletionTimestamp.IsZero() && previous != "" && existingWatcherValid(pods, placement, assignment, target, previous, false) {
				chosen = previous
			}
		}
		if target.Probe != nil && chosen == "" {
			allMappedReady = false
			if target.Timing != nil && uid != "" {
				result.warn("AssignmentIncomplete", "Target Node "+target.Name, "No ready watcher Pod has the assigned probe mapping")
			}
		}
		if err := r.saveProbeAssignment(ctx, node, config, target.Probe, chosen); err != nil {
			return err
		}
	}
	if allMappedReady {
		result.ready++
	}
	if !allMappedReady {
		if len(placement.schedulable) == 0 && uid == "" {
			result.warn("NoEligibleHost", group.eventScope(), "No host can schedule a new watcher with the required volumes")
		}
		for warning := range groupResult.warnings {
			result.failures[warning.reason] = true
			result.warnings[warning] = true
		}
	}
	return nil
}

func sameProbeIdentity(node *corev1.Node, configUID types.UID, probe *blockpernode.ProbeMapping) bool {
	current := blockpernode.AssignedProbe(node)
	return probe != nil && current.NodeUID == node.UID && current.ConfigUID == configUID &&
		current.AgentPodUID == probe.AgentPodUID && current.ClaimUID == probe.ClaimUID
}

func (r *StorageBasedRemediationConfigReconciler) updateWatcherDeployment(ctx context.Context, deployment, desired *appsv1.Deployment, placement watcherPlacement, pods []watcherPod) error {
	before := deployment.DeepCopy()
	if deployment.Labels == nil {
		deployment.Labels = map[string]string{}
	}
	if deployment.Spec.Template.Labels == nil {
		deployment.Spec.Template.Labels = map[string]string{}
	}
	for key, value := range desired.Labels {
		deployment.Labels[key] = value
		deployment.Spec.Template.Labels[key] = value
	}
	deployment.Spec.Replicas = desired.Spec.Replicas
	deployment.Spec.Strategy = desired.Spec.Strategy
	spec := &deployment.Spec.Template.Spec
	wanted := &desired.Spec.Template.Spec
	spec.ServiceAccountName = wanted.ServiceAccountName
	if spec.NodeSelector == nil {
		spec.NodeSelector = map[string]string{}
	}
	spec.NodeSelector[corev1.LabelOSStable] = wanted.NodeSelector[corev1.LabelOSStable]
	spec.Volumes = replaceWatcherVolumes(spec.Volumes, wanted.Volumes)
	watcher := &wanted.Containers[0]
	idx := slices.IndexFunc(spec.Containers, func(c corev1.Container) bool { return c.Name == watcherAccountName })
	if idx == -1 {
		spec.Containers = append(spec.Containers, *watcher)
	} else {
		updateWatcherContainer(&spec.Containers[idx], watcher)
	}

	// A cordon or a NoSchedule taint does not evict a running watcher.
	keepPlacement := apiequality.Semantic.DeepEqual(before.Spec.Template, deployment.Spec.Template) &&
		validRunningPlacement(&before.Spec.Template, pods, placement)
	if !keepPlacement {
		if spec.Affinity == nil {
			spec.Affinity = &corev1.Affinity{}
		}
		if spec.Affinity.NodeAffinity == nil {
			spec.Affinity.NodeAffinity = &corev1.NodeAffinity{}
		}
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = wanted.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	}
	for _, observed := range pods {
		pod := observed.pod
		if observed.matches(&deployment.Spec.Template) && pod.Spec.NodeName != "" && !placement.permits(pod) &&
			deployment.Spec.Template.Annotations[placementRepair] != string(pod.UID) {
			if deployment.Spec.Template.Annotations == nil {
				deployment.Spec.Template.Annotations = map[string]string{}
			}
			deployment.Spec.Template.Annotations[placementRepair] = string(pod.UID)
			break
		}
	}
	if apiequality.Semantic.DeepEqual(before, deployment) {
		return nil
	}
	return r.Update(ctx, deployment)
}

func replaceWatcherVolumes(current, desired []corev1.Volume) []corev1.Volume {
	for _, volume := range current {
		if !strings.HasPrefix(volume.Name, "probe-") {
			desired = append(desired, volume)
		}
	}
	return desired
}

func updateWatcherContainer(current, desired *corev1.Container) {
	current.Image = desired.Image
	current.Command = desired.Command
	current.VolumeDevices = desired.VolumeDevices
	current.SecurityContext = desired.SecurityContext
	if current.Resources.Requests == nil {
		current.Resources.Requests = corev1.ResourceList{}
	}
	for key, value := range desired.Resources.Requests {
		current.Resources.Requests[key] = value
	}
	for i := range desired.Env {
		want := &desired.Env[i]
		if want.ValueFrom == nil || want.ValueFrom.FieldRef == nil {
			continue
		}
		for _, env := range current.Env {
			if env.Name == want.Name && env.ValueFrom != nil && env.ValueFrom.FieldRef != nil {
				want.ValueFrom.FieldRef.APIVersion = env.ValueFrom.FieldRef.APIVersion
			}
		}
	}
	for _, env := range current.Env {
		if !slices.ContainsFunc(desired.Env, func(want corev1.EnvVar) bool { return want.Name == env.Name }) {
			desired.Env = append(desired.Env, env)
		}
	}
	current.Env = desired.Env
}

func validRunningPlacement(template *corev1.PodTemplateSpec, pods []watcherPod, placement watcherPlacement) bool {
	affinity := template.Spec.Affinity
	if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return false
	}
	terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	previous := map[string]bool{}
	for _, term := range terms {
		if len(term.MatchExpressions) != 0 || len(term.MatchFields) != 1 {
			return false
		}
		field := term.MatchFields[0]
		if field.Key != "metadata.name" || field.Operator != corev1.NodeSelectorOpIn || len(field.Values) != 1 {
			return false
		}
		host := field.Values[0]
		if taints, viable := placement.running[host]; !viable || !toleratesWatcherTaints(taints, template.Spec.Tolerations, true) {
			return false
		}
		previous[host] = true
	}
	for _, host := range placement.schedulable {
		if !previous[host] {
			return false
		}
	}
	return slices.ContainsFunc(pods, func(observed watcherPod) bool {
		pod := observed.pod
		return observed.matches(template) && podIsReady(pod) && previous[pod.Spec.NodeName] && !slices.Contains(placement.schedulable, pod.Spec.NodeName) && placement.permits(pod)
	})
}

// A watcher is current if its ReplicaSet still uses the Deployment template.
type watcherPod struct {
	pod      *corev1.Pod
	template *corev1.PodTemplateSpec
	unknown  bool
	events   []corev1.Event
}

func (p watcherPod) matches(template *corev1.PodTemplateSpec) bool {
	return p.template != nil && apiequality.Semantic.DeepEqual(template, p.template)
}

func (r *StorageBasedRemediationConfigReconciler) watcherReplicaTemplate(ctx context.Context, pod *corev1.Pod, deployment *appsv1.Deployment) (*corev1.PodTemplateSpec, error) {
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return nil, nil
	}
	rs := &appsv1.ReplicaSet{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, rs); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if rs.UID != owner.UID || !ownedBy(rs, deployment.UID) {
		return nil, nil
	}
	delete(rs.Spec.Template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return &rs.Spec.Template, nil
}

func (r *StorageBasedRemediationConfigReconciler) readWatcherPods(ctx context.Context, deployment *appsv1.Deployment) ([]watcherPod, error) {
	var pods corev1.PodList
	if err := r.liveReader().List(ctx, &pods, client.InNamespace(deployment.Namespace), client.MatchingLabels(deployment.Spec.Selector.MatchLabels)); err != nil {
		return nil, err
	}
	observed := make([]watcherPod, 0, len(pods.Items))
	var readErr error
	var events *corev1.EventList
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.UID == "" || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		template, err := r.watcherReplicaTemplate(ctx, pod, deployment)
		state := watcherPod{pod: pod, template: template, unknown: err != nil}
		if err != nil {
			readErr = err
		}
		if state.matches(&deployment.Spec.Template) && !podIsReady(pod) {
			if events == nil {
				events = &corev1.EventList{}
				if err := r.liveReader().List(ctx, events, client.InNamespace(pod.Namespace)); err != nil {
					readErr = err
				}
			}
			for _, event := range events.Items {
				if event.InvolvedObject.UID == pod.UID {
					state.events = append(state.events, event)
				}
			}
		}
		observed = append(observed, state)
	}
	return observed, readErr
}

func podIsReady(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
	})
}

func readyWatcherUID(deployment *appsv1.Deployment, pods []watcherPod, placement watcherPlacement, group watcherGroup, result *structuralResult) types.UID {
	var uid types.UID
	count := 0
	for _, observed := range pods {
		if !observed.matches(&deployment.Spec.Template) {
			continue
		}
		pod := observed.pod
		if podIsReady(pod) && placement.permits(pod) {
			uid = pod.UID
			count++
			continue
		}
		for _, event := range observed.events {
			cause := fmt.Sprintf("Pod %s reports %s", pod.Name, event.Reason)
			if event.Message != "" {
				cause += ": " + event.Message
			}
			if event.Reason == "FailedScheduling" && pod.Spec.NodeName == "" {
				result.warn("SchedulingFailed", group.eventScope(), cause)
			}
			if watcherVolumeEvent(event.Reason) {
				result.warn("VolumeSetupFailed", group.eventScope(), cause)
			}
		}
	}
	if count != 1 {
		result.warn("PodNotReady", group.eventScope(), "No unique ready watcher Pod from the current Deployment template")
		return ""
	}
	return uid
}

// Only the currently authorized Pod can retain authority during a replacement.
func existingWatcherValid(pods []watcherPod, placement watcherPlacement, assignment blockpernode.WatcherTargets, target blockpernode.WatcherTarget, uid types.UID, preserveUnknown bool) bool {
	if target.Probe == nil || target.Timing == nil {
		return false
	}
	for _, observed := range pods {
		pod := observed.pod
		if pod.UID != uid || !podIsReady(pod) || !(placement.permits(pod) || preserveUnknown && placement.possiblyPermits(pod)) {
			continue
		}
		if observed.template == nil && !(preserveUnknown && observed.unknown) {
			return false
		}
		previous, valid := watcherPodAssignment(&pod.Spec, pod.Spec.NodeName)
		return valid && previous.ConfigUID == assignment.ConfigUID && previous.Group == assignment.Group &&
			slices.ContainsFunc(previous.Targets, func(old blockpernode.WatcherTarget) bool { return apiequality.Semantic.DeepEqual(old, target) })
	}
	return false
}

func watcherPodAssignment(spec *corev1.PodSpec, host string) (blockpernode.WatcherTargets, bool) {
	var assignment blockpernode.WatcherTargets
	for i := range spec.Containers {
		container := &spec.Containers[i]
		if container.Name != watcherAccountName {
			continue
		}
		for _, env := range container.Env {
			if env.Name != blockpernode.TargetsEnv {
				continue
			}
			valid := json.Unmarshal([]byte(env.Value), &assignment) == nil && assignment.Validate(host) == nil && validateWatcherDevices(assignment, spec, container) == nil
			return assignment, valid
		}
	}
	return assignment, false
}
