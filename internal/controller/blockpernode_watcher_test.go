package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func watcherConfig() *api.StorageBasedRemediationConfig {
	return &api.StorageBasedRemediationConfig{ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "ns", UID: "config-uid", Generation: 1, Finalizers: []string{StorageBasedRemediationConfigFinalizerName}}, Spec: api.StorageBasedRemediationConfigSpec{SharedStorageClass: "rwx", SharedStorageVolumeMode: ptr.To(api.SharedStorageVolumeModeBlockPerNode)}}
}

func watcherNode(name string) corev1.Node {
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Labels: map[string]string{corev1.LabelOSStable: "linux", "node-role.kubernetes.io/worker": ""}}}
}

func watcherReconciler(objects ...client.Object) *StorageBasedRemediationConfigReconciler {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = storagev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	_ = api.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).WithStatusSubresource(&api.StorageBasedRemediationConfig{}, &corev1.Node{}, &corev1.Pod{}, &corev1.PersistentVolumeClaim{}).WithObjects(objects...).Build()
	return &StorageBasedRemediationConfigReconciler{Client: c, Scheme: scheme}
}

func ownerFor(config *api.StorageBasedRemediationConfig, node *corev1.Node, group string) {
	owner := blockpernode.ConfigurationOwner{Version: 1, NodeUID: node.UID, ConfigUID: config.UID, OwnershipGeneration: "generation", Phase: blockpernode.Active}
	value, _ := json.Marshal(owner)
	node.Annotations = map[string]string{blockpernode.OwnerAnnotation: string(value), blockpernode.GroupAnnotation: group}
}

func TestWatcherGroupsAreDeterministicAndKeepLabelPresence(t *testing.T) {
	config := watcherConfig()
	var nodes []corev1.Node
	for i := 0; i < 17; i++ {
		nodes = append(nodes, watcherNode(fmt.Sprintf("node-%02d", i)))
	}
	for _, size := range []int32{1, 16, 17} {
		config.Spec.WatcherGroupSize = &size
		groups, incomplete := watcherGroups(config, nodes)
		if incomplete != 0 || len(groups) != (17+int(size)-1)/int(size) {
			t.Fatalf("size %d groups=%d incomplete=%d", size, len(groups), incomplete)
		}
		reversed := append([]corev1.Node(nil), nodes...)
		for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
			reversed[i], reversed[j] = reversed[j], reversed[i]
		}
		got, _ := watcherGroups(config, reversed)
		if !reflect.DeepEqual(groups, got) {
			t.Fatal("input order changed groups")
		}
	}
	config.Spec.WatcherGroupSize = nil
	groups, _ := watcherGroups(config, nodes)
	if len(groups) != 2 {
		t.Fatal("omitted size did not use 16")
	}
	nodes = nodes[:2]
	nodes[0].Labels[corev1.LabelTopologyRegion] = ""
	groups, _ = watcherGroups(config, nodes)
	if len(groups) != 2 {
		t.Fatal("absent and empty region merged")
	}
	config.Spec.WatcherGroupLabels = []string{blockpernode.GroupAnnotation}
	nodes[0].Labels[blockpernode.GroupAnnotation] = "user-group"
	groups, incomplete := watcherGroups(config, nodes)
	if incomplete != 1 || len(groups) != 1 {
		t.Fatal("custom label handling failed")
	}
	if err := config.Spec.ValidateAll(); err != nil {
		t.Fatalf("group-named user label rejected: %v", err)
	}
}

