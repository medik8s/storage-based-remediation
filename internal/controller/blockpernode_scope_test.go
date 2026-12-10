package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/go-logr/logr"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func reconcileWatcherFixture(t *testing.T, r *StorageBasedRemediationConfigReconciler, config *api.StorageBasedRemediationConfig) {
	t.Helper()
	ctx := context.Background()
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatal(err)
	}
	if _, err := r.reconcileBlockPerNode(ctx, config, "image"); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatal(err)
	}
}

func TestWatcherWithoutProducerPodDoesNotAssignProbe(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	node := watcherNode("target")
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeConditionType(blockpernode.StorageCondition), Status: corev1.ConditionTrue, Reason: "ExistingFailure"}}
	original := node.Status.DeepCopy()
	r := watcherReconciler(config, &node)
	for range 2 {
		reconcileWatcherFixture(t, r, config)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&node), &node); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, &node.Status) {
		t.Fatal("watcher changed health without a producer")
	}
	if blockpernode.AssignedProbe(&node).Generation != "" {
		t.Fatal("watcher assigned an absent probe")
	}
	for _, list := range []client.ObjectList{&appsv1.DaemonSetList{}, &corev1.PersistentVolumeClaimList{}} {
		if err := r.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		switch v := list.(type) {
		case *appsv1.DaemonSetList:
			if len(v.Items) != 1 || !managedProbeDaemonSet(config, &v.Items[0]) {
				t.Fatal("expected a managed producer DaemonSet")
			}
		case *corev1.PersistentVolumeClaimList:
			if len(v.Items) != 0 {
				t.Fatal("watcher created a probe claim")
			}
		}
	}
	for _, obj := range []client.Object{&corev1.ServiceAccount{}, &rbacv1.ClusterRoleBinding{}} {
		key := client.ObjectKey{Name: "sbr-per-node-agent"}
		if _, ok := obj.(*corev1.ServiceAccount); ok {
			key.Namespace = config.Namespace
		}
		if err := r.Get(ctx, key, obj); !apierrors.IsNotFound(err) {
			t.Fatalf("watcher granted agent permissions: %v", err)
		}
	}
	condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
	if condition == nil || condition.Status != metav1.ConditionFalse {
		t.Fatalf("missing unavailable status: %+v", condition)
	}
}

func TestWatcherDiscoversExternalProducerWithoutChangingIt(t *testing.T) {
	ctx := context.Background()
	config, node, daemon, pod, claim, pv := probeObjects()
	r := watcherReconciler(config, node)
	for _, obj := range []client.Object{daemon, pod, claim, pv} {
		if err := r.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	before := daemon.DeepCopy()
	reconcileWatcherFixture(t, r, config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
		t.Fatal(err)
	}
	assignment := blockpernode.AssignedProbe(node)
	if assignment.AgentPodUID != pod.UID || assignment.ClaimUID != claim.UID {
		t.Fatalf("external producer not discovered: %+v", assignment)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, daemon) {
		t.Fatal("watcher modified the external agent DaemonSet")
	}
	daemon.Labels[blockpernode.ConfigurationUIDLabel] = "foreign-config"
	if err := r.Update(ctx, daemon); err != nil {
		t.Fatal(err)
	}
	foreign := daemon.DeepCopy()
	reconcileWatcherFixture(t, r, config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
		t.Fatal(err)
	}
	if blockpernode.AssignedProbe(node).Generation != "" {
		t.Fatal("foreign DaemonSet retained a probe assignment")
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(foreign, daemon) {
		t.Fatal("watcher changed the foreign DaemonSet")
	}
	daemon.Labels[blockpernode.ConfigurationUIDLabel] = string(config.UID)
	daemon.UID = "replacement-daemon"
	if err := r.Update(ctx, daemon); err != nil {
		t.Fatal(err)
	}
	reconcileWatcherFixture(t, r, config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
		t.Fatal(err)
	}
	if blockpernode.AssignedProbe(node).Generation != "" {
		t.Fatal("same-name DaemonSet replacement accepted the previous agent Pod")
	}
}

func TestWatcherCleanupReleasesOnlyWatcherResources(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		name := "deselect"
		if deleting {
			name = "delete"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			config := watcherConfig()
			config.Spec.NodeSelector = map[string]string{"selected": "true"}
			node := watcherNode("target")
			ownerFor(config, &node, "group")
			node.Annotations["unrelated"] = "preserve"
			node.Labels[blockpernode.GroupAnnotation] = "group"
			raw, _ := json.Marshal(blockpernode.HeartbeatAssignment{NodeUID: node.UID, ConfigUID: config.UID, AgentPodUID: "agent", ClaimUID: "claim", WatcherPodUID: "watcher", Generation: "assignment"})
			node.Annotations[blockpernode.AssignmentAnnotation] = string(raw)
			deployment, _, _ := currentWatcherFixture()
			deployment.Labels[blockpernode.ConfigurationUIDLabel] = string(config.UID)
			deployment.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(config, api.GroupVersion.WithKind("StorageBasedRemediationConfig"))}
			r := watcherReconciler(config, &node, deployment)
			if err := r.ensureWatcherPermissions(ctx, config); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
					t.Fatal(err)
				}
				if _, err := r.cleanupWatcherConfiguration(ctx, config, deleting, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(&node), &node); err != nil {
				t.Fatal(err)
			}
			owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
			if err != nil || owner.Phase != blockpernode.Released {
				t.Fatalf("watcher owner not released: %+v %v", owner, err)
			}
			if node.Annotations[blockpernode.AssignmentAnnotation] != "" || node.Annotations[blockpernode.GroupAnnotation] != "" || node.Labels[blockpernode.GroupAnnotation] != "" || node.Annotations["unrelated"] != "preserve" {
				t.Fatalf("incorrect Node cleanup: %+v", node.ObjectMeta)
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(deployment), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				t.Fatalf("obsolete watcher remains: %v", err)
			}
			if deleting && len(config.Finalizers) != 0 {
				t.Fatal("watcher cleanup retained its finalizer")
			}
			if !deleting && len(config.Finalizers) != 1 {
				t.Fatal("deselection removed the configuration finalizer")
			}
		})
	}
}

