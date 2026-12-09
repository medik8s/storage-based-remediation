package main

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

var _ = Describe("BlockPerNode observation loop", func() {
	It("makes no own-Node reads or patches while the probe and Node agree", func() {
		node := createObservationNode("observation-stable")
		counted := newCountingWatchClient()
		loopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		status := func() blockpernode.ProbeStatus {
			return blockpernode.ProbeStatus{Healthy: true, Completed: 1}
		}
		go runAgentObservationLoop(loopCtx, counted, node.Name, observationProducer(),
			50*time.Millisecond, 5*time.Second, 3, status, nil, nil, logr.Discard())

		Consistently(func() int32 { return counted.gets.Load() }, 500*time.Millisecond, 25*time.Millisecond).
			Should(BeZero(), "stable probes must not issue Node GETs")
		Consistently(func() int32 { return counted.patches.Load() }, 250*time.Millisecond, 25*time.Millisecond).
			Should(BeZero(), "stable probes must not issue status PATCHes")
	})

	It("publishes a failure and then stops writing while it remains stable", func() {
		node := createObservationNode("observation-failure")
		counted := newCountingWatchClient()
		loopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		failure := atomic.Bool{}
		status := func() blockpernode.ProbeStatus {
			if failure.Load() {
				return blockpernode.ProbeStatus{Failures: 3, Submitted: 1, Reason: blockpernode.ProbeReasonStorageUnhealthy}
			}
			return blockpernode.ProbeStatus{Healthy: true, Completed: 1}
		}
		go runAgentObservationLoop(loopCtx, counted, node.Name, observationProducer(),
			50*time.Millisecond, 5*time.Second, 3, status, nil, nil, logr.Discard())

		failure.Store(true)
		Eventually(func() int32 { return counted.patches.Load() }, 5*time.Second, 50*time.Millisecond).
			Should(BeNumerically(">=", 1))
		patchesAfterFailure := counted.patches.Load()
		getsAfterFailure := counted.gets.Load()
		Consistently(func() int32 { return counted.patches.Load() }, 500*time.Millisecond, 25*time.Millisecond).
			Should(Equal(patchesAfterFailure), "a stable failure must not be repatched")
		Consistently(func() int32 { return counted.gets.Load() }, 250*time.Millisecond, 25*time.Millisecond).
			Should(Equal(getsAfterFailure), "a stable failure must not be re-read")
	})

	It("retries a failed Node update when the probe result stays the same", func() {
		node := createObservationNode("observation-retry")
		counted := newCountingWatchClient()
		counted.failPatches = 1
		loopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		status := func() blockpernode.ProbeStatus {
			return blockpernode.ProbeStatus{
				Failures: 3, Submitted: 1, Reason: blockpernode.ProbeReasonStorageUnhealthy,
			}
		}
		go runAgentObservationLoop(loopCtx, counted, node.Name, observationProducer(),
			50*time.Millisecond, 5*time.Second, 3, status, nil, nil, logr.Discard())

		Eventually(func() int32 { return counted.patches.Load() }, 3*time.Second, 25*time.Millisecond).
			Should(BeNumerically(">=", 2), "a failed patch must be retried without a probe transition")
	})

	It("bounds a stalled publication so later ticks are not blocked", func() {
		blocked := &blockingClient{}
		loopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		status := func() blockpernode.ProbeStatus {
			return blockpernode.ProbeStatus{Failures: 3, Submitted: 1}
		}
		go runAgentObservationLoop(loopCtx, blocked, "unused", observationProducer(),
			50*time.Millisecond, 80*time.Millisecond, 3, status, nil, nil, logr.Discard())

		Eventually(func() int32 { return blocked.gets.Load() }, 3*time.Second, 25*time.Millisecond).
			Should(BeNumerically(">=", 2), "a stalled API call must time out and the loop must retry")
	})
})

func createObservationNode(name string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	Expect(k8sClient.Create(ctx, node)).To(Succeed())
	DeferCleanup(func() {
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
	})
	return node
}

func observationProducer() sbdprotocol.Producer {
	return sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
}

func newCountingWatchClient() *countingWatchClient {
	watchClient, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	return &countingWatchClient{Client: watchClient}
}

type blockingClient struct {
	client.Client
	gets atomic.Int32
}

func (c *blockingClient) Get(
	ctx context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption,
) error {
	c.gets.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

type countingWatchClient struct {
	client.Client
	gets        atomic.Int32
	patches     atomic.Int32
	failPatches int
}

func (c *countingWatchClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	c.gets.Add(1)
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *countingWatchClient) Watch(
	ctx context.Context, obj client.ObjectList, opts ...client.ListOption,
) (watch.Interface, error) {
	return c.Client.(client.WithWatch).Watch(ctx, obj, opts...)
}

func (c *countingWatchClient) Status() client.SubResourceWriter {
	return &countingWatchStatus{SubResourceWriter: c.Client.Status(), parent: c}
}

type countingWatchStatus struct {
	client.SubResourceWriter
	parent *countingWatchClient
}

func (s *countingWatchStatus) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
) error {
	s.parent.patches.Add(1)
	if s.parent.failPatches > 0 {
		s.parent.failPatches--
		return apierrors.NewInternalError(fmt.Errorf("injected patch failure"))
	}
	return s.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}