func TestWatcherGroupMembershipChanges(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	config.Spec.WatcherGroupSize = ptr.To[int32](2)
	config.Spec.NodeSelector = map[string]string{"selected": "true"}
	a1, a2, a3, b1, host := watcherNode("a1"), watcherNode("a2"), watcherNode("a3"), watcherNode("b1"), watcherNode("host")
	uids := map[string]types.UID{}
	for _, node := range []*corev1.Node{&a1, &a2, &a3, &b1} {
		node.Labels["selected"] = "true"
		node.Labels[corev1.LabelTopologyRegion] = "region"
		node.Labels[corev1.LabelTopologyZone] = "a"
		uids[node.Name] = node.UID
	}
	b1.Labels[corev1.LabelTopologyZone] = "b"
	r := watcherReconciler(config, &a1, &a3, &b1, &host, csiFor(host))
	reconcile := func(want [][]string) map[string]blockpernode.WatcherTargets {
		t.Helper()
		if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			t.Fatalf("read stored configuration: %v", err)
		}
		if _, err := r.reconcileBlockPerNode(ctx, config, "image"); err != nil {
			t.Fatalf("reconcile watcher groups: %v", err)
		}
		var deployments appsv1.DeploymentList
		if err := r.List(ctx, &deployments, client.InNamespace(config.Namespace), client.MatchingLabels{blockpernode.ConfigurationUIDLabel: string(config.UID)}); err != nil {
			t.Fatalf("read stored watcher Deployments: %v", err)
		}
		if len(deployments.Items) != len(want) {
			t.Fatalf("watcher Deployments=%d, want groups %v", len(deployments.Items), want)
		}
		memberships := map[string]bool{}
		expected := map[string]types.UID{}
		for _, names := range want {
			memberships[fmt.Sprint(names)] = true
			for _, name := range names {
				expected[name] = uids[name]
			}
		}
		assignments := map[string]blockpernode.WatcherTargets{}
		seen := map[types.UID]bool{}
		for _, deployment := range deployments.Items {
			payload := ""
			for _, container := range deployment.Spec.Template.Spec.Containers {
				if container.Name == "sbr-watcher" {
					for _, env := range container.Env {
						if env.Name == blockpernode.TargetsEnv {
							payload = env.Value
						}
					}
				}
			}
			var assignment blockpernode.WatcherTargets
			if err := json.Unmarshal([]byte(payload), &assignment); err != nil {
				t.Fatalf("decode watcher targets in Deployment %s: %v", deployment.Name, err)
			}
			if assignment.ConfigUID != config.UID || assignment.Group == "" {
				t.Fatalf("Deployment %s has invalid assignment: %+v", deployment.Name, assignment)
			}
			var names []string
			for _, target := range assignment.Targets {
				if target.UID != expected[target.Name] || seen[target.UID] {
					t.Fatalf("unexpected or repeated target in Deployment %s: %+v", deployment.Name, target)
				}
				seen[target.UID] = true
				names = append(names, target.Name)
				node := &corev1.Node{}
				if err := r.Get(ctx, client.ObjectKey{Name: target.Name}, node); err != nil {
					t.Fatalf("read assigned Node %s: %v", target.Name, err)
				}
				if node.Annotations[blockpernode.GroupAnnotation] != assignment.Group {
					t.Fatalf("Node %s group=%q, watcher group=%q", target.Name, node.Annotations[blockpernode.GroupAnnotation], assignment.Group)
				}
			}
			if !memberships[fmt.Sprint(names)] {
				t.Fatalf("Deployment %s targets=%v, want groups %v", deployment.Name, names, want)
			}
			affinity := deployment.Spec.Template.Spec.Affinity
			if affinity == nil || affinity.NodeAffinity == nil || affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
				t.Fatalf("Deployment %s has no required node affinity", deployment.Name)
			}
			terms := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			wantTerms := []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"host"}}}}}
			if !reflect.DeepEqual(terms, wantTerms) {
				t.Fatalf("Deployment %s required node affinity=%+v, want %+v", deployment.Name, terms, wantTerms)
			}
			assignments[names[0]] = assignment
		}
		if len(seen) != len(expected) {
			t.Fatalf("assigned target UIDs=%v, want targets %v", seen, expected)
		}
		return assignments
	}
	initial := reconcile([][]string{{"a1", "a3"}, {"b1"}})
	if err := r.Create(ctx, &a2); err != nil {
		t.Fatalf("create Node a2: %v", err)
	}
	added := reconcile([][]string{{"a1", "a2"}, {"a3"}, {"b1"}})
	if initial["a1"].Group != added["a1"].Group || initial["b1"].Group != added["b1"].Group {
		t.Fatal("adding a target changed an existing partition's first group ID")
	}
	if err := r.Delete(ctx, &a1); err != nil {
		t.Fatalf("delete Node a1: %v", err)
	}
	deleted := reconcile([][]string{{"a2", "a3"}, {"b1"}})
	if initial["a1"].Group != deleted["a2"].Group || initial["b1"].Group != deleted["b1"].Group {
		t.Fatal("deleting a target changed an existing partition's first group ID")
	}
	key := client.ObjectKey{Namespace: config.Namespace, Name: watcherAccountName + "-" + added["a3"].Group}
	if err := r.Get(ctx, key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("obsolete second zone A Deployment remains: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&b1), &b1); err != nil {
		t.Fatalf("read Node b1: %v", err)
	}
	b1.Labels[corev1.LabelTopologyZone] = "a"
	if err := r.Update(ctx, &b1); err != nil {
		t.Fatalf("change Node b1 zone: %v", err)
	}
	want := [][]string{{"a2", "a3"}, {"b1"}}
	relabeled := reconcile(want)
	if deleted["a2"].Group != relabeled["a2"].Group || deleted["b1"].Group == relabeled["b1"].Group {
		t.Fatal("zone change did not preserve the first zone A group and replace the zone B group")
	}
	key.Name = watcherAccountName + "-" + deleted["b1"].Group
	if err := r.Get(ctx, key, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("obsolete zone B Deployment remains: %v", err)
	}
	if repeated := reconcile(want); !reflect.DeepEqual(relabeled, repeated) {
		t.Fatalf("repeated reconciliation changed watcher assignments: before=%+v after=%+v", relabeled, repeated)
	}
}

type assignmentClient struct {
	client.Client
	updates int
	rsError error
}