func TestWatcherCleanupPreservesLegacyAgentAndRecords(t *testing.T) {
	for _, legacy := range []string{"records", "daemon", "pod"} {
		t.Run(legacy, func(t *testing.T) {
			ctx := context.Background()
			config := watcherConfig()
			node := watcherNode("target")
			ownerFor(config, &node, "group")
			objects := []client.Object{config, &node}
			var workload client.Object
			switch legacy {
			case "records":
				config.Status.Retirement = &api.RetirementStatus{Phase: blockpernode.Shutdown, ReleaseChecks: []api.RetirementReleaseCheck{{NodeName: node.Name, NodeUID: string(node.UID), OwnershipGeneration: "generation"}}, OutstandingChecks: []string{"legacy release"}}
			case "daemon":
				workload = &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "sbr-agent-" + config.Name, Namespace: config.Namespace, UID: "legacy-agent", Labels: map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID)}}}
			case "pod":
				workload = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "legacy-agent", Namespace: config.Namespace, UID: "legacy-agent", Labels: map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID)}}, Spec: corev1.PodSpec{NodeName: node.Name, Containers: []corev1.Container{{Name: "sbr-agent"}}}}
			}
			if workload != nil {
				objects = append(objects, workload)
			}
			records := config.Status.Retirement.DeepCopy()
			r := watcherReconciler(objects...)
			if workload != nil {
				if err := r.Get(ctx, client.ObjectKeyFromObject(workload), workload); err != nil {
					t.Fatal(err)
				}
			}
			var before client.Object
			if workload != nil {
				before = workload.DeepCopyObject().(client.Object)
			}
			for range 2 {
				if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
					t.Fatal(err)
				}
				if _, err := r.cleanupWatcherConfiguration(ctx, config, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			if len(config.Finalizers) != 1 || !reflect.DeepEqual(records, config.Status.Retirement) {
				t.Fatal("watcher cleanup removed legacy obligations")
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(&node), &node); err != nil {
				t.Fatal(err)
			}
			owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
			if err != nil || owner.Phase == blockpernode.Released || node.Annotations[blockpernode.AssignmentAnnotation] != "" {
				t.Fatalf("unsafe legacy cleanup: %+v %v", owner, err)
			}
			condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
			if condition == nil || condition.Reason != "RetirementPending" {
				t.Fatalf("legacy retirement not reported: %+v", condition)
			}
			if workload != nil {
				if err := r.Get(ctx, client.ObjectKeyFromObject(workload), workload); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(before, workload) {
					t.Fatal("watcher cleanup modified a legacy agent workload")
				}
			}
		})
	}
}

