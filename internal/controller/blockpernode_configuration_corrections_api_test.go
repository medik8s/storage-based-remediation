package controller

import (
	"reflect"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func retirementProducerFixture(f *storageAPIFixture) (*corev1.Node, *corev1.Node, *appsv1.DaemonSet, *corev1.Pod, *corev1.Pod) {
	f.t.Helper()
	a, b := f.target("old-a"), f.target("old-b")
	for _, node := range []*corev1.Node{a, b} {
		node.Labels["previous"] = "true"
		ownerFor(f.config, node, "previous-group")
		if err := f.c.Update(f.ctx, node); err != nil {
			f.t.Fatal(err)
		}
	}
	b.Labels["retained"] = "true"
	if err := f.c.Update(f.ctx, b); err != nil {
		f.t.Fatal(err)
	}
	f.config.Spec.NodeSelector["previous"] = "true"
	f.saveSpec()
	daemon, aPod, _, _ := f.producer(a)
	bPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "retained-agent", Namespace: f.config.Namespace, OwnerReferences: aPod.OwnerReferences}, Spec: *aPod.Spec.DeepCopy()}
	bPod.Spec.NodeName = b.Name
	f.create(bPod)
	return a, b, daemon, aPod, bPod
}

func storedNodePhase(f *storageAPIFixture, node *corev1.Node, want string) {
	f.t.Helper()
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(node), node); err != nil {
		f.t.Fatal(err)
	}
	owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
	if err != nil || owner.Phase != want {
		f.t.Fatalf("Node %s owner=%+v, want phase %s: %v", node.Name, owner, want, err)
	}
}

func removeStoppedProducerPod(f *storageAPIFixture, pod *corev1.Pod) {
	f.t.Helper()
	if err := f.c.Delete(f.ctx, pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &pod.UID}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(pod), &corev1.Pod{}); !apierrors.IsNotFound(err) {
		f.t.Fatalf("stopped producer Pod still exists: %v", err)
	}
}

func testStorageGateProducerRetirement(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	for _, storage := range []string{"missing", "unavailable", "invalid"} {
		for _, selection := range []string{"shrinking", "expansion", "disjoint", "mixed"} {
			t.Run(storage+"/"+selection, func(t *testing.T) {
				f := fixture(t)
				a, b, daemon, aPod, bPod := retirementProducerFixture(f)
				added := f.target("new")
				added.Labels["retained"] = "true"
				if err := f.c.Update(f.ctx, added); err != nil {
					t.Fatal(err)
				}
				terms := &daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
				*terms = append(*terms, *(*terms)[0].DeepCopy())
				(*terms)[1].MatchExpressions = append((*terms)[1].MatchExpressions, corev1.NodeSelectorRequirement{Key: "disk", Operator: corev1.NodeSelectorOpExists})
				if err := f.c.Update(f.ctx, daemon); err != nil {
					t.Fatal(err)
				}
				before := daemon.DeepCopy()
				var retained []string
				switch selection {
				case "shrinking":
					f.config.Spec.NodeSelector["retained"] = "true"
					retained = []string{b.Name}
				case "expansion":
					delete(f.config.Spec.NodeSelector, "previous")
				case "disjoint":
					f.config.Spec.NodeSelector["previous"] = "false"
					added.Labels["previous"] = "false"
					if err := f.c.Update(f.ctx, added); err != nil {
						t.Fatal(err)
					}
				case "mixed":
					delete(f.config.Spec.NodeSelector, "previous")
					f.config.Spec.NodeSelector["retained"] = "true"
					retained = []string{b.Name}
				}
				switch storage {
				case "missing":
					f.config.Spec.SharedStorageClass = "missing-after-selection-change"
				case "unavailable":
					f.reader.classFailure = true
				case "invalid":
					class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: f.class.Name + "-static"}, Provisioner: "kubernetes.io/no-provisioner"}
					f.create(class)
					f.config.Spec.SharedStorageClass = class.Name
				}
				f.saveSpec()
				for range 2 {
					f.reconcile()
				}
				if storage == "unavailable" {
					f.expectLog("cannot read the selected StorageClass")
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
					t.Fatal(err)
				}
				if selection == "expansion" {
					if !reflect.DeepEqual(before.Spec, daemon.Spec) {
						t.Fatal("storage rejection changed a producer without retirement")
					}
				} else {
					if daemon.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType || daemon.Spec.UpdateStrategy.RollingUpdate != nil {
						t.Fatal("cleanup restriction can replace retained Pods")
					}
					required := daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
					if len(retained) == 0 {
						if !reflect.DeepEqual(required.NodeSelectorTerms, []corev1.NodeSelectorTerm{{}}) {
							t.Fatal("disjoint selection still permits producer placement")
						}
					} else {
						if len(required.NodeSelectorTerms) != len(*terms) {
							t.Fatal("cleanup changed existing affinity alternatives")
						}
						for i, term := range required.NodeSelectorTerms {
							if !reflect.DeepEqual(term.MatchExpressions, (*terms)[i].MatchExpressions) || len(term.MatchFields) != 1 || term.MatchFields[0].Key != "metadata.name" || term.MatchFields[0].Operator != corev1.NodeSelectorOpIn || !slices.Equal(term.MatchFields[0].Values, retained) {
								t.Fatalf("affinity term permits a new placement: %+v", term)
							}
						}
					}
					comparison := daemon.DeepCopy()
					comparison.Spec.Template.Spec.Affinity = before.Spec.Template.Spec.Affinity.DeepCopy()
					comparison.Spec.UpdateStrategy = before.Spec.UpdateStrategy
					if !reflect.DeepEqual(before.Spec, comparison.Spec) {
						t.Fatal("cleanup changed producer fields outside scheduling")
					}
					storedNodePhase(f, a, blockpernode.Retiring)
					removeStoppedProducerPod(f, aPod)
					if selection == "disjoint" {
						removeStoppedProducerPod(f, bPod)
					}
					for range 2 {
						f.reconcile()
					}
					storedNodePhase(f, a, blockpernode.Released)
					if selection == "disjoint" {
						storedNodePhase(f, b, blockpernode.Released)
					} else {
						storedNodePhase(f, b, blockpernode.Active)
						if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(bPod), bPod); err != nil {
							t.Fatal("cleanup removed the retained producer Pod", err)
						}
					}
				}
				if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(added), added); err != nil {
					t.Fatal(err)
				}
				if added.Annotations[blockpernode.OwnerAnnotation] != "" || added.Annotations[blockpernode.AssignmentAnnotation] != "" {
					t.Fatal("storage rejection granted a new Node assignment")
				}
				for _, object := range []client.Object{&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "sbr-agent", Namespace: f.config.Namespace}}, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "sbr-agent-" + f.config.Namespace + "-" + f.config.Name}}} {
					if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
						t.Fatalf("cleanup created producer permissions: %v", err)
					}
				}
				if storage == "unavailable" && selection == "mixed" {
					f.reader.classFailure = false
					for range 2 {
						f.reconcile()
					}
					if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil {
						t.Fatal(err)
					}
					wanted := f.r.buildDaemonSet(f.config, "agent:test")
					if !reflect.DeepEqual(daemon.Spec.UpdateStrategy, wanted.Spec.UpdateStrategy) || !reflect.DeepEqual(daemon.Spec.Template.Spec.Affinity, wanted.Spec.Template.Spec.Affinity) || !reflect.DeepEqual(daemon.Spec.Template.Spec.NodeSelector, wanted.Spec.Template.Spec.NodeSelector) {
						t.Fatal("recovery retained temporary scheduling restrictions")
					}
					storedNodePhase(f, added, blockpernode.Active)
				}
			})
		}
	}
}

