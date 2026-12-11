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

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

// The bounded live observation: cases A12 through A19 and the scan side of
// A23, at the approved API boundary. The specs create Pods, claims, volumes,
// and attachments through the API and check only stored CR status and
// API-visible operations.
var _ = Describe("BlockPerNode bounded cleanup: live workload observation", func() {
	Describe("one complete empty scan", func() {
		It("completes early with all five conditions in one update", func() {
			fixture := cleanupSetup(cleanupOptions{acceptedAgo: time.Second, oosDelay: time.Millisecond})

			updates := cleanupWatchRequest(fixture, func() {
				result, err := cleanupPass(cleanupPeer(fixture), fixture)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			})

			cleanupRequireResult(fixture, ReasonWorkloadCleanupObserved)
			cleanupRequireAtomicResult(updates, ReasonWorkloadCleanupObserved)
		})
	})

	Describe("evidence that stays present", func() {
		It("does not complete early while a VolumeAttachment remains on the Node", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			cleanupVolumeAttachment(fixture, envClaimName("va"), envClaimName("pv"))

			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)
			result, err := cleanupPass(peer, fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck),
				"a present attachment repeats the scan inside the window")
			cleanupRequireNoTerminal(fixture)

			// The attachment read runs independently of the empty Pod list.
			Expect(transport.cleanupCount("GET", "/apis/storage.k8s.io/v1/volumeattachments")).
				To(BeNumerically(">", 0), "the attachment check never depends on the Pod check")
		})

		It("counts a terminating Pod as present", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			pod := cleanupPod(fixture, "terminating-workload")
			cleanupTerminating(pod)

			_, err := cleanupPass(cleanupPeer(fixture), fixture)

			Expect(err).NotTo(HaveOccurred())
			cleanupRequireNoTerminal(fixture,
				"a deleting Pod is not completed cleanup")
		})

		It("counts a terminating attachment as present", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			attachment := cleanupVolumeAttachment(fixture, envClaimName("va"), envClaimName("pv"))
			cleanupTerminating(attachment)

			_, err := cleanupPass(cleanupPeer(fixture), fixture)

			Expect(err).NotTo(HaveOccurred())
			cleanupRequireNoTerminal(fixture,
				"a deleting attachment is not completed cleanup")
		})
	})

	Describe("identity-checked exclusions", func() {
		breakPodOwnership := func(fixture *cleanupFixture) *cleanupProbeChain {
			chain := cleanupCreateProbeChain(fixture, "csi.probe.example.test")
			pod := chain.agentPod.DeepCopy()
			pod.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "DaemonSet",
				Name: "another-daemonset", UID: "00000000-0000-4000-8000-000000000000",
			}}
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			return chain
		}
		breakPodLabel := func(fixture *cleanupFixture) *cleanupProbeChain {
			chain := cleanupCreateProbeChain(fixture, "csi.probe.example.test")
			pod := chain.agentPod.DeepCopy()
			delete(pod.Labels, blockpernode.ConfigurationUIDLabel)
			Expect(k8sClient.Update(ctx, pod)).To(Succeed())
			return chain
		}
		breakClaimOwnership := func(fixture *cleanupFixture) *cleanupProbeChain {
			chain := cleanupCreateProbeChain(fixture, "csi.probe.example.test")
			claim := chain.claim.DeepCopy()
			claim.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Pod",
				Name: "another-pod", UID: "00000000-0000-4000-8000-000000000000",
			}}
			Expect(k8sClient.Update(ctx, claim)).To(Succeed())
			return chain
		}
		breakVolumeLink := func(fixture *cleanupFixture) *cleanupProbeChain {
			chain := cleanupCreateProbeChain(fixture, "csi.probe.example.test")
			volume := chain.volume.DeepCopy()
			volume.Spec.ClaimRef.UID = "00000000-0000-4000-8000-000000000001"
			Expect(k8sClient.Update(ctx, volume)).To(Succeed())
			return chain
		}
		// The attachment spec is immutable, so the mismatched attachments
		// are created mismatched.
		breakAttachmentAttacher := func(fixture *cleanupFixture) *cleanupProbeChain {
			return cleanupCreateProbeChain(fixture, "csi.probe.example.test",
				func(attachment *storagev1.VolumeAttachment) {
					attachment.Spec.Attacher = "csi.another.example.test"
				})
		}
		breakAttachmentVolume := func(fixture *cleanupFixture) *cleanupProbeChain {
			return cleanupCreateProbeChain(fixture, "csi.probe.example.test",
				func(attachment *storagev1.VolumeAttachment) {
					other := "another-volume"
					attachment.Spec.Source.PersistentVolumeName = &other
				})
		}

		for name, breakLink := range map[string]func(*cleanupFixture) *cleanupProbeChain{
			"a Pod owned by another DaemonSet":      breakPodOwnership,
			"a Pod without the configuration label": breakPodLabel,
			"a claim owned by another Pod":          breakClaimOwnership,
			"a volume bound to another claim":       breakVolumeLink,
			"an attachment from another driver":     breakAttachmentAttacher,
			"an attachment naming another volume":   breakAttachmentVolume,
		} {
			breakLink := breakLink
			It("keeps counting after "+name, func() {
				fixture := cleanupSetup(cleanupOptions{
					acceptedAgo: time.Second, oosDelay: time.Millisecond,
				})
				breakLink(fixture)

				result, err := cleanupPass(cleanupPeer(fixture), fixture)

				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically(">", 0))
				cleanupRequireNoTerminal(fixture,
					"an unproven exclusion never authorizes early completion")
			})
		}

		It("excludes only the fully identified agent Pod and its linked probe attachment", func() {
			fixture := cleanupSetup(cleanupOptions{acceptedAgo: time.Second, oosDelay: time.Millisecond})
			chain := cleanupCreateProbeChain(fixture, "csi.probe.example.test")

			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)
			result, err := cleanupPass(peer, fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			cleanupRequireResult(fixture, ReasonWorkloadCleanupObserved)

			// The excluded objects stay: the scan never deletes resources.
			Expect(transport.cleanupHasDeleteOn("/pods")).To(BeZero())
			Expect(transport.cleanupHasDeleteOn("/volumeattachments")).To(BeZero())
			Expect(transport.cleanupHasDeleteOn("/persistentvolumeclaims")).To(BeZero())
			Expect(transport.cleanupHasDeleteOn("/persistentvolumes")).To(BeZero())
			Expect(chain.agentPod.UID).NotTo(BeEmpty())
		})

		It("keeps a relevant workload counted beside an otherwise valid probe", func() {
			fixture := cleanupSetup(cleanupOptions{acceptedAgo: time.Second, oosDelay: time.Millisecond})
			cleanupCreateProbeChain(fixture, "csi.probe.example.test")
			cleanupPod(fixture, "ordinary-workload")

			result, err := cleanupPass(cleanupPeer(fixture), fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			cleanupRequireNoTerminal(fixture)
		})
	})

	Describe("checks that cannot complete", func() {
		It("treats a denied Pod list as incomplete, not empty", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)
			transport.cleanupAddFilter(cleanupFailWith("GET", "/api/v1/pods", 403))

			result, err := cleanupPass(peer, fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			cleanupRequireNoTerminal(fixture)
			// The attachment check still ran.
			Expect(transport.cleanupCount("GET", "/apis/storage.k8s.io/v1/volumeattachments")).
				To(BeNumerically(">", 0))
		})

		It("treats a paginated list with an unread page as incomplete, even when the visible page is empty", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
			})
			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)
			transport.cleanupAddFilter(cleanupStallPodList(fixture.node.Name))

			result, err := cleanupPass(peer, fixture)

			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			cleanupRequireNoTerminal(fixture)

			// The scanner tried to read past the page it could see.
			Expect(transport.cleanupCount("GET", "/api/v1/pods")).
				To(BeNumerically(">=", 2), "the unread page was attempted")
		})

		It("abandons a blocked read at the deadline and completes with the deadline reason", func() {
			fixture := cleanupSetup(cleanupOptions{
				acceptedAgo: time.Hour, oosDelay: time.Millisecond,
				confirmedAgo: cleanupObservationWindow - 5*time.Second,
			})
			transport := &cleanupTransport{}
			peer, _ := cleanupControlledReconciler(fixture, transport)
			transport.cleanupAddFilter(cleanupBlockRequest("GET", "/api/v1/pods"))

			started := time.Now()
			result, err := cleanupPass(peer, fixture)

			Expect(err).NotTo(HaveOccurred())
			// The scan ended with the window: neither earlier, nor on a new
			// window, nor without the fresh final gates.
			Expect(time.Since(started)).To(BeNumerically(">=", 3*time.Second))
			Expect(time.Since(started)).To(BeNumerically("<", 2*time.Minute))
			Expect(result.RequeueAfter).To(Equal(cordonRepairRecheck))
			cleanupRequireResult(fixture, ReasonOutOfServiceWaitCompleted)
		})
	})
})