func (c *assignmentClient) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	c.updates++
	return c.Client.Update(ctx, object, options...)
}
func (c *assignmentClient) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, ok := object.(*appsv1.ReplicaSet); ok && c.rsError != nil {
		return c.rsError
	}
	return c.Client.Get(ctx, key, object, options...)
}

func TestNodeAssignmentsPreserveFieldsAndSkipRepeatedWrites(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	node := watcherNode("a")
	node.Annotations = map[string]string{"unrelated": "keep", "sbr.medik8s.io/remediation-owner": "keep"}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	r := watcherReconciler(&node)
	counted := &assignmentClient{Client: r.Client}
	r.Client = counted
	current := &corev1.Node{}
	_ = r.Get(ctx, client.ObjectKey{Name: "a"}, current)
	updated, err := r.updateNodeAssignment(ctx, config, current, blockpernode.Active, "group")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ := blockpernode.DecodeOwner(updated.Annotations[blockpernode.OwnerAnnotation])
	generation := owner.OwnershipGeneration
	if updated.Annotations["unrelated"] != "keep" || updated.Annotations["sbr.medik8s.io/remediation-owner"] != "keep" || len(updated.Status.Conditions) != 1 {
		t.Fatal("assignment changed unrelated fields")
	}
	if _, err := r.updateNodeAssignment(ctx, config, updated, blockpernode.Active, "group"); err != nil || counted.updates != 1 {
		t.Fatalf("repeated assignment writes=%d error=%v", counted.updates, err)
	}
	if _, err := r.updateNodeAssignment(ctx, config, current, blockpernode.Active, "other"); !apierrors.IsConflict(err) {
		t.Fatalf("stale version accepted: %v", err)
	}
	updated, err = r.updateNodeAssignment(ctx, config, updated, blockpernode.Released, "")
	if err != nil {
		t.Fatal(err)
	}
	updated, err = r.updateNodeAssignment(ctx, config, updated, blockpernode.Active, "group")
	if err != nil {
		t.Fatal(err)
	}
	owner, _ = blockpernode.DecodeOwner(updated.Annotations[blockpernode.OwnerAnnotation])
	if owner.OwnershipGeneration == generation {
		t.Fatal("reactivation retained old generation")
	}
	other := watcherConfig()
	other.UID = "other"
	if _, err := r.updateNodeAssignment(ctx, other, updated, blockpernode.Active, "other"); err == nil {
		t.Fatal("another owner acquired active Node")
	}
}

func probeObjects() (*api.StorageBasedRemediationConfig, *corev1.Node, *appsv1.DaemonSet, *corev1.Pod, *corev1.PersistentVolumeClaim, *corev1.PersistentVolume) {
	config := watcherConfig()
	node := watcherNode("a")
	node.CreationTimestamp = metav1.NewTime(time.Unix(10, 0))
	daemon := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "sbr-agent-" + config.Name, Namespace: "ns", UID: "daemon", Labels: map[string]string{blockpernode.ConfigurationUIDLabel: string(config.UID)}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agent-a", Namespace: "ns", UID: "pod", CreationTimestamp: metav1.NewTime(time.Unix(20, 0)), OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet", UID: daemon.UID, Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{NodeName: "a", Volumes: []corev1.Volume{{Name: blockpernode.ProbeVolume, VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{}}}}}, Containers: []corev1.Container{{Name: "sbr-agent", Env: []corev1.EnvVar{{Name: blockpernode.ProbeIntervalEnv, Value: "5s"}, {Name: blockpernode.IOTimeoutEnv, Value: "15s"}, {Name: blockpernode.FailuresEnv, Value: "7"}}}}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "agent-a-storage-probe", Namespace: "ns", UID: "claim", OwnerReferences: []metav1.OwnerReference{{Kind: "Pod", UID: pod.UID, Controller: ptr.To(true)}}}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv", StorageClassName: ptr.To("rwx"), VolumeMode: ptr.To(corev1.PersistentVolumeBlock), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", UID: "pv-uid"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "rwx", VolumeMode: ptr.To(corev1.PersistentVolumeBlock), AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}, ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID}, PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "csi.test"}}}}
	return config, &node, daemon, pod, pvc, pv
}

