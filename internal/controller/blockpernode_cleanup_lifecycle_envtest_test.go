/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
)

// Lifecycle and watch integration: cases A27 through A31 at the approved API
// boundary. These specs run real managers against the suite API and change
// API objects: the watches schedule reconciliation, and every observable
// outcome comes back through the API.
var _ = Describe("BlockPerNode bounded cleanup: lifecycle and watches", func() {
	Describe("detect-only mode spanning the deadline", func() {
		It("holds every cleanup action and resumes the original deadline", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Hour, oosDelay: time.Millisecond,
				confirmedAgo: 4 * time.Minute, detectOnly: true,
			})
			acceptedBefore := *envClaimLiveRequest(fixture.request).GetCondition(
				medik8sv1alpha1.SBRRemediationConditionAccepted)
			confirmedBefore := *envClaimLiveRequest(fixture.request).Status.OOSConfirmedAt
			harness := startCleanupManager(fixture, false)
			defer harness.Stop()

			// During the hold: no new OOS, no restoration, no workload
			// check, no result, even with the saved deadline long past.
			nodeBefore := envClaimLiveNode(fixture.node.Name)
			Consistently(func() bool {
				_, err := cleanupPass(harness.reconciler, fixture)
				Expect(err).NotTo(HaveOccurred())
				node := envClaimLiveNode(fixture.node.Name)
				return node.ResourceVersion == nodeBefore.ResourceVersion
			}, 2*time.Second, 200*time.Millisecond).Should(BeTrue(),
				"the hold writes nothing to the Node")
			cleanupRequireNoTerminal(fixture)

			// Disabling detect-only mode is an API change: the configuration
			// watch must schedule the request without any manual drive.
			config := &medik8sv1alpha1.StorageBasedRemediationConfig{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fixture.config), config)).To(Succeed())
			config.Spec.DetectOnlyMode = nil
			Expect(k8sClient.Update(ctx, config)).To(Succeed())

			// The resumed request keeps both timestamps and completes with
			// the deadline reason: the hold never restarts the window.
			Eventually(func() string {
				live := envClaimLiveRequest(fixture.request)
				if condition := live.GetCondition(medik8sv1alpha1.SBRRemediationConditionSucceeded); condition != nil {
					return condition.Reason
				}
				return ""
			}, 20*time.Second, 200*time.Millisecond).Should(Equal(ReasonOutOfServiceWaitCompleted))

			live := envClaimLiveRequest(fixture.request)
			accepted := live.GetCondition(medik8sv1alpha1.SBRRemediationConditionAccepted)
			Expect(accepted.Reason).To(Equal(acceptedBefore.Reason))
			Expect(accepted.LastTransitionTime).To(Equal(acceptedBefore.LastTransitionTime))
			Expect(live.Status.OOSConfirmedAt.Time).To(Equal(confirmedBefore.Time))
		})
	})

	Describe("deletion during a blocked observation", func() {
		It("releases the owned restrictions without waiting for the window", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond,
				confirmedAgo: 2 * time.Second, cordoned: true, tainted: true,
			})
			// The blocking filter is installed before the manager starts, so
			// the first reconcile the informer schedules already blocks on
			// the Pod list and cannot publish an early result through the
			// unfiltered transport.
			harness := startCleanupManager(fixture, true, func(transport *cleanupTransport) {
				transport.cleanupAddFilter(cleanupBlockRequest("GET", "/api/v1/pods"))
			})
			defer harness.Stop()

			// A Node annotation change schedules the request through the
			// Node watch, and the observation blocks on the Pod list. The
			// ownership record and the assignment stay untouched.
			node := envClaimLiveNode(fixture.node.Name)
			node.Annotations["test.medik8s.io/trigger"] = "1"
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			Eventually(func() int {
				return harness.transport.cleanupCount("GET", "/api/v1/pods")
			}, 20*time.Second, 100*time.Millisecond).Should(BeNumerically(">=", 1),
				"the manager's reconcile reached the blocked observation")
			podsReadsSoFar := harness.transport.cleanupCount("GET", "/api/v1/pods")

			// The deletion arrives through the live API while the list is
			// blocked. A test finalizer keeps the object observable.
			live := envClaimLiveRequest(fixture.request)
			live.Finalizers = append(live.Finalizers, "test.medik8s.io/hold")
			Expect(k8sClient.Update(ctx, live)).To(Succeed())
			Expect(k8sClient.Delete(ctx, envClaimLiveRequest(fixture.request))).To(Succeed())

			// Release finishes inside a short bound, without the cleanup
			// window, and no new terminal result appears.
			Eventually(func() bool {
				current := envClaimLiveRequest(fixture.request)
				for _, finalizer := range current.Finalizers {
					if finalizer == SBRRemediationFinalizer {
						return false
					}
				}
				return true
			}, 15*time.Second, 100*time.Millisecond).Should(BeTrue(),
				"the SBR finalizer is removed promptly")

			target := envClaimLiveNode(fixture.node.Name)
			Expect(target.Spec.Unschedulable).To(BeFalse(), "the owned cordon is released")
			Expect(cleanupExactTaint(target)).To(BeNil(), "the owned taint is released")
			Expect(envClaimOwnerRecord(target)).To(Equal(noderestrictions.Record{}))
			Expect(envClaimLiveRequest(fixture.request).GetCondition(
				medik8sv1alpha1.SBRRemediationConditionSucceeded)).To(BeNil(),
				"a deleting request gains no new success result")
			Expect(harness.transport.cleanupCount("GET", "/api/v1/pods")).
				To(Equal(podsReadsSoFar),
					"cancellation prevents further workload reads after the deletion")
		})
	})

	Describe("a recorded terminal result", func() {
		It("is preserved while Node events still cause permitted repair", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Hour, oosDelay: time.Millisecond,
				confirmedAgo: 4 * time.Minute, terminal: ReasonOutOfServiceWaitCompleted,
				cordoned: true, tainted: true,
			})
			started := time.Now()
			harness := startCleanupManager(fixture, true)
			defer harness.Stop()
			recorded := envClaimLiveRequest(fixture.request)
			recordedSucceeded := *recorded.GetCondition(medik8sv1alpha1.SBRRemediationConditionSucceeded)

			// Someone removes the cordon: the Node watch schedules the
			// request, and the maintenance repairs the cordon through its
			// assignment gate, without a new scan or a new result.
			node := envClaimLiveNode(fixture.node.Name)
			node.Spec.Unschedulable = false
			Expect(k8sClient.Update(ctx, node)).To(Succeed())

			// The repair must arrive before the periodic retry becomes due:
			// the initial terminal reconcile schedules its own recheck one
			// cordonRepairRecheck after the manager started, so a repair
			// observed before that deadline came from the Node watch.
			Eventually(func() bool {
				return envClaimLiveNode(fixture.node.Name).Spec.Unschedulable
			}, 8*time.Second, 200*time.Millisecond).Should(BeTrue(),
				"a Node event still causes permitted restriction repair")
			Expect(time.Since(started)).To(BeNumerically("<", cordonRepairRecheck),
				"the Node watch scheduled the repair, not the periodic retry")

			preserved := envClaimLiveRequest(fixture.request)
			succeeded := preserved.GetCondition(medik8sv1alpha1.SBRRemediationConditionSucceeded)
			Expect(succeeded.Reason).To(Equal(recordedSucceeded.Reason))
			Expect(succeeded.Status).To(Equal(recordedSucceeded.Status))
			Expect(succeeded.LastTransitionTime).To(Equal(recordedSucceeded.LastTransitionTime))
			Expect(succeeded.Message).To(Equal(recordedSucceeded.Message))
			Expect(preserved.Status.OOSConfirmedAt.Time).
				To(Equal(recorded.Status.OOSConfirmedAt.Time))
			Expect(harness.transport.cleanupCount("GET", "/api/v1/pods")).To(BeZero(),
				"post-success maintenance runs no workload scans")
		})
	})

	Describe("recovery and NHC timeout signals", func() {
		It("completes the active request although the Node is Ready and NHC timed out", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			// Node recovery evidence: the target reports Ready again.
			node := envClaimLiveNode(fixture.node.Name)
			node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
				Type:   corev1.NodeReady,
				Status: corev1.ConditionTrue,
				Reason: "KubeletReady",
			})
			Expect(k8sClient.Status().Update(ctx, node)).To(Succeed())
			// The NHC timeout annotation is NHC state: the peer path has no
			// input for it, so it cannot cancel the request.
			live := envClaimLiveRequest(fixture.request)
			if live.Annotations == nil {
				live.Annotations = map[string]string{}
			}
			live.Annotations["remediation.medik8s.io/nhc-timed-out"] = "true"
			Expect(k8sClient.Update(ctx, live)).To(Succeed())

			result, err := cleanupPass(cleanupPeer(fixture), fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			Expect(cleanupExactTaint(envClaimLiveNode(fixture.node.Name))).NotTo(BeNil(),
				"a Ready Node and an NHC timeout never cancel an active request")
			cleanupRequireResult(fixture, ReasonWorkloadCleanupObserved)
		})
	})

	Describe("the protected resources of the cleanup operation", func() {
		It("never sends a delete request for Pods, VMIs, attachments, claims, or volumes", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond,
			})
			cleanupPod(fixture, "audited-workload")
			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)

			// The full cleanup, retries included, runs through the audited
			// transport. The request then enters deletion and releases.
			for pass := 0; pass < 2; pass++ {
				_, err := cleanupPass(peer, fixture)
				Expect(err).NotTo(HaveOccurred())
			}
			cleanupRequireNoTerminal(fixture, "a remaining Pod keeps the request open")
			live := envClaimLiveRequest(fixture.request)
			live.Finalizers = append(live.Finalizers, "test.medik8s.io/hold")
			Expect(k8sClient.Update(ctx, live)).To(Succeed())
			Expect(k8sClient.Delete(ctx, envClaimLiveRequest(fixture.request))).To(Succeed())
			_, err := cleanupPass(peer, fixture)
			Expect(err).NotTo(HaveOccurred())
			Expect(envClaimLiveRequest(fixture.request).Finalizers).
				NotTo(ContainElement(SBRRemediationFinalizer))

			for _, path := range []string{
				"/pods", "/volumeattachments", "/persistentvolumeclaims", "/persistentvolumes",
				"/virtualmachineinstances", "kubevirt.io",
			} {
				Expect(transport.cleanupHasDeleteOn(path)).To(BeZero(),
					"cleanup and retries never delete %s", path)
			}
			for _, entry := range transport.cleanupEntries() {
				Expect(entry.path).NotTo(ContainSubstring("kubevirt.io"),
					"the cleanup never discovers KubeVirt APIs")
			}
		})
	})
})
