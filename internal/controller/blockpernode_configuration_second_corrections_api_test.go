package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func testStorageGateSeveralProducers(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	for _, failure := range []string{"missing", "unavailable"} {
		t.Run(failure, func(t *testing.T) {
			f := fixture(t)
			a, b, daemon, aPod, bPod := retirementProducerFixture(f)
			c := f.target("old-c")
			c.Labels["retained"], c.Labels["previous"] = "true", "true"
			ownerFor(f.config, c, "previous-group")
			if err := f.c.Update(f.ctx, c); err != nil {
				t.Fatal(err)
			}
			cPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "retained-agent-c", Namespace: f.config.Namespace, OwnerReferences: bPod.OwnerReferences}, Spec: *bPod.Spec.DeepCopy()}
			cPod.Spec.NodeName = c.Name
			f.create(cPod)
			added := f.target("new")
			added.Labels["retained"] = "true"
			if err := f.c.Update(f.ctx, added); err != nil {
				t.Fatal(err)
			}
			required := daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			required.NodeSelectorTerms = append(required.NodeSelectorTerms, *required.NodeSelectorTerms[0].DeepCopy())
			required.NodeSelectorTerms[1].MatchExpressions = append(required.NodeSelectorTerms[1].MatchExpressions, corev1.NodeSelectorRequirement{Key: "disk", Operator: corev1.NodeSelectorOpExists})
			if err := f.c.Update(f.ctx, daemon); err != nil {
				t.Fatal(err)
			}
			before := daemon.DeepCopy()
			delete(f.config.Spec.NodeSelector, "previous")
			f.config.Spec.NodeSelector["retained"] = "true"
			f.saveSpec()
			if failure == "missing" {
				if err := f.c.Delete(f.ctx, f.class); err != nil {
					t.Fatal(err)
				}
			} else {
				f.reader.classFailure = true
			}
			var first *appsv1.DaemonSet
			for range 4 {
				f.reconcile()
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
					t.Fatal(err)
				}
				terms := daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
				if len(terms) != 4 {
					t.Fatalf("two original terms and two retained Nodes need four terms, got %d", len(terms))
				}
				counts := map[string]int{}
				for _, term := range terms {
					if len(term.MatchFields) != 1 || term.MatchFields[0].Key != "metadata.name" || term.MatchFields[0].Operator != corev1.NodeSelectorOpIn || len(term.MatchFields[0].Values) != 1 {
						t.Fatalf("invalid or multiplying Node field restriction: %+v", term)
					}
					name := term.MatchFields[0].Values[0]
					if name != b.Name && name != c.Name {
						t.Fatalf("cleanup permits a new or retiring Node %s", name)
					}
					counts[name]++
					if !slices.ContainsFunc(before.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, func(original corev1.NodeSelectorTerm) bool {
						return reflect.DeepEqual(original.MatchExpressions, term.MatchExpressions)
					}) {
						t.Fatal("cleanup removed an original requirement")
					}
				}
				if counts[b.Name] != 2 || counts[c.Name] != 2 || !reflect.DeepEqual(before.Spec.Template.Spec.NodeSelector, daemon.Spec.Template.Spec.NodeSelector) {
					t.Fatal("cleanup changed original selection or retained coverage")
				}
				if first == nil {
					first = daemon.DeepCopy()
				} else if !reflect.DeepEqual(first.Spec, daemon.Spec) || first.Generation != daemon.Generation {
					t.Fatal("repeated reconciliation multiplied scheduling terms")
				}
			}
			storedNodePhase(f, a, blockpernode.Retiring)
			storedNodePhase(f, b, blockpernode.Active)
			storedNodePhase(f, c, blockpernode.Active)
			removeStoppedProducerPod(f, aPod)
			f.reconcile()
			storedNodePhase(f, a, blockpernode.Released)
			if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(added), added); err != nil || added.Annotations[blockpernode.OwnerAnnotation] != "" {
				t.Fatalf("cleanup assigned a newly selected Node: %v", err)
			}
		})
	}
}