func TestWatcherDeletesOnlyVerifiedSharedDaemonSetBeforeReleasingConfig(t *testing.T) {
	ctx := context.Background()
	for _, workload := range []string{"shared", "external", "foreign"} {
		t.Run(workload, func(t *testing.T) {
			config := watcherConfig()
			config.Spec.SharedStorageClass = ""
			config.Spec.SharedStorageVolumeMode = ptr.To(api.SharedStorageVolumeModeFilesystem)
			r := watcherReconciler(config)
			daemon := r.buildDaemonSet(config, "image")
			daemon.UID = "shared-daemon"
			owner := metav1.NewControllerRef(config, api.GroupVersion.WithKind("StorageBasedRemediationConfig"))
			if workload == "foreign" {
				owner.UID = "other-config"
			}
			daemon.OwnerReferences = []metav1.OwnerReference{*owner}
			if workload == "external" {
				daemon.Labels[blockpernode.ConfigurationUIDLabel] = string(config.UID)
			}
			if err := r.Create(ctx, daemon); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ensureAgentRBAC(ctx, config, config.Namespace, logr.Discard()); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "shared-agent", Namespace: config.Namespace, UID: "shared-pod",
				Labels: daemon.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(daemon, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}},
				Spec: *daemon.Spec.Template.Spec.DeepCopy()}
			if err := r.Create(ctx, pod); err != nil {
				t.Fatal(err)
			}
			config.Spec.SharedStorageClass = "rwx"
			config.Spec.SharedStorageVolumeMode = ptr.To(api.SharedStorageVolumeModeBlockPerNode)
			if err := r.Update(ctx, config); err != nil {
				t.Fatal(err)
			}
			config.Status.Retirement = &api.RetirementStatus{
				Phase: blockpernode.Shutdown, InventoryComplete: true,
				ReleaseChecks: []api.RetirementReleaseCheck{{NodeUID: "target-uid", OwnershipGeneration: "generation"}},
				ShutdownChecks: []api.RetirementShutdownCheck{
					{NodeUID: "target-uid", PodUID: string(pod.UID), ContainerID: "runtime://agent", DisarmRequired: ptr.To(true)},
				},
			}
			if err := r.Status().Update(ctx, config); err != nil {
				t.Fatal(err)
			}
			if err := r.Delete(ctx, config, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
				t.Fatal(err)
			}
			reconcile := func() {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)}); err != nil {
					t.Fatal(err)
				}
			}
			bindingKey := client.ObjectKey{Name: "sbr-agent-" + config.Namespace + "-" + config.Name}
			checkPending := func() {
				t.Helper()
				if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil || len(config.Finalizers) != 1 {
					t.Fatalf("configuration finalizer missing while retirement is pending: %v", err)
				}
				if err := r.Get(ctx, bindingKey, &rbacv1.ClusterRoleBinding{}); err != nil {
					t.Fatalf("agent binding missing while retirement is pending: %v", err)
				}
			}
			reconcile()
			checkPending()
			if err := r.Get(ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil || !daemon.DeletionTimestamp.IsZero() {
				t.Fatalf("DaemonSet removal started before retirement completed: %v", err)
			}
			config.Status.Retirement.ReleaseChecks[0].Completed = true
			check := &config.Status.Retirement.ShutdownChecks[0]
			check.DisarmConfirmed = true
			check.TerminationEvidence = &api.RetirementTerminationEvidence{PodUID: check.PodUID, ContainerID: check.ContainerID}
			config.Status.Retirement.Phase = blockpernode.Released
			if err := r.Status().Update(ctx, config); err != nil {
				t.Fatal(err)
			}
			reconcile()
			err := r.Get(ctx, client.ObjectKeyFromObject(daemon), daemon)
			if workload != "shared" {
				if err != nil || !daemon.DeletionTimestamp.IsZero() {
					t.Fatalf("controller removed %s DaemonSet: %v", workload, err)
				}
				if workload == "external" {
					checkPending()
				}
				return
			}
			if !apierrors.IsNotFound(err) {
				t.Fatalf("controller did not delete the shared DaemonSet: %v", err)
			}
			reconcile()
			checkPending()
			// The fake client has no garbage collector to remove the DaemonSet Pod.
			if err := r.Delete(ctx, pod); err != nil {
				t.Fatal(err)
			}
			reconcile()
			if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); !apierrors.IsNotFound(err) {
				t.Fatalf("configuration retained after the Pod stopped: %v", err)
			}
			if err := r.Get(ctx, bindingKey, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
				t.Fatalf("agent binding retained after the Pod stopped: %v", err)
			}
		})
	}
}

