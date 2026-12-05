package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

const (
	watcherGroupLabel  = "sbr.medik8s.io/watcher-group"
	placementRepair    = "sbr.medik8s.io/placement-repair-for"
	watcherAccountName = "sbr-watcher"
	watcherRoleName    = "sbr-operator-sbr-watcher-role"
	privilegedSCCRole  = "sbr-operator-sbr-agent-privileged-scc"
)

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods;persistentvolumeclaims;persistentvolumes;events,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses;csinodes;csidrivers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete

type watcherGroup struct {
	ID    string
	Nodes []corev1.Node
}
type topologyValue struct {
	Key     string
	Present bool
	Value   string
}

func watcherGroups(config *api.StorageBasedRemediationConfig, nodes []corev1.Node) ([]watcherGroup, int) {
	keys := []string{corev1.LabelTopologyRegion, corev1.LabelTopologyZone}
	custom := append([]string(nil), config.Spec.GetWatcherGroupLabels()...)
	sort.Strings(custom)
	for _, key := range custom {
		if key != corev1.LabelTopologyRegion && key != corev1.LabelTopologyZone {
			keys = append(keys, key)
		}
	}
	partitions := map[string][]corev1.Node{}
	incomplete := 0
	for _, node := range nodes {
		missing := node.UID == ""
		for _, key := range custom {
			if _, ok := node.Labels[key]; !ok {
				missing = true
			}
		}
		if missing {
			incomplete++
			continue
		}
		values := make([]topologyValue, 0, len(keys))
		for _, key := range keys {
			value, present := node.Labels[key]
			values = append(values, topologyValue{Key: key, Present: present, Value: value})
		}
		encoded, _ := json.Marshal(values)
		partitions[string(encoded)] = append(partitions[string(encoded)], node)
	}
	partitionKeys := make([]string, 0, len(partitions))
	for key := range partitions {
		partitionKeys = append(partitionKeys, key)
	}
	sort.Strings(partitionKeys)
	var groups []watcherGroup
	size := int(config.Spec.GetWatcherGroupSize())
	if size < 1 {
		size = 1
	}
	for _, partition := range partitionKeys {
		members := partitions[partition]
		sort.Slice(members, func(i, j int) bool { return members[i].Name < members[j].Name })
		for offset := 0; offset < len(members); offset += size {
			data, _ := json.Marshal([]string{partition, strconv.Itoa(offset / size)})
			hash := sha256.Sum256(data)
			groups = append(groups, watcherGroup{ID: hex.EncodeToString(hash[:16]), Nodes: members[offset:min(offset+size, len(members))]})
		}
	}
	return groups, incomplete
}

func (r *StorageBasedRemediationConfigReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func selectedNodes(config *api.StorageBasedRemediationConfig, nodes []corev1.Node) []corev1.Node {
	selector := labels.SelectorFromSet(config.Spec.GetNodeSelector())
	var selected []corev1.Node
	for _, node := range nodes {
		if node.DeletionTimestamp == nil && node.Labels[corev1.LabelOSStable] == "linux" && selector.Matches(labels.Set(node.Labels)) {
			selected = append(selected, node)
		}
	}
	return selected
}

// liveAssignmentNode rejects a stale selection and preserves unrelated Node updates.
func (r *StorageBasedRemediationConfigReconciler) liveAssignmentNode(ctx context.Context, config *api.StorageBasedRemediationConfig, expected *corev1.Node) (*corev1.Node, error) {
	node := &corev1.Node{}
	if err := r.liveReader().Get(ctx, types.NamespacedName{Name: expected.Name}, node); err != nil {
		return nil, err
	}
	conflict := func() (*corev1.Node, error) {
		return nil, apierrors.NewConflict(corev1.Resource("nodes"), node.Name, fmt.Errorf("Node selection or assignment changed"))
	}
	if node.UID != expected.UID || !apiequality.Semantic.DeepEqual(node.DeletionTimestamp, expected.DeletionTimestamp) {
		return conflict()
	}
	for _, key := range []string{blockpernode.OwnerAnnotation, blockpernode.GroupAnnotation, blockpernode.AssignmentAnnotation} {
		if node.Annotations[key] != expected.Annotations[key] {
			return conflict()
		}
	}
	keys := append([]string{corev1.LabelOSStable, corev1.LabelTopologyRegion, corev1.LabelTopologyZone}, config.Spec.GetWatcherGroupLabels()...)
	for key := range config.Spec.GetNodeSelector() {
		keys = append(keys, key)
	}
	for _, key := range keys {
		value, exists := node.Labels[key]
		old, existed := expected.Labels[key]
		if value != old || exists != existed {
			return conflict()
		}
	}
	return node, nil
}

func (r *StorageBasedRemediationConfigReconciler) updateNodeAssignment(ctx context.Context, config *api.StorageBasedRemediationConfig, expected *corev1.Node, phase, group string) (*corev1.Node, error) {
	node, err := r.liveAssignmentNode(ctx, config, expected)
	if err != nil {
		return nil, err
	}
	oldValue := node.Annotations[blockpernode.OwnerAnnotation]
	owner := blockpernode.ConfigurationOwner{}
	if oldValue != "" {
		var err error
		owner, err = blockpernode.DecodeOwner(oldValue)
		if err != nil || owner.NodeUID != node.UID {
			return nil, fmt.Errorf("invalid existing owner on Node %s", node.Name)
		}
		if owner.ConfigUID != config.UID && owner.Phase != blockpernode.Released {
			return nil, fmt.Errorf("Node %s retains another configuration owner", node.Name)
		}
	}
	if phase != blockpernode.Active && owner.ConfigUID != config.UID {
		return nil, fmt.Errorf("Node %s is not owned by this configuration", node.Name)
	}
	if phase == blockpernode.Active && owner.Phase != blockpernode.Active {
		switch owner.Phase {
		case "", blockpernode.Released:
			owner.OwnershipGeneration = string(uuid.NewUUID())
		default:
			return nil, fmt.Errorf("Node %s has not completed retirement", node.Name)
		}
	}
	// Older publishers cannot validate probe assignments. Revoke them during migration.
	owner.Version, owner.NodeUID, owner.ConfigUID, owner.Phase = 2, node.UID, config.UID, phase
	encoded, _ := json.Marshal(owner)
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	// A configured topology or selector label belongs to the administrator.
	_, selectorInput := config.Spec.NodeSelector[blockpernode.GroupAnnotation]
	manageLabel := !selectorInput && !slices.Contains(config.Spec.WatcherGroupLabels, blockpernode.GroupAnnotation)
	assignmentChanged := node.Annotations[blockpernode.OwnerAnnotation] != string(encoded) || node.Annotations[blockpernode.GroupAnnotation] != group
	if !assignmentChanged && (!manageLabel || node.Labels[blockpernode.GroupAnnotation] == group) {
		return node, nil
	}
	if assignmentChanged {
		delete(node.Annotations, blockpernode.AssignmentAnnotation)
	}
	if manageLabel {
		if group == "" {
			delete(node.Labels, blockpernode.GroupAnnotation)
		} else {
			if node.Labels == nil {
				node.Labels = map[string]string{}
			}
			node.Labels[blockpernode.GroupAnnotation] = group
		}
	}
	node.Annotations[blockpernode.OwnerAnnotation] = string(encoded)
	if group == "" {
		delete(node.Annotations, blockpernode.GroupAnnotation)
	} else {
		node.Annotations[blockpernode.GroupAnnotation] = group
	}
	if err := r.Update(ctx, node); err != nil {
		return nil, err
	}
	return node, nil
}

func (r *StorageBasedRemediationConfigReconciler) saveProbeAssignment(ctx context.Context, expected *corev1.Node, config *api.StorageBasedRemediationConfig, probe *blockpernode.ProbeMapping, watcherUID types.UID) error {
	current := blockpernode.AssignedProbe(expected)
	var value string
	if probe == nil {
		if expected.Annotations[blockpernode.AssignmentAnnotation] == "" {
			return nil
		}
	} else {
		next := blockpernode.HeartbeatAssignment{NodeUID: expected.UID, ConfigUID: config.UID, AgentPodUID: probe.AgentPodUID, ClaimUID: probe.ClaimUID, WatcherPodUID: watcherUID, Generation: current.Generation}
		if current == next && current.Generation != "" {
			return nil
		}
		next.Generation = string(uuid.NewUUID())
		encoded, err := json.Marshal(next)
		if err != nil {
			return err
		}
		value = string(encoded)
	}
	node, err := r.liveAssignmentNode(ctx, config, expected)
	if err != nil {
		return err
	}
	if value == "" {
		delete(node.Annotations, blockpernode.AssignmentAnnotation)
	} else {
		node.Annotations[blockpernode.AssignmentAnnotation] = value
	}
	if err := r.Update(ctx, node); err != nil {
		return err
	}
	*expected = *node
	return nil
}

type structuralResult struct {
	targets, mapped, groups, ready int
	failures                       map[string]bool
	warnings                       map[watcherWarning]bool
	unavailable                    bool
}

type watcherWarning struct{ reason, message string }

func newStructuralResult() *structuralResult {
	return &structuralResult{failures: map[string]bool{}, warnings: map[watcherWarning]bool{}}
}

func (s *structuralResult) warn(reason, scope, cause string) {
	s.failures[reason] = true
	s.warnings[watcherWarning{reason, scope + ": " + cause}] = true
}

func (g watcherGroup) eventScope() string {
	names := make([]string, 0, len(g.Nodes))
	for _, node := range g.Nodes {
		names = append(names, node.Name)
	}
	return fmt.Sprintf("Watcher group %s, target Nodes %s", g.ID, strings.Join(names, ", "))
}

func (s *structuralResult) condition() (metav1.ConditionStatus, string, string) {
	message := fmt.Sprintf("targets=%d mappedProbes=%d groups=%d readyGroups=%d", s.targets, s.mapped, s.groups, s.ready)
	if s.failures["RetirementPending"] {
		return metav1.ConditionFalse, "RetirementPending", "Watcher authority revoked for retiring targets. Agent or peer retirement requires confirmation."
	}
	if s.unavailable {
		return metav1.ConditionUnknown, "StateUnavailable", message
	}
	if s.failures["SingleConfigurationRequired"] {
		return metav1.ConditionFalse, "SingleConfigurationRequired", "BlockPerNode requires exactly one StorageBasedRemediationConfig across all namespaces"
	}
	for _, reason := range []string{"AssignmentIncomplete", "ProbeClaimUnavailable", "NoEligibleHost", "SchedulingFailed", "VolumeSetupFailed", "PodNotReady"} {
		if s.failures[reason] {
			return metav1.ConditionFalse, reason, message
		}
	}
	if s.targets == 0 {
		return metav1.ConditionTrue, "NoTargets", message
	}
	if s.ready < s.groups {
		return metav1.ConditionFalse, "PodNotReady", message
	}
	return metav1.ConditionTrue, "Ready", message
}

func (r *StorageBasedRemediationConfigReconciler) writeWatcherStatus(ctx context.Context, config *api.StorageBasedRemediationConfig, result *structuralResult) error {
	if !result.unavailable || len(result.warnings) != 0 {
		previous := r.watcherWarnings[config.UID]
		for warning := range result.warnings {
			if !previous[warning] {
				r.emitEvent(config, corev1.EventTypeWarning, warning.reason, warning.message)
			}
		}
		if result.unavailable {
			for warning := range previous {
				result.warnings[warning] = true
			}
		}
		if len(result.warnings) == 0 {
			delete(r.watcherWarnings, config.UID)
		} else {
			if r.watcherWarnings == nil {
				r.watcherWarnings = map[types.UID]map[watcherWarning]bool{}
			}
			r.watcherWarnings[config.UID] = result.warnings
		}
	}
	status, reason, message := result.condition()
	previous := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
	if previous != nil && previous.Status == status && previous.Reason == reason && previous.Message == message && previous.ObservedGeneration == config.Generation {
		return nil
	}
	config.SetCondition(api.SBRConfigConditionWatcherResourcesReady, status, reason, message)
	return r.Status().Update(ctx, config)
}

func (r *StorageBasedRemediationConfigReconciler) ensureWatcherPermissions(ctx context.Context, config *api.StorageBasedRemediationConfig) error {
	openShift, err := r.detectOpenShift(ctrl.LoggerFrom(ctx))
	if err != nil {
		return err
	}
	if err := r.ensureWatcherRole(ctx); err != nil {
		return err
	}
	if err := r.ensurePerNodePermissions(ctx, config, watcherAccountName, watcherRoleName,
		fmt.Errorf("watcher service account belongs to another owner"), fmt.Errorf("watcher binding belongs to another owner")); err != nil {
		return err
	}
	if !openShift {
		return nil
	}
	name := watcherSCCBindingName(config.Namespace)
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		if binding.ResourceVersion != "" && binding.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
			return fmt.Errorf("watcher SCC binding belongs to another owner")
		}
		binding.Labels = map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID), "app.kubernetes.io/managed-by": SBROperatorName}
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: privilegedSCCRole}
		binding.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: watcherAccountName, Namespace: config.Namespace}}
		return nil
	})
	return err
}