func TestProbeMappingChecksExactResourceIdentities(t *testing.T) {
	cases := map[string]func(*corev1.Pod, *corev1.PersistentVolumeClaim, *corev1.PersistentVolume){
		"valid": func(*corev1.Pod, *corev1.PersistentVolumeClaim, *corev1.PersistentVolume) {},
		"old Node Pod": func(p *corev1.Pod, _ *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
		},
		"wrong Pod owner": func(p *corev1.Pod, _ *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.OwnerReferences[0].UID = "old-daemon"
		},
		"wrong claim owner": func(_ *corev1.Pod, p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.OwnerReferences[0].UID = "other-pod"
		},
		"pending replacement": func(_ *corev1.Pod, p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Status.Phase = corev1.ClaimPending
			p.Spec.VolumeName = ""
		},
		"wrong PV claim": func(_ *corev1.Pod, _ *corev1.PersistentVolumeClaim, p *corev1.PersistentVolume) {
			p.Spec.ClaimRef.UID = "old-claim"
		},
		"missing CSI": func(_ *corev1.Pod, _ *corev1.PersistentVolumeClaim, p *corev1.PersistentVolume) { p.Spec.CSI = nil },
		"wrong class": func(_ *corev1.Pod, p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Spec.StorageClassName = ptr.To("other")
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			config, node, daemon, pod, pvc, pv := probeObjects()
			mutate(pod, pvc, pv)
			r := watcherReconciler(pod, pvc, pv)
			mapping, timing, _, err := r.discoverProbe(context.Background(), config, daemon, node, 0)
			if err != nil {
				t.Fatal(err)
			}
			if name == "valid" {
				if mapping == nil || timing == nil || mapping.ClaimUID != "claim" {
					t.Fatal("valid mapping missing")
				}
			} else if mapping != nil {
				t.Fatal("invalid mapping accepted")
			}
		})
	}
}

func TestProbeTimingUsesOwningPodAndPendingRemovesOldDevice(t *testing.T) {
	config, node, daemon, pod, pvc, pv := probeObjects()
	pod.Spec.Containers[0].Env[0].Value = "10s"
	config.Spec.SBRTimeoutSeconds = ptr.To[int32](30)
	r := watcherReconciler(pod, pvc, pv)
	mapping, timing, _, err := r.discoverProbe(context.Background(), config, daemon, node, 0)
	if err != nil || timing == nil || timing.ProbeInterval.Duration != 10*time.Second {
		t.Fatalf("Pod timing not copied: %+v %v", timing, err)
	}
	assignment := blockpernode.WatcherTargets{Version: 1, ConfigUID: config.UID, Group: "group", Targets: []blockpernode.WatcherTarget{{Name: node.Name, UID: node.UID, OwnershipGeneration: "generation", Probe: mapping, Timing: timing}}}
	bound, _ := buildWatcherDeployment(config, assignment, []string{"host"}, "image")
	pvc.Status.Phase = corev1.ClaimPending
	pvc.Spec.VolumeName = ""
	r = watcherReconciler(pod, pvc, pv)
	assignment.Targets[0].Probe, assignment.Targets[0].Timing, _, _ = r.discoverProbe(context.Background(), config, daemon, node, 0)
	pending, err := buildWatcherDeployment(config, assignment, []string{"host"}, "image")
	if err != nil {
		t.Fatal(err)
	}
	if len(bound.Spec.Template.Spec.Volumes) != 1 || len(pending.Spec.Template.Spec.Volumes) != 0 || len(pending.Spec.Template.Spec.Containers[0].VolumeDevices) != 0 {
		t.Fatal("pending replacement retained old reference")
	}
	pod.Spec.Containers[0].Env[0].ValueFrom = &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}
	r = watcherReconciler(pod, pv)
	pvc.Status.Phase = corev1.ClaimBound
	pvc.Spec.VolumeName = pv.Name
	_ = r.Create(context.Background(), pvc)
	_, timing, _, _ = r.discoverProbe(context.Background(), config, daemon, node, 0)
	if timing != nil {
		t.Fatal("unresolved Pod timing accepted")
	}
}

func csiFor(node corev1.Node) *storagev1.CSINode {
	return &storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: node.Name, OwnerReferences: []metav1.OwnerReference{{Kind: "Node", UID: node.UID}}}, Spec: storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: "csi.test"}}}}
}