func TestWatcherWaitsForRetirementInventoryBeforeGrantingAssignments(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	a, b, c := watcherNode("a"), watcherNode("b"), watcherNode("c")
	ownerFor(config, &a, "old-group")
	config.Status.Retirement = &api.RetirementStatus{Phase: blockpernode.Retiring,
		ReleaseChecks: []api.RetirementReleaseCheck{
			{NodeUID: string(a.UID), OwnershipGeneration: "generation"},
			{NodeUID: string(c.UID), OwnershipGeneration: "missing-owner"},
		},
	}
	r := watcherReconciler(config, &a, &b, &c)
	reconcileWatcherFixture(t, r, config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(&a), &a); err != nil {
		t.Fatal(err)
	}
	owner, err := blockpernode.DecodeOwner(a.Annotations[blockpernode.OwnerAnnotation])
	if err != nil || owner.Phase != blockpernode.Retiring {
		t.Fatalf("recorded retirement did not start: %+v %v", owner, err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&b), &b); err != nil || b.Annotations[blockpernode.OwnerAnnotation] != "" {
		t.Fatalf("Node without inventory received an assignment: %+v %v", b.Annotations, err)
	}
	if err := r.Get(ctx, client.ObjectKey{Name: watcherAccountName}, &rbacv1.ClusterRoleBinding{}); !apierrors.IsNotFound(err) {
		t.Fatalf("controller granted watcher permissions: %v", err)
	}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(ctx, deployments); err != nil || len(deployments.Items) != 0 {
		t.Fatalf("Deployments exist before the inventory completes: %d %v", len(deployments.Items), err)
	}
	condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "RetirementPending" {
		t.Fatalf("incomplete inventory status: %+v", condition)
	}
	config.Status.Retirement.InventoryComplete = true
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	reconcileWatcherFixture(t, r, config)
	if err := r.List(ctx, deployments); err != nil || len(deployments.Items) != 1 {
		t.Fatalf("expected one Deployment for the unaffected Node: %d %v", len(deployments.Items), err)
	}
	assignment, valid := watcherPodAssignment(&deployments.Items[0].Spec.Template.Spec, "")
	if !valid || len(assignment.Targets) != 1 || assignment.Targets[0].UID != b.UID {
		t.Fatalf("unexpected assignments after inventory completion: %+v", assignment)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&c), &c); err != nil || c.Annotations[blockpernode.OwnerAnnotation] != "" {
		t.Fatalf("Node with an outstanding release check received an owner: %+v %v", c.Annotations, err)
	}
	config.Status.Retirement.ReleaseChecks[1].Completed = true
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	reconcileWatcherFixture(t, r, config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(&c), &c); err != nil {
		t.Fatal(err)
	}
	owner, err = blockpernode.DecodeOwner(c.Annotations[blockpernode.OwnerAnnotation])
	if err != nil || owner.Phase != blockpernode.Active {
		t.Fatalf("Node with a completed release check did not receive an assignment: %+v %v", owner, err)
	}
}