// ensureWatcherRole creates the shared, read-only watcher ClusterRole. OLM may
// install the bundle copy, but the operator must not depend on that: a missing
// role leaves every BlockPerNode configuration unable to reconcile.
func (r *StorageBasedRemediationConfigReconciler) ensureWatcherRole(ctx context.Context) error {
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: watcherRoleName}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, role, func() error {
		if role.Labels == nil {
			role.Labels = map[string]string{}
		}
		role.Labels["app.kubernetes.io/name"] = watcherAccountName
		role.Labels["app.kubernetes.io/part-of"] = SBROperatorName
		role.Labels["app.kubernetes.io/managed-by"] = SBROperatorName
		role.Rules = []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{""}, Resources: []string{"nodes/status"}, Verbs: []string{"patch"}},
		}
		return nil
	})
	return err
}

func watcherSCCBindingName(namespace string) string {
	return "sbr-watcher-privileged-scc-" + namespace
}

// ensurePerNodePermissions binds each watcher or future agent account to its role under the configuration UID.
func (r *StorageBasedRemediationConfigReconciler) ensurePerNodePermissions(ctx context.Context, config *api.StorageBasedRemediationConfig, name, clusterRole string, serviceAccountOwnershipError, bindingOwnershipError error) error {
	managed := map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID), "app.kubernetes.io/managed-by": SBROperatorName}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: config.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		if sa.ResourceVersion != "" && sa.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
			return serviceAccountOwnershipError
		}
		sa.Labels = managed
		return nil
	})
	if err != nil {
		return err
	}
	binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, binding, func() error {
		if binding.ResourceVersion != "" && binding.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
			return bindingOwnershipError
		}
		binding.Labels = managed
		binding.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole}
		binding.Subjects = []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: config.Namespace}}
		return nil
	})
	return err
}