func TestHostSelectionIntersectsAllVolumesAndExcludesUnmappedTargets(t *testing.T) {
	ctx := context.Background()
	a, b := watcherNode("a"), watcherNode("b")
	rackOnly, diskOnly, both := watcherNode("rack-only"), watcherNode("disk-only"), watcherNode("both")
	for _, node := range []*corev1.Node{&a, &b, &both} {
		node.Labels["rack"] = "2"
		node.Labels["disk"] = "fast"
	}
	a.Labels["selected"], b.Labels["selected"] = "true", "true"
	rackOnly.Labels["rack"] = "2"
	diskOnly.Labels["disk"] = "fast"
	_, _, _, _, _, pv := probeObjects()
	pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "rack", Operator: corev1.NodeSelectorOpIn, Values: []string{"2"}}}}}}}
	pv2 := pv.DeepCopy()
	pv2.Spec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions = []corev1.NodeSelectorRequirement{{Key: "disk", Operator: corev1.NodeSelectorOpIn, Values: []string{"fast"}}}
	r := watcherReconciler(csiFor(a), csiFor(b), csiFor(rackOnly), csiFor(diskOnly), csiFor(both))
	group := watcherGroup{Nodes: []corev1.Node{a, b}}
	nodes := []corev1.Node{a, b, rackOnly, diskOnly, both}
	volumes := []*corev1.PersistentVolume{pv, pv2}
	hosts, err := r.eligibleWatcherHosts(ctx, group, nodes, volumes)
	if err != nil || !reflect.DeepEqual(hosts, []string{"both"}) {
		t.Fatalf("hosts %v %v", hosts, err)
	}
	csi := &storagev1.CSINode{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&both), csi); err != nil {
		t.Fatalf("read host CSINode: %v", err)
	}
	drivers := csi.Spec.Drivers
	csi.Spec.Drivers = nil
	if err := r.Update(ctx, csi); err != nil {
		t.Fatalf("remove host CSI driver: %v", err)
	}
	hosts, err = r.eligibleWatcherHosts(ctx, group, nodes, volumes)
	if err != nil || len(hosts) != 0 {
		t.Fatalf("host without required CSI driver accepted: %v %v", hosts, err)
	}
	csi.Spec.Drivers = drivers
	if err := r.Update(ctx, csi); err != nil {
		t.Fatalf("restore host CSI driver: %v", err)
	}
	hosts, err = r.eligibleWatcherHosts(ctx, group, nodes, volumes)
	if err != nil || !reflect.DeepEqual(hosts, []string{"both"}) {
		t.Fatalf("restored host not eligible: %v %v", hosts, err)
	}
	old := csiFor(both)
	old.OwnerReferences[0].UID = "old-node"
	r = watcherReconciler(old)
	hosts, err = r.eligibleWatcherHosts(ctx, group, nodes, volumes)
	if err != nil || len(hosts) != 0 {
		t.Fatalf("old CSI owner accepted: %v %v", hosts, err)
	}
}

func TestWatcherTemplatesAreStableAndCheckDevicePaths(t *testing.T) {
	config, node, daemon, pod, pvc, pv := probeObjects()
	r := watcherReconciler(pod, pvc, pv)
	mapping, timing, _, _ := r.discoverProbe(context.Background(), config, daemon, node, 0)
	w := blockpernode.WatcherTargets{Version: 1, ConfigUID: config.UID, Group: "group", Targets: []blockpernode.WatcherTarget{{Name: node.Name, UID: node.UID, OwnershipGeneration: "generation", Probe: mapping, Timing: timing}}}
	first, err := buildWatcherDeployment(config, w, []string{"host"}, "image")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := buildWatcherDeployment(config, w, []string{"host"}, "image")
	if !reflect.DeepEqual(first, second) {
		t.Fatal("reconstruction changed template")
	}
	if *first.Spec.Replicas != 1 || first.Spec.Strategy.RollingUpdate.MaxSurge.IntVal != 0 || first.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal != 1 || !first.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly {
		t.Fatal("unsafe watcher workload settings")
	}
	first.Spec.Template.Spec.Containers[0].VolumeDevices[0].DevicePath = "/dev/wrong"
	if validateWatcherDevices(w, &first.Spec.Template.Spec) == nil {
		t.Fatal("payload/device mismatch accepted")
	}
	empty, _ := buildWatcherDeployment(config, w, nil, "image")
	terms := empty.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchFields) != 0 || len(terms[0].MatchExpressions) != 0 {
		t.Fatal("no-host template is not an empty term")
	}
}

func currentWatcherFixture() (*appsv1.Deployment, *appsv1.ReplicaSet, *corev1.Pod) {
	config := watcherConfig()
	d, _ := buildWatcherDeployment(config, blockpernode.WatcherTargets{Version: 1, ConfigUID: config.UID, Group: "group"}, []string{"host"}, "image")
	d.UID = "deployment"
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "ns", UID: "replicaset", OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", UID: d.UID, Controller: ptr.To(true)}}}, Spec: appsv1.ReplicaSetSpec{Template: *d.Spec.Template.DeepCopy()}}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "watcher", Namespace: "ns", UID: "pod", Labels: d.Spec.Selector.MatchLabels, OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{NodeName: "host"}}
	return d, rs, p
}

func TestReadinessDistinguishesMissingReplicaSetFromReadErrors(t *testing.T) {
	d, _, pod := currentWatcherFixture()
	r := watcherReconciler(pod)
	current, err := r.currentWatcherPod(context.Background(), pod, d)
	if current || err != nil {
		t.Fatalf("missing ReplicaSet result %t %v", current, err)
	}
	r.Client = &assignmentClient{Client: r.Client, rsError: fmt.Errorf("cache read failed")}
	_, err = r.readyWatcherUID(context.Background(), d, []string{"host"}, newStructuralResult())
	if err == nil {
		t.Fatal("ReplicaSet read error was discarded")
	}
	result := newStructuralResult()
	result.unavailable = true
	status, reason, _ := result.condition()
	if status != metav1.ConditionUnknown || reason != "StateUnavailable" {
		t.Fatal("unavailable state did not remain Unknown")
	}
}

