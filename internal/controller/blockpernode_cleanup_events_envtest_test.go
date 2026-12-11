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
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
)

// Optional change-only Events: the reporting side of cases A08, A17, and
// A20 through A22 at the approved API boundary. The specs use a real
// recorder that stores Events through the API. A missing Event never
// changes the policy result.
var _ = Describe("BlockPerNode bounded cleanup: optional change-only Events", func() {
	// eventsHarness builds a peer whose findings reports a real reporting
	// worker delivers over a real recorder, and whose stop also shuts the
	// recorder's broadcaster down. Every API operation of the peer,
	// including the Event sink, runs through the controlled transport.
	eventsHarness := func(fixture *cleanupFixture, decorate ...func(*cleanupTransport)) (
		*SBRRemediationReconciler, func(),
	) {
		transport := &cleanupTransport{}
		peer, clientset := cleanupControlledReconciler(fixture, transport)
		recorder, shutdownRecorder := cleanupEventRecorder(clientset)
		peer.Recorder = recorder
		for _, decorateTransport := range decorate {
			decorateTransport(transport)
		}
		stopWorker := startCleanupReportingWorker(peer)
		return peer, func() {
			// The worker stops first, so its last delivery attempt ends
			// before the recorder stops accepting Events.
			stopWorker()
			shutdownRecorder()
		}
	}

	reasonsOf := func(fixture *cleanupFixture) map[string]int {
		counts := map[string]int{}
		for _, event := range cleanupStoredEvents(fixture) {
			counts[event.Reason]++
		}
		return counts
	}

	waitForReasons := func(fixture *cleanupFixture, reasons ...string) {
		Eventually(func() map[string]int {
			present := map[string]int{}
			counts := reasonsOf(fixture)
			for _, reason := range reasons {
				if counts[reason] > 0 {
					present[reason] = counts[reason]
				}
			}
			return present
		}, 15*time.Second, 200*time.Millisecond).Should(HaveLen(len(reasons)),
			"every applicable reason must appear")
	}

	It("reports the exact-taint value conflict and keeps the entry unchanged", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, cordoned: true,
		})
		conflicting := corev1.Taint{
			Key: corev1.TaintNodeOutOfService, Value: "another-actor", Effect: corev1.TaintEffectNoExecute,
		}
		node := envClaimLiveNode(fixture.node.Name)
		node.Spec.Taints = append(node.Spec.Taints, conflicting)
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		before := envClaimLiveNode(fixture.node.Name)

		peer, stopWorker := eventsHarness(fixture)
		defer stopWorker()

		result, err := cleanupPass(peer, fixture)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		waitForReasons(fixture, ReasonOutOfServiceTaintConflict)
		after := envClaimLiveNode(fixture.node.Name)
		Expect(after.Spec.Taints).To(ContainElement(conflicting))
		Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
		Expect(envClaimLiveRequest(fixture.request).Status.OOSConfirmedAt).To(BeNil(),
			"a conflicting taint starts no cleanup window")
		cleanupRequireNoTerminal(fixture)
	})

	It("reports an incomplete check without permitting early success", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		peer, stopWorker := eventsHarness(fixture,
			func(transport *cleanupTransport) {
				transport.cleanupAddFilter(cleanupFailWith("GET", "/api/v1/pods", 403))
			})
		defer stopWorker()

		result, err := cleanupPass(peer, fixture)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		cleanupRequireNoTerminal(fixture)
		waitForReasons(fixture, ReasonWorkloadObservationIncomplete)
		for _, event := range cleanupStoredEvents(fixture) {
			if event.Reason == ReasonWorkloadObservationIncomplete {
				Expect(event.Message).To(ContainSubstring("the Pod count is unknown"),
					"an unread list is never zero confirmed objects")
			}
		}
	})

	It("reports remaining objects and an incomplete check together, with kinds and counts", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		cleanupPod(fixture, "reported-workload")
		peer, stopWorker := eventsHarness(fixture,
			func(transport *cleanupTransport) {
				transport.cleanupAddFilter(
					cleanupFailWith("GET", "/apis/storage.k8s.io/v1/volumeattachments", 403))
			})
		defer stopWorker()

		result, err := cleanupPass(peer, fixture)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		waitForReasons(fixture, ReasonWorkloadsRemain, ReasonWorkloadObservationIncomplete)
		for _, event := range cleanupStoredEvents(fixture) {
			switch event.Reason {
			case ReasonWorkloadsRemain:
				Expect(event.Message).To(ContainSubstring("1 Pod(s)"),
					"established counts identify the resource kinds")
			case ReasonWorkloadObservationIncomplete:
				Expect(event.Message).To(ContainSubstring("the VolumeAttachment count is unknown"))
			}
		}
	})

	It("describes a partial positive count as a lower bound", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		cleanupPod(fixture, "partially-seen-workload")
		peer, stopWorker := eventsHarness(fixture,
			func(transport *cleanupTransport) {
				transport.cleanupAddFilter(cleanupStallPodList(fixture.node.Name))
			})
		defer stopWorker()

		_, err := cleanupPass(peer, fixture)
		Expect(err).NotTo(HaveOccurred())
		waitForReasons(fixture, ReasonWorkloadsRemain, ReasonWorkloadObservationIncomplete)
		for _, event := range cleanupStoredEvents(fixture) {
			if event.Reason == ReasonWorkloadsRemain {
				Expect(event.Message).To(ContainSubstring("at least 1 Pod(s)"),
					"a count from an unfinished list is a lower bound")
			}
		}
	})

	It("keeps the status and the release independent of Event delivery", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		// The reservation succeeds, but the Event sink rejects every write.
		// The transport is captured through the decorator, so the spec can
		// wait for the rejected delivery attempt itself.
		var transport *cleanupTransport
		peer, stopWorker := eventsHarness(fixture,
			func(t *cleanupTransport) {
				transport = t
				t.cleanupAddFilter(cleanupFailWith("POST", "/events", 500))
			})
		defer stopWorker()

		cleanupPod(fixture, "workload-with-failing-events")
		_, err := cleanupPass(peer, fixture)
		Expect(err).NotTo(HaveOccurred())
		cleanupRequireNoTerminal(fixture, "a remaining workload keeps the request open")

		// Wait for the rejected Event POST: the reporting worker reserves
		// the hash first and delivers second, so this proves the release is
		// tested after an actual sink rejection, without an ordering race
		// against the finalizer update below.
		Eventually(func() int {
			return transport.cleanupCount("POST", "/events")
		}, 10*time.Second, 200*time.Millisecond).Should(BeNumerically(">=", 1),
			"the Event POST reached the rejecting sink")

		// The deletion decision and the release never wait for Event
		// delivery. The reporting worker can patch the request metadata at
		// any time, so the finalizer update retries conflicts.
		Eventually(func() error {
			live := envClaimLiveRequest(fixture.request)
			for _, finalizer := range live.Finalizers {
				if finalizer == "test.medik8s.io/hold" {
					return nil
				}
			}
			live.Finalizers = append(live.Finalizers, "test.medik8s.io/hold")
			return k8sClient.Update(ctx, live)
		}, 10*time.Second, 200*time.Millisecond).Should(Succeed())
		Expect(k8sClient.Delete(ctx, envClaimLiveRequest(fixture.request))).To(Succeed())
		_, err = cleanupPass(peer, fixture)
		Expect(err).NotTo(HaveOccurred())
		Expect(envClaimLiveRequest(fixture.request).Finalizers).
			NotTo(ContainElement(SBRRemediationFinalizer),
				"the release finishes although no Event can be delivered")

		// A failed Event write stores nothing, and the reservation still
		// marks the findings as reported.
		Consistently(func() int {
			return len(cleanupStoredEvents(fixture))
		}, 2*time.Second, 200*time.Millisecond).Should(BeZero())
		expectedHash := envClaimLiveRequest(fixture.request).Annotations[cleanupFindingsHashAnnotation]
		Expect(expectedHash).NotTo(BeEmpty(),
			"the reserved hash proves the delivery was attempted")
	})

	It("stores no new Events for unchanged findings across peers", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		cleanupPod(fixture, "stable-workload")
		peer, stopWorker := eventsHarness(fixture)
		defer stopWorker()

		_, err := cleanupPass(peer, fixture)
		Expect(err).NotTo(HaveOccurred())
		waitForReasons(fixture, ReasonWorkloadsRemain)
		firstCounts := reasonsOf(fixture)
		Expect(firstCounts[ReasonWorkloadsRemain]).To(Equal(1))

		// The same findings through a replacement peer: the reserved hash
		// suppresses the duplicate report.
		replacement, stopSecond := eventsHarness(fixture)
		defer stopSecond()
		_, err = cleanupPass(replacement, fixture)
		Expect(err).NotTo(HaveOccurred())

		Consistently(func() map[string]int {
			return reasonsOf(fixture)
		}, 3*time.Second, 300*time.Millisecond).Should(Equal(firstCounts),
			"unchanged findings create no new or repeated Events")
	})

	It("drops the report when the reporting reservation cannot confirm", func() {
		fixture := cleanupSetup(cleanupOptions{
			acceptedAgo: time.Second, oosDelay: time.Millisecond, confirmedAgo: 2 * time.Second,
		})
		// The reservation PATCH parks until its own operation deadline ends
		// it, and signals both ends of its lifecycle, so the spec asserts
		// that the reporting timeout - not the manager shutdown - is what
		// dropped the reservation.
		patchStarted := make(chan struct{}, 1)
		patchEnded := make(chan error, 1)
		peer, stopWorker := eventsHarness(fixture,
			func(transport *cleanupTransport) {
				transport.cleanupAddFilter(func(
					request *http.Request, _ http.RoundTripper,
				) (*http.Response, error, bool) {
					if request.Method == http.MethodPatch &&
						strings.Contains(request.URL.Path, "/storagebasedremediations/") &&
						!strings.HasSuffix(request.URL.Path, "/status") {
						select {
						case patchStarted <- struct{}{}:
						default:
						}
						<-request.Context().Done()
						err := request.Context().Err()
						select {
						case patchEnded <- err:
						default:
						}
						return nil, err, true
					}
					return nil, nil, false
				})
			})
		defer stopWorker()

		cleanupPod(fixture, "workload-with-blocked-report")
		result, err := cleanupPass(peer, fixture)

		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		cleanupRequireNoTerminal(fixture)
		Eventually(func() bool {
			select {
			case <-patchStarted:
				return true
			default:
				return false
			}
		}, 5*time.Second, 100*time.Millisecond).Should(BeTrue(),
			"the reservation PATCH started")

		var ended error
		Eventually(func() error {
			select {
			case ended = <-patchEnded:
				return nil
			default:
				return errors.New("the reservation PATCH has not ended yet")
			}
		}, cleanupReportOperationTimeout+5*time.Second, 100*time.Millisecond).Should(Succeed())
		Expect(ended).To(Equal(context.DeadlineExceeded),
			"the reporting operation timeout ends the reservation, not the manager stop")

		// The dropped report stores no hash and emits no Events.
		Consistently(func() int {
			return len(cleanupStoredEvents(fixture))
		}, 2*time.Second, 200*time.Millisecond).Should(BeZero(),
			"a dropped reservation emits no Events")
		Expect(envClaimLiveRequest(fixture.request).Annotations).
			NotTo(HaveKey(cleanupFindingsHashAnnotation),
				"an uncertain reservation stays unrecorded")
	})
})