func (r *StorageBasedRemediationConfigReconciler) reconcileBlockPerNode(ctx context.Context, config *api.StorageBasedRemediationConfig, image string) (ctrl.Result, error) {
	result := newStructuralResult()
	requeue := ctrl.Result{RequeueAfter: 30 * time.Second}
	var nodes corev1.NodeList
	if err := r.List(ctx, &nodes); err != nil {
		result.unavailable = true
		_ = r.writeWatcherStatus(ctx, config, result)
		return requeue, err
	}
	targets := selectedNodes(config, nodes.Items)
	result.targets = len(targets)
	selected := map[types.UID]bool{}
	for _, node := range targets {
		selected[node.UID] = true
	}
	retiring := map[types.UID]bool{}
	needsCleanup := false
	for _, node := range nodes.Items {
		owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		owned := err == nil && owner.NodeUID == node.UID && owner.ConfigUID == config.UID
		if !owned {
			owner = blockpernode.ConfigurationOwner{NodeUID: node.UID}
		}
		pending := nodeRetirementPending(config.Status.Retirement, owner)
		cleanup := owned && owner.Phase != blockpernode.Released && (!selected[node.UID] || owner.Phase != blockpernode.Active || pending)
		if cleanup || pending {
			retiring[node.UID] = true
		}
		needsCleanup = needsCleanup || cleanup
	}
	if len(retiring) != 0 {
		for _, node := range targets {
			if retiring[node.UID] {
				result.warn("RetirementPending", "Target Node "+node.Name, "Previous assignment is retiring")
			}
		}
		if needsCleanup {
			cleanup, err := r.cleanupWatcherConfiguration(ctx, config, false)
			if err != nil {
				_ = r.writeWatcherStatus(ctx, config, result)
				return cleanup, err
			}
		}
		targets = slices.DeleteFunc(targets, func(node corev1.Node) bool { return retiring[node.UID] })
	}
	if retirementInventoryPending(config.Status.Retirement) {
		result.failures["RetirementPending"] = true
		return requeue, r.writeWatcherStatus(ctx, config, result)
	}
	active, err := soleBlockPerNodeConfig(ctx, r.liveReader())
	if err != nil {
		result.unavailable = true
		_ = r.writeWatcherStatus(ctx, config, result)
		return requeue, err
	}
	if active == nil || active.UID != config.UID {
		result.failures["SingleConfigurationRequired"] = true
		return requeue, r.writeWatcherStatus(ctx, config, result)
	}
	if controllerutil.AddFinalizer(config, StorageBasedRemediationConfigFinalizerName) {
		return ctrl.Result{Requeue: true}, r.Update(ctx, config)
	}
	groups, _ := watcherGroups(config, targets)
	result.groups = len(groups)
	// Targets without required labels retain ownership, but receive no group assignment.
	assigned := map[types.UID]string{}
	for _, group := range groups {
		for _, node := range group.Nodes {
			assigned[node.UID] = group.ID
		}
	}
	updated := map[types.UID]corev1.Node{}
	for i := range targets {
		node, e := r.updateNodeAssignment(ctx, config, &targets[i], blockpernode.Active, assigned[targets[i].UID])
		if e != nil {
			result.warn("AssignmentIncomplete", "Target Node "+targets[i].Name, "Could not update the Node assignment")
			_ = r.writeWatcherStatus(ctx, config, result)
			return requeue, e
		}
		if assigned[node.UID] == "" {
			result.warn("AssignmentIncomplete", "Target Node "+node.Name, "Node identity or required grouping label is missing")
			if err := r.saveProbeAssignment(ctx, node, config, nil, ""); err != nil {
				return requeue, err
			}
		}
		updated[node.UID] = *node
	}
	if err := r.ensureWatcherPermissions(ctx, config); err != nil {
		return requeue, err
	}
	actual, producerErr := r.ensureAgentDaemonSet(ctx, config, image)
	discoveryErr := producerErr
	if producerErr != nil {
		result.unavailable = true
	}
	wanted := map[string]bool{}
	for _, group := range groups {
		name := watcherAccountName + "-" + group.ID
		wanted[name] = true
		for i := range group.Nodes {
			group.Nodes[i] = updated[group.Nodes[i].UID]
		}
		if err := r.reconcileWatcherGroup(ctx, config, group, nodes.Items, actual, producerErr, name, image, result); err != nil {
			result.unavailable = true
			discoveryErr = err
		}
	}
	var deployments appsv1.DeploymentList
	if err := r.List(ctx, &deployments, client.InNamespace(config.Namespace), client.MatchingLabels{blockpernode.ConfigurationUIDLabel: string(config.UID)}); err != nil {
		return requeue, err
	}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if d.Labels[watcherGroupLabel] != "" && !wanted[d.Name] && ownedBy(d, config.UID) {
			if err := r.Delete(ctx, d, client.Preconditions{UID: &d.UID, ResourceVersion: &d.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) {
				return requeue, err
			}
		}
	}
	if err := r.writeWatcherStatus(ctx, config, result); err != nil {
		return requeue, err
	}
	return requeue, discoveryErr
}