func TestReadinessUsesCurrentPodEventsAndRepairsPlacementOnce(t *testing.T) {
	ctx := context.Background()
	d, rs, pod := currentWatcherFixture()
	old := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "ns"}, InvolvedObject: corev1.ObjectReference{UID: "old-pod"}, Reason: "FailedMount"}
	r := watcherReconciler(d, rs, pod, old)
	if err := r.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
		t.Fatalf("read Deployment: %v", err)
	}
	if d.Spec.Template.Annotations != nil {
		t.Fatalf("client returned nonempty annotations: %+v", d.Spec.Template.Annotations)
	}
	if current, err := r.currentWatcherPod(ctx, pod, d); err != nil || !current {
		t.Fatalf("current Pod recognition: current=%t error=%v", current, err)
	}
	result := newStructuralResult()
	_, err := r.readyWatcherUID(ctx, d, []string{"host"}, result)
	if err != nil {
		t.Fatalf("evaluate old Pod Event: %v", err)
	}
	if result.failures["VolumeSetupFailed"] {
		t.Fatalf("old Pod Event changed readiness: %+v", result.failures)
	}
	current := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "current", Namespace: pod.Namespace}, InvolvedObject: corev1.ObjectReference{UID: pod.UID}, Reason: "FailedMount"}
	if err := r.Create(ctx, current); err != nil {
		t.Fatalf("create current mount Event: %v", err)
	}
	result = newStructuralResult()
	if _, err := r.readyWatcherUID(ctx, d, []string{"host"}, result); err != nil {
		t.Fatalf("evaluate current mount Event: %v", err)
	}
	if !result.failures["VolumeSetupFailed"] {
		t.Fatalf("current mount Event ignored: %+v", result.failures)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatalf("set current Pod Ready: %v", err)
	}
	result = newStructuralResult()
	ready, err := r.readyWatcherUID(ctx, d, []string{"host"}, result)
	if err != nil || ready == "" || result.failures["VolumeSetupFailed"] {
		t.Fatalf("old Event overrode Ready: ready=%s failures=%+v error=%v", ready, result.failures, err)
	}
	counted := &assignmentClient{Client: r.Client}
	r.Client = counted
	result = newStructuralResult()
	_, err = r.readyWatcherUID(ctx, d, []string{"other"}, result)
	if err != nil {
		t.Fatal(err)
	}
	if d.Spec.Template.Annotations[placementRepair] != string(pod.UID) || counted.updates != 1 {
		t.Fatal("disallowed host did not request one replacement")
	}
	_, err = r.readyWatcherUID(ctx, d, []string{"other"}, newStructuralResult())
	if err != nil || counted.updates != 1 {
		t.Fatalf("old-template Pod caused repeated replacement: updates=%d error=%v", counted.updates, err)
	}
}

func TestScheduledWatcherIgnoresEarlierSchedulingFailure(t *testing.T) {
	ctx := context.Background()
	d, rs, pod := currentWatcherFixture()
	pod.Spec.NodeName = ""
	scheduling := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "scheduling", Namespace: pod.Namespace}, InvolvedObject: corev1.ObjectReference{UID: pod.UID}, Reason: "FailedScheduling"}
	r := watcherReconciler(d, rs, pod, scheduling)
	if err := r.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
		t.Fatalf("read Deployment: %v", err)
	}
	result := newStructuralResult()
	if _, err := r.readyWatcherUID(ctx, d, []string{"host"}, result); err != nil {
		t.Fatalf("evaluate unscheduled Pod: %v", err)
	}
	if _, reason, _ := result.condition(); reason != "SchedulingFailed" {
		t.Fatalf("unscheduled reason=%s failures=%+v", reason, result.failures)
	}
	pod.Spec.NodeName = "host"
	if err := r.Update(ctx, pod); err != nil {
		t.Fatalf("schedule the current Pod: %v", err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
	if err := r.Status().Update(ctx, pod); err != nil {
		t.Fatalf("set current Pod scheduled: %v", err)
	}
	mount := &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "mount", Namespace: pod.Namespace}, InvolvedObject: corev1.ObjectReference{UID: pod.UID}, Reason: "FailedMount"}
	if err := r.Create(ctx, mount); err != nil {
		t.Fatalf("create current mount Event: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(scheduling), &corev1.Event{}); err != nil {
		t.Fatalf("earlier scheduling Event disappeared: %v", err)
	}
	result = newStructuralResult()
	if _, err := r.readyWatcherUID(ctx, d, []string{"host"}, result); err != nil {
		t.Fatalf("evaluate scheduled Pod mount failure: %v", err)
	}
	if result.failures["SchedulingFailed"] {
		t.Fatalf("scheduled Pod retained scheduling failure: %+v", result.failures)
	}
	if _, reason, _ := result.condition(); reason != "VolumeSetupFailed" {
		t.Fatalf("scheduled reason=%s failures=%+v", reason, result.failures)
	}
}