func testStorageGateRetirementEvidence(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	f := fixture(t)
	a, _, daemon, aPod, _ := retirementProducerFixture(f)
	f.config.Spec.NodeSelector["retained"] = "true"
	f.config.Spec.SharedStorageClass = "missing-during-retirement"
	f.saveSpec()
	f.config.Status.Retirement = &api.RetirementStatus{Phase: blockpernode.Shutdown,
		ReleaseChecks:  []api.RetirementReleaseCheck{{NodeName: a.Name, NodeUID: string(a.UID), OwnershipGeneration: "generation"}},
		ShutdownChecks: []api.RetirementShutdownCheck{{NodeUID: string(a.UID), PodUID: string(aPod.UID), ContainerID: "test://agent", DisarmRequired: ptr.To(true)}},
	}
	if err := f.c.Status().Update(f.ctx, f.config); err != nil {
		t.Fatal(err)
	}
	before := daemon.DeepCopy()
	for _, stage := range []string{"inventory", "release", "termination", "disarm", "complete"} {
		switch stage {
		case "release":
			f.config.Status.Retirement.InventoryComplete = true
			removeStoppedProducerPod(f, aPod)
		case "termination":
			f.config.Status.Retirement.ReleaseChecks[0].Completed = true
		case "disarm":
			check := &f.config.Status.Retirement.ShutdownChecks[0]
			check.TerminationEvidence = &api.RetirementTerminationEvidence{PodUID: check.PodUID, ContainerID: check.ContainerID}
		case "complete":
			f.config.Status.Retirement.ShutdownChecks[0].DisarmConfirmed = true
			f.config.Status.Retirement.Phase = blockpernode.Released
		}
		if err := f.c.Status().Update(f.ctx, f.config); err != nil {
			t.Fatal(err)
		}
		evidence := f.config.Status.Retirement.DeepCopy()
		for range 2 {
			f.reconcile()
		}
		phase := blockpernode.Retiring
		if stage == "complete" {
			phase = blockpernode.Released
		}
		storedNodePhase(f, a, phase)
		if !reflect.DeepEqual(evidence, f.config.Status.Retirement) || !slices.Contains(f.config.Finalizers, StorageBasedRemediationConfigFinalizerName) {
			t.Fatalf("stage %s changed sibling retirement evidence or the finalizer", stage)
		}
		if stage != "complete" {
			if err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon); err != nil || !reflect.DeepEqual(before.Spec, daemon.Spec) {
				t.Fatalf("stage %s changed a producer before sibling retirement completed: %v", stage, err)
			}
		}
	}
}