// An externally managed producer with the configuration UID can supply probes during migration.
func (r *StorageBasedRemediationConfigReconciler) ensureAgentDaemonSet(ctx context.Context, config *api.StorageBasedRemediationConfig, image string) (*appsv1.DaemonSet, error) {
	desired := r.buildDaemonSet(config, image)
	actual := &appsv1.DaemonSet{}
	err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(desired), actual)
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		r.emitEventf(config, EventTypeWarning, ReasonDaemonSetError, "Failed to read agent DaemonSet %s: %v", desired.Name, err)
		return nil, err
	}
	if !missing {
		if actual.DeletionTimestamp != nil || actual.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
			return nil, nil
		}
		if !managedProbeDaemonSet(config, actual) {
			return actual, nil
		}
	}
	if err := r.ensureAgentPermissions(ctx, config, ctrl.LoggerFrom(ctx)); err != nil {
		return nil, err
	}
	if missing {
		if err := controllerutil.SetControllerReference(config, desired, r.Scheme); err != nil {
			return nil, err
		}
		actual = desired
		err = r.Create(ctx, actual)
	} else {
		if retirement := config.Status.Retirement; retirement != nil && retirement.Phase != blockpernode.Released {
			return actual, nil
		}
		// The API defaults the Pod template. Compare the fields the controller specifies before updating it.
		if apiequality.Semantic.DeepDerivative(desired.Spec, actual.Spec) &&
			apiequality.Semantic.DeepEqual(desired.Spec.Template.Spec.NodeSelector, actual.Spec.Template.Spec.NodeSelector) &&
			slices.Equal(desired.Spec.Template.Spec.Containers[0].Args, actual.Spec.Template.Spec.Containers[0].Args) {
			return actual, nil
		}
		actual.Spec = desired.Spec
		err = r.Update(ctx, actual)
	}
	if err != nil {
		r.emitEventf(config, EventTypeWarning, ReasonDaemonSetError, "Failed to reconcile agent DaemonSet %s: %v", actual.Name, err)
		return nil, err
	}
	return actual, nil
}