func TestWatcherCleanupPreservesForeignResourcesAndAdministratorLabel(t *testing.T) {
	ctx := context.Background()
	config, replacement := watcherConfig(), watcherConfig()
	replacement.UID = "replacement-config"
	config.Spec.NodeSelector = map[string]string{blockpernode.GroupAnnotation: "other-group"}
	node := watcherNode("target")
	ownerFor(config, &node, "group")
	node.Labels[blockpernode.GroupAnnotation] = "administrator-value"
	deployment, _, _ := currentWatcherFixture()
	deployment.Labels[blockpernode.ConfigurationUIDLabel] = string(replacement.UID)
	deployment.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(replacement, api.GroupVersion.WithKind("StorageBasedRemediationConfig"))}
	r := watcherReconciler(config, &node, deployment)
	if err := r.ensureWatcherPermissions(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatal(err)
	}
	// Foreign permissions can prevent completion. They must remain unchanged.
	_, _ = r.cleanupWatcherConfiguration(ctx, config, true, nil)
	if err := r.Get(ctx, client.ObjectKeyFromObject(&node), &node); err != nil {
		t.Fatal(err)
	}
	if node.Labels[blockpernode.GroupAnnotation] != "administrator-value" {
		t.Fatal("watcher removed an administrator selector label")
	}
	for _, object := range []client.Object{deployment, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: watcherAccountName, Namespace: config.Namespace}}, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: watcherAccountName}}} {
		if err := r.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			t.Fatal(err)
		}
		if object.GetLabels()[blockpernode.ConfigurationUIDLabel] != string(replacement.UID) {
			t.Fatal("watcher cleanup changed a replacement configuration resource")
		}
	}
}

func TestDeselectReleasesOnlyTheNodeWhoseObligationsClear(t *testing.T) {
	ctx := context.Background()
	config, a, daemon, pod, _, _ := probeObjects()
	b := watcherNode("b")
	config.Spec.NodeSelector = map[string]string{"selected": "true"}
	b.Labels["selected"] = "true"
	ownerFor(config, a, "group")
	ownerFor(config, &b, "group")
	bPod := pod.DeepCopy()
	bPod.Name, bPod.UID, bPod.Spec.NodeName = "agent-b", "agent-b", b.Name
	config.Status.Retirement = &api.RetirementStatus{
		Phase: blockpernode.Shutdown, InventoryComplete: true,
		ReleaseChecks:  []api.RetirementReleaseCheck{{NodeName: a.Name, NodeUID: string(a.UID), OwnershipGeneration: "generation"}},
		ShutdownChecks: []api.RetirementShutdownCheck{{PodUID: string(pod.UID), NodeUID: string(a.UID), ContainerID: "test://agent", DisarmRequired: ptr.To(true)}},
	}
	r := watcherReconciler(config, a, &b, daemon, pod, bPod)
	check := func(want string) {
		t.Helper()
		if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			t.Fatal(err)
		}
		if _, err := r.cleanupWatcherConfiguration(ctx, config, false, nil); err != nil {
			t.Fatal(err)
		}
		for _, entry := range []struct {
			node  *corev1.Node
			phase string
		}{{a, want}, {&b, blockpernode.Active}} {
			if err := r.Get(ctx, client.ObjectKeyFromObject(entry.node), entry.node); err != nil {
				t.Fatal(err)
			}
			owner, err := blockpernode.DecodeOwner(entry.node.Annotations[blockpernode.OwnerAnnotation])
			if err != nil || owner.Phase != entry.phase {
				t.Fatalf("%s phase=%s want=%s err=%v", entry.node.Name, owner.Phase, entry.phase, err)
			}
		}
	}
	check(blockpernode.Retiring)
	if err := r.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	check(blockpernode.Retiring)
	config.Status.Retirement.ReleaseChecks[0].Completed = true
	shutdown := &config.Status.Retirement.ShutdownChecks[0]
	shutdown.TerminationEvidence = &api.RetirementTerminationEvidence{PodUID: shutdown.PodUID, ContainerID: shutdown.ContainerID}
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	check(blockpernode.Retiring)
	config.Status.Retirement.ShutdownChecks[0].DisarmConfirmed = true
	if err := r.Status().Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	check(blockpernode.Released)
	if err := r.Get(ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(bPod), bPod); err != nil {
		t.Fatal(err)
	}
	a.Labels["selected"] = "true"
	if err := r.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := r.updateNodeAssignment(ctx, config, a, blockpernode.Active, "group"); err != nil {
		t.Fatalf("released Node did not accept a new assignment: %v", err)
	}
}