func testStorageGateProducerGuards(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	for _, scenario := range []string{"missing", "foreign", "external", "match-none", "old-node-pod"} {
		t.Run(scenario, func(t *testing.T) {
			f := fixture(t)
			_, b, daemon, _, bPod := retirementProducerFixture(f)
			f.config.Spec.NodeSelector["retained"] = "true"
			f.config.Spec.SharedStorageClass = "missing-during-cleanup"
			f.saveSpec()
			switch scenario {
			case "missing":
				if err := f.c.Delete(f.ctx, daemon); err != nil {
					t.Fatal(err)
				}
			case "foreign":
				daemon.OwnerReferences[0].UID = "foreign-configuration"
			case "external":
				daemon.OwnerReferences = nil
			case "match-none":
				daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = []corev1.NodeSelectorTerm{{}}
			case "old-node-pod":
				time.Sleep(time.Until(bPod.CreationTimestamp.Add(time.Second)))
				if err := f.c.Delete(f.ctx, b); err != nil {
					t.Fatal(err)
				}
				b.UID, b.ResourceVersion, b.CreationTimestamp = "", "", metav1.Time{}
				f.create(b)
				ownerFor(f.config, b, "previous-group")
				if err := f.c.Update(f.ctx, b); err != nil {
					t.Fatal(err)
				}
				if !bPod.CreationTimestamp.Before(&b.CreationTimestamp) {
					t.Fatal("replacement Node fixture needs an older producer Pod")
				}
			}
			if scenario != "missing" {
				if err := f.c.Update(f.ctx, daemon); err != nil {
					t.Fatal(err)
				}
			}
			before := daemon.DeepCopy()
			for range 2 {
				f.reconcile()
			}
			err := f.c.Get(f.ctx, client.ObjectKeyFromObject(daemon), daemon)
			if scenario == "missing" {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("cleanup created a missing producer: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if scenario == "old-node-pod" {
				if !reflect.DeepEqual(daemon.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, []corev1.NodeSelectorTerm{{}}) {
					t.Fatal("an older Node's Pod authorized a replacement Node placement")
				}
			} else if !reflect.DeepEqual(before.Spec, daemon.Spec) {
				t.Fatalf("cleanup changed protected producer %s", scenario)
			}
		})
	}
}

func testStorageGateWatcherStatus(t *testing.T, fixture func(*testing.T) *storageAPIFixture) {
	for _, failure := range []string{"missing", "unavailable"} {
		t.Run(failure, func(t *testing.T) {
			f := fixture(t)
			node, host := f.target("target"), f.target("host")
			_, agent, claim, _ := f.producer(node)
			watcher := f.receipt(node, host, agent, claim, true)
			f.reconcile()
			if f.config.Status.StorageValidation.ConcurrentReadable == nil || !*f.config.Status.StorageValidation.ConcurrentReadable {
				t.Fatal("initial raw-read receipt was not accepted")
			}
			f.config.SetCondition(api.SBRConfigConditionWatcherResourcesReady, metav1.ConditionTrue, "Ready", "previous complete watcher observation")
			if err := f.c.Status().Update(f.ctx, f.config); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Delete(f.ctx, watcher); err != nil {
				t.Fatal(err)
			}
			var deployments appsv1.DeploymentList
			if err := f.c.List(f.ctx, &deployments, client.InNamespace(f.config.Namespace)); err != nil {
				t.Fatal(err)
			}
			for i := range deployments.Items {
				if err := f.c.Delete(f.ctx, &deployments.Items[i]); err != nil {
					t.Fatal(err)
				}
			}
			added := f.target("during-storage-read-failure")
			if failure == "missing" {
				if err := f.c.Delete(f.ctx, f.class); err != nil {
					t.Fatal(err)
				}
			} else {
				f.reader.classFailure = true
			}
			for range 2 {
				f.reconcile()
				if failure == "missing" {
					f.condition(api.SBRConfigConditionWatcherResourcesReady, metav1.ConditionUnknown, "StateUnavailable")
				} else {
					f.expectLog("will use the saved setup result")
					storedNodePhase(f, added, blockpernode.Active)
				}
				if got := f.config.Status.StorageValidation; got.ConcurrentReadable == nil || !*got.ConcurrentReadable || got.StorageClassUID != f.class.UID {
					t.Fatal("structural uncertainty erased the accepted class read")
				}
			}
		})
	}
}