func managedProbeDaemonSet(config *api.StorageBasedRemediationConfig, daemon *appsv1.DaemonSet) bool {
	return daemon.Name == "sbr-agent-"+config.Name && ownedBy(daemon, config.UID) &&
		daemon.Labels[blockpernode.ConfigurationUIDLabel] == string(config.UID) &&
		slices.ContainsFunc(daemon.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == blockpernode.ProbeVolume && v.Ephemeral != nil
		})
}

// ownedBy checks the controlling UID so the watcher and future agent can reject same-name replacements.
func ownedBy(object metav1.Object, uid types.UID) bool {
	ref := metav1.GetControllerOf(object)
	return ref != nil && ref.UID == uid
}

func (r *StorageBasedRemediationConfigReconciler) discoverProbe(ctx context.Context, config *api.StorageBasedRemediationConfig, daemon *appsv1.DaemonSet, node *corev1.Node, index int) (*blockpernode.ProbeMapping, *blockpernode.ProbeTiming, *corev1.PersistentVolume, error) {
	if daemon == nil {
		return nil, nil, nil, nil
	}
	var pods corev1.PodList
	if err := r.liveReader().List(ctx, &pods, client.InNamespace(config.Namespace), client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
		return nil, nil, nil, err
	}
	var candidates []*corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName == node.Name && p.UID != "" && p.DeletionTimestamp == nil && !p.CreationTimestamp.Before(&node.CreationTimestamp) && ownedBy(p, daemon.UID) {
			candidates = append(candidates, p)
		}
	}
	if len(candidates) != 1 {
		return nil, nil, nil, nil
	}
	pod := candidates[0]
	claimName := ""
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == blockpernode.ProbeVolume && volume.Ephemeral != nil {
			claimName = pod.Name + "-" + volume.Name
		}
	}
	if claimName == "" {
		return nil, nil, nil, nil
	}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.liveReader().Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: claimName}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, err
	}
	if pvc.UID == "" || !ownedBy(pvc, pod.UID) || pvc.DeletionTimestamp != nil || pvc.Status.Phase != corev1.ClaimBound || pvc.Spec.VolumeName == "" || !validProbeSpec(pvc.Spec.StorageClassName, pvc.Spec.VolumeMode, pvc.Spec.AccessModes, config.Spec.SharedStorageClass) {
		return nil, nil, nil, nil
	}
	pv := &corev1.PersistentVolume{}
	if err := r.liveReader().Get(ctx, types.NamespacedName{Name: pvc.Spec.VolumeName}, pv); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil, nil
		}
		return nil, nil, nil, err
	}
	ref := pv.Spec.ClaimRef
	if pv.UID == "" || pv.DeletionTimestamp != nil || ref == nil || ref.UID != pvc.UID || ref.Namespace != pvc.Namespace || ref.Name != pvc.Name || !validProbeSpec(&pv.Spec.StorageClassName, pv.Spec.VolumeMode, pv.Spec.AccessModes, config.Spec.SharedStorageClass) || pv.Spec.CSI == nil || pv.Spec.CSI.Driver == "" {
		return nil, nil, nil, nil
	}
	values := map[string]string{}
	for _, container := range pod.Spec.Containers {
		if container.Name == "sbr-agent" {
			for _, env := range container.Env {
				if _, duplicate := values[env.Name]; duplicate || env.ValueFrom != nil {
					values[env.Name] = ""
				} else {
					values[env.Name] = env.Value
				}
			}
		}
	}
	timing, timingErr := blockpernode.ParseTiming(values)
	if timingErr != nil {
		timing = nil
	}
	mapping := &blockpernode.ProbeMapping{AgentPodUID: pod.UID, ClaimName: pvc.Name, ClaimUID: pvc.UID, DevicePath: blockpernode.DevicePath(index)}
	return mapping, timing, pv, nil
}