func testStorageGateSharedWatcher(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	for _, failure := range []string{"missing", "unavailable"} {
		for _, resource := range []string{"valid", "malformed", "foreign"} {
			t.Run(failure+"/"+resource, func(t *testing.T) {
				f := fixture(t)
				a, b, daemon, aPod, bPod := retirementProducerFixture(f)
				added := f.target("new")
				added.Labels["retained"] = "true"
				if err := f.c.Update(f.ctx, added); err != nil {
					t.Fatal(err)
				}
				assignment := blockpernode.WatcherTargets{Version: 1, ConfigUID: f.config.UID, Group: "previous-group"}
				for i, node := range []*corev1.Node{a, b} {
					agent := []*corev1.Pod{aPod, bPod}[i]
					assignment.Targets = append(assignment.Targets, blockpernode.WatcherTarget{Name: node.Name, UID: node.UID, OwnershipGeneration: "generation", Timing: &blockpernode.ProbeTiming{ProbeInterval: metav1.Duration{Duration: time.Second}, IOTimeout: metav1.Duration{Duration: 2 * time.Second}, MaxConsecutiveFailures: 3}, Probe: &blockpernode.ProbeMapping{AgentPodUID: agent.UID, ClaimName: agent.Name + "-probe", ClaimUID: agent.UID, DevicePath: blockpernode.DevicePath(i)}})
				}
				assignment.Targets[1].Probe.StorageClassName = f.class.Name
				assignment.Targets[1].Probe.StorageClassUID = f.class.UID
				deployment, err := buildWatcherDeployment(f.config, assignment, []string{"existing-host"}, "watcher:pinned")
				if err != nil {
					t.Fatal(err)
				}
				deployment.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(f.config, api.GroupVersion.WithKind("StorageBasedRemediationConfig"))}
				deployment.Spec.Template.Annotations["extension"] = "preserved"
				deployment.Spec.Template.Spec.Volumes = append(deployment.Spec.Template.Spec.Volumes, corev1.Volume{Name: "extension", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
				deployment.Spec.Template.Spec.Containers = append(deployment.Spec.Template.Spec.Containers, corev1.Container{Name: "extension", Image: "sidecar:pinned", VolumeMounts: []corev1.VolumeMount{{Name: "extension", MountPath: "/extension"}}})
				var metadata map[string]json.RawMessage
				if err := json.Unmarshal([]byte(deployment.Spec.Template.Spec.Containers[0].Env[0].Value), &metadata); err != nil {
					t.Fatal(err)
				}
				metadata["future"] = json.RawMessage(`{"identity":9007199254740993}`)
				var targets []map[string]json.RawMessage
				if err := json.Unmarshal(metadata["targets"], &targets); err != nil {
					t.Fatal(err)
				}
				targets[1]["extension"] = json.RawMessage(`{"preserve":true}`)
				metadata["targets"], _ = json.Marshal(targets)
				encoded, _ := json.Marshal(metadata)
				deployment.Spec.Template.Spec.Containers[0].Env[0].Value = string(encoded)
				f.create(deployment)
				rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "original-watcher", Namespace: f.config.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))}}, Spec: appsv1.ReplicaSetSpec{Selector: deployment.Spec.Selector.DeepCopy(), Template: *deployment.Spec.Template.DeepCopy()}}
				f.create(rs)
				oldWatcher := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "original-watcher", Namespace: f.config.Namespace, Labels: rs.Spec.Template.Labels, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}}, Spec: *rs.Spec.Template.Spec.DeepCopy()}
				oldWatcher.Spec.NodeName = "existing-host"
				f.create(oldWatcher)
				oldSpec := oldWatcher.Spec.DeepCopy()
				if err := f.r.saveProbeAssignment(f.ctx, b, f.config, assignment.Targets[1].Probe, oldWatcher.UID); err != nil {
					t.Fatal(err)
				}
				activeAuthority := b.Annotations[blockpernode.AssignmentAnnotation]
				if resource == "malformed" {
					deployment.Spec.Template.Spec.Containers[0].Env[0].Value = "{broken"
				} else if resource == "foreign" {
					deployment.OwnerReferences[0].UID = "foreign-config"
				}
				if err := f.c.Update(f.ctx, deployment); err != nil {
					t.Fatal(err)
				}
				before := deployment.DeepCopy()
				delete(f.config.Spec.NodeSelector, "previous")
				f.config.Spec.NodeSelector["retained"] = "true"
				f.saveSpec()
				if failure == "missing" {
					f.config.Status.StorageValidation = &api.StorageValidationStatus{ConcurrentReadable: ptr.To(true), StorageClassName: f.class.Name, StorageClassUID: f.class.UID}
					if err := f.c.Status().Update(f.ctx, f.config); err != nil {
						t.Fatal(err)
					}
					if err := f.c.Delete(f.ctx, f.class); err != nil {
						t.Fatal(err)
					}
				} else {
					f.reader.classFailure = true
				}
				removeStoppedProducerPod(f, aPod)
				for range 3 {
					_, reconcileErr := f.r.Reconcile(f.ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.config)})
					if (reconcileErr != nil) != (resource == "malformed") {
						t.Fatalf("unexpected cleanup result for %s: %v", resource, reconcileErr)
					}
					if resource == "malformed" && !strings.Contains(reconcileErr.Error(), "cannot prune malformed watcher assignment") {
						t.Fatalf("cleanup lost the watcher prune error: %v", reconcileErr)
					}
					if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(f.config), f.config); err != nil {
						t.Fatal(err)
					}
					f.condition(api.SBRConfigConditionWatcherResourcesReady, metav1.ConditionUnknown, "StateUnavailable")
				}
				storedNodePhase(f, a, blockpernode.Retiring)
				storedNodePhase(f, b, blockpernode.Active)
				if b.Annotations[blockpernode.AssignmentAnnotation] != activeAuthority {
					t.Fatal("cleanup changed retained watcher authority")
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil {
					t.Fatal(err)
				}
				if resource == "malformed" {
					if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
						t.Fatal(err)
					}
					terms := daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
					want := []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{b.Name}}}
					if daemon.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType || len(terms) != 1 || !reflect.DeepEqual(terms[0].MatchFields, want) {
						t.Fatalf("prune failure prevented limiting agents to retained Node %s: %+v", b.Name, terms)
					}
				}
				if resource != "valid" {
					if !reflect.DeepEqual(before.Spec, deployment.Spec) {
						t.Fatal("cleanup changed a malformed or foreign watcher")
					}
					return
				}
				actual, valid := watcherPodAssignment(&deployment.Spec.Template.Spec, "")
				if !valid || len(actual.Targets) != 2 || actual.Targets[0].Probe != nil || actual.Targets[0].Timing != nil || !reflect.DeepEqual(actual.Targets[1], assignment.Targets[1]) {
					t.Fatalf("cleanup did not subtract only the retired probe: %+v", actual)
				}
				var gotMetadata map[string]json.RawMessage
				if err := json.Unmarshal([]byte(deployment.Spec.Template.Spec.Containers[0].Env[0].Value), &gotMetadata); err != nil {
					t.Fatal(err)
				}
				var gotTargets []map[string]json.RawMessage
				if err := json.Unmarshal(gotMetadata["targets"], &gotTargets); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotTargets[1], targets[1]) || string(gotMetadata["future"]) != string(metadata["future"]) {
					t.Fatal("cleanup discarded retained JSON fields or changed a large identity number")
				}
				comparison := deployment.DeepCopy()
				comparison.Spec.Template.Spec.Containers[0].Env = before.Spec.Template.Spec.Containers[0].Env
				comparison.Spec.Template.Spec.Containers[0].VolumeDevices = before.Spec.Template.Spec.Containers[0].VolumeDevices
				comparison.Spec.Template.Spec.Volumes = before.Spec.Template.Spec.Volumes
				if !reflect.DeepEqual(before.Spec, comparison.Spec) || len(deployment.Spec.Template.Spec.Volumes) != 2 || len(deployment.Spec.Template.Spec.Containers[0].VolumeDevices) != 1 || deployment.Spec.Template.Spec.Containers[0].VolumeDevices[0].Name != "probe-1" {
					t.Fatal("cleanup changed retained fields or kept the retired volume/device")
				}
				first := deployment.DeepCopy()
				f.reconcile()
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(deployment), deployment); err != nil || !reflect.DeepEqual(first.Spec, deployment.Spec) || first.Generation != deployment.Generation {
					t.Fatalf("cleanup was not idempotent: %v", err)
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(oldWatcher), oldWatcher); err != nil || !reflect.DeepEqual(oldSpec, &oldWatcher.Spec) {
					t.Fatalf("cleanup changed the old Pod spec: %v", err)
				}
				replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "replacement-watcher", Namespace: f.config.Namespace, Labels: deployment.Spec.Template.Labels, OwnerReferences: oldWatcher.OwnerReferences}, Spec: *deployment.Spec.Template.Spec.DeepCopy()}
				replacement.Spec.NodeName = "existing-host"
				f.create(replacement)
				removeStoppedProducerPod(f, oldWatcher)
				for range 2 {
					f.reconcile()
				}
				storedNodePhase(f, a, blockpernode.Released)
				storedNodePhase(f, b, blockpernode.Active)
				if b.Annotations[blockpernode.AssignmentAnnotation] != activeAuthority {
					t.Fatal("cleanup changed active authority")
				}
				if failure == "missing" && !ptr.Deref(f.config.Status.StorageValidation.ConcurrentReadable, false) {
					t.Fatal("cleanup removed accepted class-read evidence")
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(added), added); err != nil || added.Annotations[blockpernode.OwnerAnnotation] != "" {
					t.Fatalf("cleanup assigned a newly selected Node: %v", err)
				}
				if failure == "unavailable" {
					f.reader.classFailure = false
					f.reconcile()
					f.expectLog("BlockPerNode storage configuration check passed")
					storedNodePhase(f, added, blockpernode.Active)
				}
			})
		}
	}
}