func TestWatcherStructuralReasonsAndNodeEventFilter(t *testing.T) {
	for _, reason := range []string{"SingleConfigurationRequired", "AssignmentIncomplete", "ProbeClaimUnavailable", "NoEligibleHost", "SchedulingFailed", "VolumeSetupFailed", "PodNotReady"} {
		s := newStructuralResult()
		s.failures[reason] = true
		status, got, _ := s.condition()
		if status != metav1.ConditionFalse || got != reason {
			t.Fatalf("reason %s became %s", reason, got)
		}
	}
	s := newStructuralResult()
	if status, reason, _ := s.condition(); status != metav1.ConditionTrue || reason != "NoTargets" {
		t.Fatal("empty configuration not NoTargets")
	}
	s.targets, s.mapped, s.groups, s.ready = 2, 2, 1, 1
	if _, reason, _ := s.condition(); reason != "Ready" {
		t.Fatal("complete resources not Ready")
	}
	s.failures["ProbeClaimUnavailable"], s.failures["AssignmentIncomplete"] = true, true
	if _, reason, _ := s.condition(); reason != "AssignmentIncomplete" {
		t.Fatal("reason order changed")
	}
	a := watcherNode("a")
	b := a.DeepCopy()
	b.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionTrue}}
	predicate := blockPerNodeNodePredicate()
	if predicate.Update(event.UpdateEvent{ObjectOld: &a, ObjectNew: b}) {
		t.Fatal("unrelated Node condition caused grouping")
	}
	b.Labels["rack"] = "2"
	if !predicate.Update(event.UpdateEvent{ObjectOld: &a, ObjectNew: b}) {
		t.Fatal("label change ignored")
	}
}

func TestWatcherStatusSkipsUnchangedResultAndTracksGeneration(t *testing.T) {
	ctx := context.Background()
	config := watcherConfig()
	r := watcherReconciler(config)
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatalf("read configuration: %v", err)
	}
	result := newStructuralResult()
	if err := r.writeWatcherStatus(ctx, config, result); err != nil {
		t.Fatal(err)
	}
	version := config.ResourceVersion
	condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
	if condition == nil {
		t.Fatal("initial readiness condition is absent")
	}
	transition := condition.LastTransitionTime
	if err := r.writeWatcherStatus(ctx, config, result); err != nil {
		t.Fatalf("write unchanged status: %v", err)
	}
	if config.ResourceVersion != version {
		t.Fatalf("unchanged status changed resourceVersion: previous=%s current=%s", version, config.ResourceVersion)
	}
	config.Spec.WatcherGroupSize = ptr.To[int32](17)
	expectedGeneration := config.Generation + 1
	config.Generation = expectedGeneration
	if err := r.Update(ctx, config); err != nil {
		t.Fatalf("update stored configuration generation: %v", err)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatalf("read updated configuration: %v", err)
	}
	if config.Generation != expectedGeneration {
		t.Fatalf("stored generation=%d expected=%d", config.Generation, expectedGeneration)
	}
	if err := r.writeWatcherStatus(ctx, config, result); err != nil {
		t.Fatal(err)
	}
	condition = config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
	if condition == nil {
		t.Fatal("updated readiness condition is absent")
	}
	if condition.ObservedGeneration != config.Generation {
		t.Fatalf("observedGeneration=%d configuration generation=%d", condition.ObservedGeneration, config.Generation)
	}
	if !condition.LastTransitionTime.Equal(&transition) {
		t.Fatalf("same status changed transition time: previous=%s current=%s", transition.Time.Format(time.RFC3339Nano), condition.LastTransitionTime.Time.Format(time.RFC3339Nano))
	}
}

func TestSelectedNodesIncludesUnreadyTargets(t *testing.T) {
	config := watcherConfig()
	target := watcherNode("target")
	target.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	if nodes := selectedNodes(config, []corev1.Node{target}); len(nodes) != 1 {
		t.Fatal("NotReady target left selection")
	}
}