func validProbeSpec(class *string, mode *corev1.PersistentVolumeMode, access []corev1.PersistentVolumeAccessMode, expected string) bool {
	if class == nil || *class != expected || mode == nil || *mode != corev1.PersistentVolumeBlock {
		return false
	}
	for _, m := range access {
		if m == corev1.ReadWriteMany {
			return true
		}
	}
	return false
}

type watcherPlacement struct {
	schedulable []string
	running     map[string][]corev1.Taint
	unknown     map[string][]corev1.Taint
}

func (p watcherPlacement) permits(pod *corev1.Pod) bool {
	taints, available := p.running[pod.Spec.NodeName]
	return available && toleratesWatcherTaints(taints, pod.Spec.Tolerations, true)
}

func (p watcherPlacement) possiblyPermits(pod *corev1.Pod) bool {
	taints, available := p.unknown[pod.Spec.NodeName]
	return available && toleratesWatcherTaints(taints, pod.Spec.Tolerations, true)
}

func toleratesWatcherTaints(taints []corev1.Taint, tolerations []corev1.Toleration, running bool) bool {
	for i := range taints {
		taint := &taints[i]
		if taint.Effect != corev1.TaintEffectNoExecute && (running || taint.Effect != corev1.TaintEffectNoSchedule) {
			continue
		}
		if !slices.ContainsFunc(tolerations, func(t corev1.Toleration) bool { return t.ToleratesTaint(klog.Background(), taint, false) }) {
			return false
		}
	}
	return true
}

func (r *StorageBasedRemediationConfigReconciler) eligibleWatcherHosts(ctx context.Context, group watcherGroup, nodes []corev1.Node, pvs []*corev1.PersistentVolume, tolerations []corev1.Toleration) (watcherPlacement, error) {
	excluded := map[string]bool{}
	for _, node := range group.Nodes {
		excluded[node.Name] = true
	}
	placement := watcherPlacement{running: map[string][]corev1.Taint{}, unknown: map[string][]corev1.Taint{}}
	var readErr error
	for i := range nodes {
		node := &nodes[i]
		if excluded[node.Name] || node.DeletionTimestamp != nil || node.UID == "" || node.Labels[corev1.LabelOSStable] != "linux" {
			continue
		}
		if slices.ContainsFunc(pvs, func(pv *corev1.PersistentVolume) bool { return !volumeMatchesNode(pv, node) }) {
			continue
		}
		csi := &storagev1.CSINode{}
		if err := r.Get(ctx, types.NamespacedName{Name: node.Name}, csi); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			placement.unknown[node.Name] = node.Spec.Taints
			readErr = err
			continue
		}
		validOwner := false
		for _, owner := range csi.OwnerReferences {
			if owner.Kind == "Node" && owner.UID == node.UID {
				validOwner = true
			}
		}
		if !validOwner {
			continue
		}
		valid := true
		for _, pv := range pvs {
			registered := false
			for _, driver := range csi.Spec.Drivers {
				if pv.Spec.CSI != nil && driver.Name == pv.Spec.CSI.Driver {
					registered = true
				}
			}
			if !registered {
				valid = false
				break
			}
		}
		if valid {
			placement.running[node.Name] = node.Spec.Taints
			if !node.Spec.Unschedulable && toleratesWatcherTaints(node.Spec.Taints, tolerations, false) {
				placement.schedulable = append(placement.schedulable, node.Name)
			}
		}
	}
	sort.Strings(placement.schedulable)
	return placement, readErr
}

func volumeMatchesNode(pv *corev1.PersistentVolume, node *corev1.Node) bool {
	if pv.Spec.NodeAffinity == nil || pv.Spec.NodeAffinity.Required == nil {
		return true
	}
	for _, term := range pv.Spec.NodeAffinity.Required.NodeSelectorTerms {
		if len(term.MatchExpressions)+len(term.MatchFields) == 0 {
			continue
		}
		match := true
		for _, requirement := range term.MatchExpressions {
			if !matchesRequirement(requirement, node.Labels) {
				match = false
			}
		}
		for _, requirement := range term.MatchFields {
			if requirement.Key != "metadata.name" || !matchesRequirement(requirement, map[string]string{"metadata.name": node.Name}) {
				match = false
			}
		}
		if match {
			return true
		}
	}
	return false
}