func TestDeselectWaitsForProbeReferencesInPreviousGroups(t *testing.T) {
	ctx := context.Background()
	for _, reference := range []string{"template", "pod", "malformed pod"} {
		t.Run(reference, func(t *testing.T) {
			config := watcherConfig()
			config.Spec.NodeSelector = map[string]string{"selected": "true"}
			a, b := watcherNode("a"), watcherNode("b")
			b.Labels["selected"] = "true"
			groups, _ := watcherGroups(config, []corev1.Node{b})
			ownerFor(config, &a, groups[0].ID)
			ownerFor(config, &b, groups[0].ID)
			old := blockpernode.WatcherTargets{Version: 1, ConfigUID: config.UID, Group: "previous-group",
				Targets: []blockpernode.WatcherTarget{{Name: a.Name, UID: a.UID, OwnershipGeneration: "generation",
					Probe: &blockpernode.ProbeMapping{AgentPodUID: "agent-a", ClaimUID: "claim-a", ClaimName: "probe-a", DevicePath: blockpernode.DevicePath(0)}}},
			}
			deployment, err := buildWatcherDeployment(config, old, []string{"host"}, "image")
			if err != nil {
				t.Fatal(err)
			}
			deployment.UID = "old-deployment"
			deployment.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(config, api.GroupVersion.WithKind("StorageBasedRemediationConfig"))}
			objects := []client.Object{config, &a, &b}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "previous-watcher", Namespace: config.Namespace, UID: "previous-pod",
				Labels: deployment.Spec.Template.Labels}, Spec: *deployment.Spec.Template.Spec.DeepCopy()}
			if reference == "template" {
				objects = append(objects, deployment)
			} else {
				if reference == "malformed pod" {
					pod.Spec.Containers[0].Env[0].Value = `{"targets":[]}`
				}
				objects = append(objects, pod)
			}
			r := watcherReconciler(objects...)
			checkPhase := func(want string) {
				t.Helper()
				reconcileWatcherFixture(t, r, config)
				if err := r.Get(ctx, client.ObjectKeyFromObject(&a), &a); err != nil {
					t.Fatal(err)
				}
				owner, err := blockpernode.DecodeOwner(a.Annotations[blockpernode.OwnerAnnotation])
				if err != nil || owner.Phase != want {
					t.Fatalf("Node ownership phase=%s want=%s error=%v", owner.Phase, want, err)
				}
			}
			checkPhase(blockpernode.Retiring)
			if reference != "template" {
				checkPhase(blockpernode.Retiring)
				if err := r.Delete(ctx, pod); err != nil {
					t.Fatal(err)
				}
			}
			checkPhase(blockpernode.Released)
		})
	}
}

func TestReselectedNodeStaysUnreadyWhileItsWatcherTerminates(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	config.Spec.NodeSelector = map[string]string{"selected": "true"}
	config.SetCondition(api.SBRConfigConditionWatcherResourcesReady, metav1.ConditionTrue, "Ready", "targets=1 mappedProbes=1 groups=1 readyGroups=1")
	a, b, host := watcherNode("a"), watcherNode("b"), watcherNode("host")
	a.Labels["selected"], b.Labels["selected"] = "true", "true"
	a.Labels[corev1.LabelTopologyZone], b.Labels[corev1.LabelTopologyZone] = "a", "b"
	ownerFor(config, &a, "old-group")
	owner, err := blockpernode.DecodeOwner(a.Annotations[blockpernode.OwnerAnnotation])
	if err != nil {
		t.Fatal(err)
	}
	owner.Phase = blockpernode.Retiring
	value, err := json.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	a.Annotations[blockpernode.OwnerAnnotation] = string(value)
	now := metav1.Now()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "terminating-watcher", Namespace: config.Namespace, DeletionTimestamp: &now, Finalizers: []string{"test.example/finalizer"}, Labels: map[string]string{watcherGroupLabel: "old-group", blockpernode.ConfigurationUIDLabel: string(config.UID)}}}
	r := watcherReconciler(config, &a, &b, &host, csiFor(host), pod)
	for range 2 {
		reconcileWatcherFixture(t, r, config)
		condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
		if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "RetirementPending" {
			t.Fatalf("terminating selected target wrongly covered: %+v", condition)
		}
		deployments := &appsv1.DeploymentList{}
		if err := r.List(ctx, deployments, client.InNamespace(config.Namespace)); err != nil || len(deployments.Items) != 1 {
			t.Fatalf("unaffected target's Deployment count=%d err=%v", len(deployments.Items), err)
		}
		assignment, valid := watcherPodAssignment(&deployments.Items[0].Spec.Template.Spec, "")
		if !valid || len(assignment.Targets) != 1 || assignment.Targets[0].UID != b.UID {
			t.Fatalf("unaffected target was omitted: %+v", assignment)
		}
	}
}