func TestWatcherRequiresOneConfigurationAcrossNamespaces(t *testing.T) {
	t.Setenv(api.RelatedImageAgent, "sbr:test")
	for _, mode := range []api.SharedStorageVolumeModeType{api.SharedStorageVolumeModeFilesystem, api.SharedStorageVolumeModeBlock, api.SharedStorageVolumeModeBlockPerNode} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := context.Background()
			config, other := watcherConfig(), watcherConfig()
			config.Finalizers = nil
			other.Namespace, other.UID = "other", "other-uid"
			other.Spec.NodeSelector = map[string]string{"pool": "other"}
			other.Spec.SharedStorageVolumeMode = &mode
			node := watcherNode("target")
			r := watcherReconciler(config, other, &node)
			if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
				t.Fatal(err)
			}
			reconcile := func() {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)}); err != nil {
					t.Fatal(err)
				}
				if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
					t.Fatal(err)
				}
				if err := r.Get(ctx, client.ObjectKeyFromObject(&node), &node); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			condition := config.GetCondition(api.SBRConfigConditionWatcherResourcesReady)
			if condition == nil || condition.Reason != "SingleConfigurationRequired" || condition.Status != metav1.ConditionFalse {
				t.Fatalf("unexpected watcher readiness: %+v", condition)
			}
			if len(config.Finalizers) != 0 {
				t.Fatal("blocked configuration acquired a cleanup finalizer")
			}
			if node.Annotations[blockpernode.OwnerAnnotation] != "" {
				t.Fatal("controller assigned a node while two configurations existed")
			}
			if err := r.Delete(ctx, other); err != nil {
				t.Fatal(err)
			}
			reconcile()
			if node.Annotations[blockpernode.OwnerAnnotation] != "" {
				t.Fatal("controller ignored a terminating configuration")
			}
			if err := r.Get(ctx, client.ObjectKeyFromObject(other), other); err != nil {
				t.Fatal(err)
			}
			other.Finalizers = nil
			if err := r.Update(ctx, other); err != nil {
				t.Fatal(err)
			}
			reconcile()
			if len(config.Finalizers) != 1 || config.Finalizers[0] != StorageBasedRemediationConfigFinalizerName {
				t.Fatal("eligible configuration has no cleanup finalizer")
			}
			reconcile()
			owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
			if err != nil || owner.ConfigUID != config.UID || owner.Phase != blockpernode.Active {
				t.Fatalf("controller did not resume assignment: owner=%+v err=%v", owner, err)
			}
		})
	}
}

type unavailableReplicaSetReader struct{ client.Reader }

func (r unavailableReplicaSetReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*appsv1.ReplicaSet); ok {
		return apierrors.NewServiceUnavailable("ReplicaSet lookup failed")
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestProbeAssignmentRevokesWatcherAndKeepsGenerationOnRetry(t *testing.T) {
	config, node, daemon, pod, claim, pv := probeObjects()
	node.Labels["selected"] = "true"
	config.Spec.NodeSelector = map[string]string{"selected": "true"}
	host := watcherNode("host")
	r := watcherReconciler(config, node, &host, csiFor(host), pod, claim, pv)
	ctx := context.Background()
	if err := r.Create(ctx, daemon); err != nil {
		t.Fatal(err)
	}
	reconcile := func() blockpernode.HeartbeatAssignment {
		t.Helper()
		if err := r.Get(ctx, client.ObjectKeyFromObject(config), config); err != nil {
			t.Fatal(err)
		}
		if _, err := r.reconcileBlockPerNode(ctx, config, "image"); err != nil {
			t.Fatal(err)
		}
		if err := r.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
			t.Fatal(err)
		}
		return blockpernode.AssignedProbe(node)
	}
	initial := reconcile()
	if initial.AgentPodUID != pod.UID || initial.ClaimUID != claim.UID || initial.Generation == "" || initial.WatcherPodUID != "" {
		t.Fatalf("writer-only assignment: %+v", initial)
	}
	group := node.Labels[blockpernode.GroupAnnotation]
	deployment := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: watcherAccountName + "-" + group}, deployment); err != nil {
		t.Fatal(err)
	}
	// The fake client does not generate Deployment UIDs.
	deployment.UID = "deployment"
	if err := r.Update(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "watchers", Namespace: config.Namespace, UID: "rs", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}, Spec: appsv1.ReplicaSetSpec{Template: *deployment.Spec.Template.DeepCopy()}}
	if err := r.Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	watcher := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "watcher", Namespace: config.Namespace, UID: "watcher1", Labels: rs.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Spec: *rs.Spec.Template.Spec.DeepCopy(), Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	watcher.Spec.NodeName = host.Name
	if err := r.Create(ctx, watcher); err != nil {
		t.Fatal(err)
	}
	active := reconcile()
	if active.WatcherPodUID != watcher.UID || initial.Generation == active.Generation || reconcile() != active {
		t.Fatalf("unstable watcher assignment: %+v", active)
	}
	if err := r.Delete(ctx, watcher); err != nil {
		t.Fatal(err)
	}
	watcher.UID, watcher.ResourceVersion = "watcher2", ""
	if err := r.Create(ctx, watcher); err != nil {
		t.Fatal(err)
	}
	replaced := reconcile()
	if replaced.WatcherPodUID != watcher.UID || replaced.Generation == active.Generation {
		t.Fatalf("old watcher remained authorized: %+v", replaced)
	}
	r.APIReader = unavailableReplicaSetReader{r.Client}
	revoked := reconcile()
	if revoked.WatcherPodUID != "" || revoked.AgentPodUID != pod.UID || revoked.ClaimUID != claim.UID || revoked.Generation == replaced.Generation {
		t.Fatalf("watcher lookup failure did not preserve only the writer assignment: %+v", revoked)
	}
	r.APIReader = r.Client
	if err := r.Delete(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if stale := reconcile(); stale.Generation != "" {
		t.Fatalf("removed claim retained its assignment: %+v", stale)
	}
}