func matchesRequirement(r corev1.NodeSelectorRequirement, values map[string]string) bool {
	v, present := values[r.Key]
	contains := false
	for _, item := range r.Values {
		if item == v {
			contains = true
		}
	}
	switch r.Operator {
	case corev1.NodeSelectorOpIn:
		return present && contains
	case corev1.NodeSelectorOpNotIn:
		return !present || !contains
	case corev1.NodeSelectorOpExists:
		return present
	case corev1.NodeSelectorOpDoesNotExist:
		return !present
	case corev1.NodeSelectorOpGt, corev1.NodeSelectorOpLt:
		if !present || len(r.Values) != 1 {
			return false
		}
		x, e1 := strconv.ParseInt(v, 10, 64)
		y, e2 := strconv.ParseInt(r.Values[0], 10, 64)
		return e1 == nil && e2 == nil && ((r.Operator == corev1.NodeSelectorOpGt && x > y) || (r.Operator == corev1.NodeSelectorOpLt && x < y))
	}
	return false
}

func podUIDEnv() corev1.EnvVar {
	return corev1.EnvVar{Name: blockpernode.PodUIDEnv, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}}
}

func buildWatcherDeployment(config *api.StorageBasedRemediationConfig, assignment blockpernode.WatcherTargets, hosts []string, image string) (*appsv1.Deployment, error) {
	if err := assignment.Validate(""); err != nil {
		return nil, err
	}
	data, _ := json.Marshal(assignment)
	managed := map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID), watcherGroupLabel: assignment.Group}
	container := corev1.Container{Name: "sbr-watcher", Image: image, Command: []string{"/usr/local/bin/sbr-watcher"}, Env: []corev1.EnvVar{{Name: blockpernode.TargetsEnv, Value: string(data)}, {Name: blockpernode.NodeNameEnv, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}}}, SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}}, Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi")}}}
	container.Env = append(container.Env, podUIDEnv())
	var volumes []corev1.Volume
	for index, target := range assignment.Targets {
		if target.Probe != nil {
			name := fmt.Sprintf("probe-%d", index)
			volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: target.Probe.ClaimName, ReadOnly: true}}})
			container.VolumeDevices = append(container.VolumeDevices, corev1.VolumeDevice{Name: name, DevicePath: target.Probe.DevicePath})
		}
	}
	terms := []corev1.NodeSelectorTerm{{}}
	if len(hosts) > 0 {
		terms = nil
		for _, host := range hosts {
			terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{host}}}})
		}
	}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: watcherAccountName + "-" + assignment.Group, Namespace: config.Namespace, Labels: managed}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: managed}, Strategy: appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType, RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: ptr.To(intstr.FromInt32(0)), MaxUnavailable: ptr.To(intstr.FromInt32(1))}}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: managed, Annotations: map[string]string{}}, Spec: corev1.PodSpec{ServiceAccountName: watcherAccountName, Containers: []corev1.Container{container}, Volumes: volumes, NodeSelector: map[string]string{corev1.LabelOSStable: "linux"}, Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms}}}}}}}
	return d, validateWatcherDevices(assignment, &d.Spec.Template.Spec, &container)
}

func validateWatcherDevices(assignment blockpernode.WatcherTargets, spec *corev1.PodSpec, container *corev1.Container) error {
	for index, target := range assignment.Targets {
		if target.Probe == nil {
			continue
		}
		name := fmt.Sprintf("probe-%d", index)
		deviceOK, claimOK := false, false
		for _, device := range container.VolumeDevices {
			if device.Name == name && device.DevicePath == target.Probe.DevicePath {
				deviceOK = true
			}
		}
		for _, volume := range spec.Volumes {
			if volume.Name == name && volume.PersistentVolumeClaim != nil && volume.PersistentVolumeClaim.ClaimName == target.Probe.ClaimName && volume.PersistentVolumeClaim.ReadOnly {
				claimOK = true
			}
		}
		if !deviceOK || !claimOK {
			return fmt.Errorf("probe devices do not match target %s", target.Name)
		}
	}
	return nil
}
