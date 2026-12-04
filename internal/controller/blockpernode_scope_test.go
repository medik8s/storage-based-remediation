package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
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
}

func TestWatcherWithoutProducerDoesNotProvisionAgent(t *testing.T) {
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
			if len(v.Items) != 0 {
				t.Fatal("watcher created an agent DaemonSet")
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
	reconcileWatcherFixture(t, r, config)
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
				if _, err := r.cleanupWatcherConfiguration(ctx, config, deleting); err != nil {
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
				if _, err := r.cleanupWatcherConfiguration(ctx, config, true); err != nil {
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
	_, _ = r.cleanupWatcherConfiguration(ctx, config, true)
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
		if _, err := r.cleanupWatcherConfiguration(ctx, config, false); err != nil {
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
