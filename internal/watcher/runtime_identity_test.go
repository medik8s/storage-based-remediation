package watcher

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type identityReader struct {
	mu    sync.Mutex
	frame sbdprotocol.PerNodeHeartbeat
	times []time.Time
}

func (r *identityReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.times = append(r.times, time.Now())
	return r.frame, nil
}

func (r *identityReader) set(producer sbdprotocol.Producer, completed uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frame = sbdprotocol.PerNodeHeartbeat{Producer: producer, Sequence: completed + 1, CompletedSequence: completed}
}

func identityFixture(t *testing.T) (*testRuntime, *countedClient, *identityReader) {
	t.Helper()
	r, base := runtimeFixture("a")
	timing := r.Assignment.Targets[0].Timing
	timing.ProbeInterval.Duration = 100 * time.Millisecond
	timing.IOTimeout.Duration = 50 * time.Millisecond
	reader := &identityReader{}
	reader.set(testProducer, 0)
	r.readers["a-uid"] = reader
	c := &countedClient{Client: base}
	r.Client = c
	return r, c, reader
}

func storeIdentityNode(t *testing.T, r *testRuntime, c client.Client, edit func(*corev1.Node)) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "a"}, node); err != nil {
		t.Fatal(err)
	}
	edit(node)
	status := node.Status.DeepCopy()
	if err := c.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	node.Status = *status
	if err := c.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	deliverIdentityNode(r, node)
	return node
}

func deliverIdentityNode(r *testRuntime, node *corev1.Node) {
	r.Nodes.mu.Lock()
	r.Nodes.nodes[node.Name] = node.DeepCopy()
	r.Nodes.mu.Unlock()
}

func startIdentityRuntime(t *testing.T, r *testRuntime) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; synctest.Wait() })
	synctest.Wait()
}

func identityPoll(r *testRuntime) {
	time.Sleep(r.Assignment.Targets[0].Timing.ProbeInterval.Duration)
	synctest.Wait()
}

func identityBaseline(t *testing.T, r *testRuntime, reader *identityReader) time.Time {
	t.Helper()
	before := len(reader.times)
	for range 30 {
		identityPoll(r)
		if len(reader.times) > before {
			return reader.times[before]
		}
	}
	t.Fatal("watcher did not accept a baseline read")
	return time.Time{}
}

func identityExpiry(t *testing.T, r *testRuntime, c *countedClient, baseline time.Time, previous int32) {
	t.Helper()
	for range 50 {
		identityPoll(r)
		if time.Since(baseline) < r.Assignment.Targets[0].Timing.Expiry() {
			if c.patches.Load() != previous {
				t.Fatal("watcher published before the full expiry interval")
			}
		} else {
			return
		}
	}
	t.Fatal("expiry interval did not end")
}

func identityStoredNode(t *testing.T, c client.Client) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "a"}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

func TestWatcherFirstPublicationWithoutOrdering(t *testing.T) {
	for _, failure := range []bool{false, true} {
		for _, agentPresent := range []bool{false, true} {
			t.Run(fmt.Sprintf("failure=%t/agent=%t", failure, agentPresent), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c, reader := identityFixture(t)
					annotation := ` {"revision":"local-failure","unhealthy":true,"sequence":45} `
					initial := storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
						if failure {
							node.Status.Conditions = nil
						}
						if agentPresent {
							node.Annotations[blockpernode.AgentObservationAnnotation] = annotation
						}
					})
					if _, present := initial.Annotations[blockpernode.StorageOrderAnnotation]; present {
						t.Fatal("fixture inserted an ordering annotation")
					}
					startIdentityRuntime(t, r)
					baseline := identityBaseline(t, r, reader)
					if c.patches.Load() != 0 {
						t.Fatal("baseline caused a PATCH")
					}
					if failure {
						identityExpiry(t, r, c, baseline, 0)
					} else {
						for sequence := uint64(1); sequence <= 3; sequence++ {
							reader.set(testProducer, sequence)
							identityPoll(r)
							if sequence < 3 && c.patches.Load() != 0 {
								t.Fatal("recovery needs three distinct advances")
							}
						}
					}
					if c.patches.Load() != 1 || c.gets.Load() != 0 {
						t.Fatalf("requests: PATCH=%d GET=%d", c.patches.Load(), c.gets.Load())
					}
					current := identityStoredNode(t, c.Client)
					order, ok := blockpernode.CurrentOrder(current)
					condition := blockpernode.Condition(current)
					if !ok || condition == nil {
						t.Fatalf("missing persisted publication: order=%+v condition=%+v", order, condition)
					}
					if failure {
						if condition.Status != corev1.ConditionTrue || condition.Reason != "HeartbeatTimeout" || order.FailureRevision == "" || order.FailureProducer != testProducer || order.FailureSequence != 1 {
							t.Fatalf("first failure: condition=%+v order=%+v", condition, order)
						}
					} else if condition.Status != corev1.ConditionFalse || order.CompletedProducer != testProducer || order.CompletedSequence != 3 {
						t.Fatalf("first recovery: condition=%+v order=%+v", condition, order)
					}
					actual, present := current.Annotations[blockpernode.AgentObservationAnnotation]
					if present != agentPresent || (present && actual != annotation) {
						t.Fatalf("agent annotation changed: present=%t value=%q", present, actual)
					}
				})
			})
		}
	}
}

func TestRunningWatcherRecordsNewProducerFailureWhileUnhealthy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, reader := identityFixture(t)
		producerB := testProducer
		producerB.Incarnation = uuid.New()
		reader.set(producerB, 0)
		annotation := ` {"revision":"failure-A","unhealthy":true,"sequence":45} `
		initial := storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeConditionType(blockpernode.StorageCondition), Status: corev1.ConditionTrue, Reason: "AgentStorageFailure", Message: "Preserve this complete condition", LastHeartbeatTime: metav1.NewTime(time.Unix(1234, 0)), LastTransitionTime: metav1.NewTime(time.Unix(1200, 0))}, {Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady"}}
			node.Annotations[blockpernode.AgentObservationAnnotation] = annotation
			node.Annotations["example.test/unrelated"] = "keep"
			node.Labels = map[string]string{"example.test/unrelated": "keep"}
			node.Spec.Unschedulable = true
			node.Spec.Taints = []corev1.Taint{{Key: "example.test/unrelated", Effect: corev1.TaintEffectNoSchedule}}
			raw, _ := json.Marshal(blockpernode.StorageOrder{FailureRevision: "revision-A", FailureProducer: testProducer, FailureSequence: 45, CompletedProducer: testProducer, CompletedSequence: 40})
			node.Annotations[blockpernode.StorageOrderAnnotation] = string(raw)
		})
		startIdentityRuntime(t, r)
		baseline := identityBaseline(t, r, reader)
		if c.patches.Load() != 0 {
			t.Fatal("new process alone caused a PATCH")
		}
		identityExpiry(t, r, c, baseline, 0)
		current := identityStoredNode(t, c.Client)
		order, ok := blockpernode.CurrentOrder(current)
		if c.patches.Load() != 1 || !ok || order.FailureProducer != producerB || order.FailureSequence != 1 || order.FailureRevision == "" || order.FailureRevision == "revision-A" {
			t.Fatalf("B1 did not replace A45: patches=%d order=%+v", c.patches.Load(), order)
		}
		if order.CompletedProducer != testProducer || order.CompletedSequence != 40 ||
			!reflect.DeepEqual(current.Spec, initial.Spec) || !reflect.DeepEqual(current.Labels, initial.Labels) ||
			blockpernode.AgentObservation(current) != annotation || current.Annotations["example.test/unrelated"] != "keep" {
			t.Fatal("same-status failure changed the agent annotation or unrelated Node data")
		}
		// The same-status report from the new producer refreshes the
		// condition reason and message, and preserves the transition and
		// heartbeat times: LastTransitionTime marks the last status change.
		condition := blockpernode.Condition(current)
		wantTransition := metav1.NewTime(time.Unix(1200, 0))
		wantHeartbeat := metav1.NewTime(time.Unix(1234, 0))
		if condition == nil || condition.Status != corev1.ConditionTrue ||
			condition.Reason != "HeartbeatTimeout" ||
			condition.Message == "Preserve this complete condition" ||
			!condition.LastTransitionTime.Equal(&wantTransition) ||
			!condition.LastHeartbeatTime.Equal(&wantHeartbeat) {
			t.Fatalf("same-status report did not refresh the reason with times preserved: %+v", condition)
		}
		deliverIdentityNode(r, current)
		before := len(reader.times)
		// The successful Node event starts the existing visibility wait before another baseline.
		for len(reader.times) == before {
			identityPoll(r)
		}
		baseline = reader.times[before]
		identityExpiry(t, r, c, baseline, 1)
		current = identityStoredNode(t, c.Client)
		repeated, _ := blockpernode.CurrentOrder(current)
		if c.patches.Load() != 1 || repeated != order {
			t.Fatalf("identical B evidence caused another failure: patches=%d order=%+v", c.patches.Load(), repeated)
		}
	})
}

func TestProducerChangeRequiresFreshAdvances(t *testing.T) {
	for _, change := range []string{"incarnation", "boot ID", "A after B"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, reader := identityFixture(t)
				reader.set(testProducer, 100)
				startIdentityRuntime(t, r)
				identityBaseline(t, r, reader)
				for _, sequence := range []uint64{101, 102} {
					reader.set(testProducer, sequence)
					identityPoll(r)
				}
				producerB := testProducer
				if change == "boot ID" {
					producerB.BootID = uuid.New()
				} else {
					producerB.Incarnation = uuid.New()
				}
				reader.set(producerB, 0)
				identityPoll(r)
				if c.patches.Load() != 0 {
					t.Fatal("the first B heartbeat retained A advances")
				}
				producer, baseline := producerB, uint64(0)
				if change == "A after B" {
					reader.set(producerB, 1)
					identityPoll(r)
					producer, baseline = testProducer, 103
					reader.set(producer, baseline)
					identityPoll(r)
					if c.patches.Load() != 0 {
						t.Fatal("returning A resumed its previous series")
					}
				}
				for advance := uint64(1); advance <= 3; advance++ {
					reader.set(producer, baseline+advance)
					identityPoll(r)
					if advance < 3 && c.patches.Load() != 0 {
						t.Fatal("producer change kept earlier advances")
					}
				}
				current := identityStoredNode(t, c.Client)
				order, _ := blockpernode.CurrentOrder(current)
				if c.patches.Load() != 1 || order.CompletedProducer != producer || order.CompletedSequence != baseline+3 {
					t.Fatalf("fresh producer did not recover: patches=%d order=%+v", c.patches.Load(), order)
				}
			})
		})
	}
}

func TestProducerChangeStartsFreshExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, reader := identityFixture(t)
		startIdentityRuntime(t, r)
		baseline := identityBaseline(t, r, reader)
		for time.Since(baseline)+2*r.Assignment.Targets[0].Timing.ProbeInterval.Duration < r.Assignment.Targets[0].Timing.Expiry() {
			identityPoll(r)
		}
		producerB := testProducer
		producerB.Incarnation = uuid.New()
		reader.set(producerB, 0)
		identityPoll(r)
		baseline = time.Now()
		identityExpiry(t, r, c, baseline, 0)
		current := identityStoredNode(t, c.Client)
		order, _ := blockpernode.CurrentOrder(current)
		if c.patches.Load() != 1 || order.FailureProducer != producerB || order.FailureSequence != 1 {
			t.Fatalf("fresh B expiry: patches=%d order=%+v", c.patches.Load(), order)
		}
	})
}

func TestSavedLimitsDoNotFilterBaselineOrAdvances(t *testing.T) {
	producerB := testProducer
	producerB.Incarnation = uuid.New()
	producerC := testProducer
	producerC.BootID = uuid.New()
	for _, tc := range []struct {
		name     string
		producer sbdprotocol.Producer
		baseline uint64
	}{{"failure producer", testProducer, 43}, {"completion producer", producerB, 37}, {"different producer", producerC, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, reader := identityFixture(t)
				annotation := ` {"revision":"failure-45","unhealthy":true,"sequence":45} `
				storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
					raw, _ := json.Marshal(blockpernode.StorageOrder{FailureRevision: "failure-45", FailureProducer: testProducer, FailureSequence: 45, CompletedProducer: producerB, CompletedSequence: 40})
					node.Annotations[blockpernode.StorageOrderAnnotation] = string(raw)
					node.Annotations[blockpernode.AgentObservationAnnotation] = annotation
				})
				reader.set(tc.producer, tc.baseline)
				startIdentityRuntime(t, r)
				identityBaseline(t, r, reader)
				for advance := uint64(1); advance <= 3; advance++ {
					reader.set(tc.producer, tc.baseline+advance)
					identityPoll(r)
					if advance < 3 && c.patches.Load() != 0 {
						t.Fatal("recovery occurred before the third advance")
					}
				}
				node := identityStoredNode(t, c.Client)
				order, _ := blockpernode.CurrentOrder(node)
				if c.patches.Load() != 1 || blockpernode.Condition(node).Status != corev1.ConditionFalse || order.CompletedProducer != tc.producer || order.CompletedSequence != tc.baseline+3 || blockpernode.AgentObservation(node) != annotation {
					t.Fatalf("saved limits filtered readings: patches=%d order=%+v", c.patches.Load(), order)
				}
			})
		})
	}
}

func TestAssignmentGenerationAllowsFreshEvidenceForSameWatcher(t *testing.T) {
	for _, replacementWatcher := range []bool{false, true} {
		t.Run(fmt.Sprint(replacementWatcher), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c, reader := identityFixture(t)
				startIdentityRuntime(t, r)
				identityBaseline(t, r, reader)
				for _, sequence := range []uint64{1, 2} {
					reader.set(testProducer, sequence)
					identityPoll(r)
				}
				storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
					assignment := blockpernode.AssignedProbe(node)
					assignment.Generation = "second"
					if replacementWatcher {
						assignment.WatcherPodUID = "another-watcher"
					}
					raw, _ := json.Marshal(assignment)
					node.Annotations[blockpernode.AssignmentAnnotation] = string(raw)
				})
				reader.set(testProducer, 3)
				for range 10 {
					identityPoll(r)
				}
				if c.patches.Load() != 0 {
					t.Fatal("generation change reused old evidence")
				}
				if replacementWatcher {
					for _, sequence := range []uint64{4, 5, 6, 7} {
						reader.set(testProducer, sequence)
						identityPoll(r)
					}
					if c.patches.Load() != 0 {
						t.Fatal("retired watcher published fresh readings")
					}
					return
				}
				identityBaseline(t, r, reader)
				for sequence := uint64(4); sequence <= 6; sequence++ {
					reader.set(testProducer, sequence)
					identityPoll(r)
					if sequence < 6 && c.patches.Load() != 0 {
						t.Fatal("generation change retained old advances")
					}
				}
				node := identityStoredNode(t, c.Client)
				order, _ := blockpernode.CurrentOrder(node)
				if c.patches.Load() != 1 || order.CompletedSequence != 6 {
					t.Fatalf("same watcher could not publish fresh evidence: patches=%d order=%+v", c.patches.Load(), order)
				}
			})
		})
	}
}

func TestLateProducerKeepsOnlyPreviouslyAcceptedTimeoutEvidence(t *testing.T) {
	for _, acceptedA := range []bool{false, true} {
		t.Run(fmt.Sprint(acceptedA), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c := timeoutRuntime(t, time.Second, 2)
				producerB := testProducer
				producerB.Incarnation = uuid.New()
				release := make(chan struct{})
				calls := 0
				r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
					calls++
					if acceptedA && calls == 1 {
						return testFrame(20), nil
					}
					if (acceptedA && calls == 2) || (!acceptedA && calls == 1) {
						time.Sleep(1100 * time.Millisecond)
						return sbdprotocol.PerNodeHeartbeat{Producer: producerB, Sequence: 1}, nil
					}
					<-release
					return sbdprotocol.PerNodeHeartbeat{Producer: producerB, Sequence: 1}, nil
				})
				runTimeoutRuntime(t, r, release)
				time.Sleep(6999 * time.Millisecond)
				synctest.Wait()
				if c.patches.Load() != 0 {
					t.Fatal("late B established failure before the retained A threshold")
				}
				time.Sleep(2 * time.Millisecond)
				synctest.Wait()
				if !acceptedA {
					if c.patches.Load() != 0 {
						t.Fatal("late B established timeout evidence without an accepted heartbeat")
					}
					return
				}
				node := identityStoredNode(t, c.Client)
				order, _ := blockpernode.CurrentOrder(node)
				if c.patches.Load() != 1 || order.FailureProducer != testProducer || order.FailureSequence != 21 || blockpernode.Condition(node).Reason != "ProbeReadTimeout" {
					t.Fatalf("late B replaced retained A timeout evidence: patches=%d order=%+v", c.patches.Load(), order)
				}
			})
		})
	}
}

func TestTimelyProducerAfterLateReadStartsFreshSeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, _ := identityFixture(t)
		timing := r.Assignment.Targets[0].Timing
		timing.ProbeInterval.Duration = 2 * time.Second
		timing.IOTimeout.Duration = time.Second
		timing.MaxConsecutiveFailures = 3
		producerB := testProducer
		producerB.Incarnation = uuid.New()
		calls := 0
		r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			calls++
			if calls == 1 {
				return testFrame(20), nil
			}
			if calls == 2 {
				time.Sleep(1100 * time.Millisecond)
			}
			completed := uint64(max(0, calls-3))
			return sbdprotocol.PerNodeHeartbeat{Producer: producerB, Sequence: completed + 1, CompletedSequence: completed}, nil
		})
		startIdentityRuntime(t, r)
		time.Sleep(10001 * time.Millisecond)
		synctest.Wait()
		if c.patches.Load() != 0 {
			t.Fatal("late B or fewer than three fresh advances caused recovery")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		node := identityStoredNode(t, c.Client)
		order, _ := blockpernode.CurrentOrder(node)
		if c.patches.Load() != 1 || order.CompletedProducer != producerB || order.CompletedSequence != 3 {
			t.Fatalf("on-time B did not start a fresh baseline: patches=%d order=%+v", c.patches.Load(), order)
		}
	})
}

func TestChangingSubmissionAndTimestampDoNotRestartExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, reader := identityFixture(t)
		startIdentityRuntime(t, r)
		baseline := identityBaseline(t, r, reader)
		var submitted uint64
		for range 50 {
			reader.mu.Lock()
			reader.frame.Sequence++
			reader.frame.Timestamp++
			submitted = reader.frame.Sequence
			reader.mu.Unlock()
			identityPoll(r)
			if time.Since(baseline) < r.Assignment.Targets[0].Timing.Expiry() {
				if c.patches.Load() != 0 {
					t.Fatal("changing fields caused early expiry")
				}
				continue
			}
			node := identityStoredNode(t, c.Client)
			order, _ := blockpernode.CurrentOrder(node)
			if c.patches.Load() != 1 || order.FailureProducer != testProducer || order.FailureSequence != submitted || blockpernode.Condition(node).Status != corev1.ConditionTrue {
				t.Fatalf("changing fields restarted expiry: patches=%d order=%+v", c.patches.Load(), order)
			}
			return
		}
		t.Fatal("watcher did not reach the expiry interval")
	})
}

func TestFailureLostResponseUsesPersistedProducerRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, _ := identityFixture(t)
		annotation := ` {"revision":"failure-A","unhealthy":true,"sequence":45} `
		storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
			raw, _ := json.Marshal(blockpernode.StorageOrder{FailureRevision: "failure-A", FailureProducer: testProducer, FailureSequence: 45, CompletedProducer: testProducer, CompletedSequence: 40})
			node.Annotations[blockpernode.StorageOrderAnnotation] = string(raw)
			node.Annotations[blockpernode.AgentObservationAnnotation] = annotation
		})
		c.lostResponse = true
		producerB := testProducer
		producerB.Incarnation = uuid.New()
		frame := sbdprotocol.PerNodeHeartbeat{Producer: producerB, Sequence: 1}
		node, epoch, _ := r.Nodes.Snapshot("a")
		if !r.transition(context.Background(), r.Assignment.Targets[0], node, epoch, corev1.ConditionTrue, "HeartbeatTimeout", time.Now(), frame) {
			t.Fatal("live read did not resolve the accepted B failure")
		}
		persisted := identityStoredNode(t, c.Client)
		order, _ := blockpernode.CurrentOrder(persisted)
		if c.patches.Load() != 1 || c.gets.Load() != 1 || order.FailureProducer != producerB || order.FailureSequence != 1 || order.FailureRevision == "" || order.FailureRevision == "failure-A" || blockpernode.AgentObservation(persisted) != annotation {
			t.Fatalf("lost failure response: PATCH=%d GET=%d order=%+v", c.patches.Load(), c.gets.Load(), order)
		}
		deliverIdentityNode(r, persisted)
		if !r.transition(context.Background(), r.Assignment.Targets[0], persisted, epoch, corev1.ConditionTrue, "HeartbeatTimeout", time.Now(), frame) {
			t.Fatal("identical persisted failure was not recognized")
		}
		repeated := identityStoredNode(t, c.Client)
		repeatedOrder, _ := blockpernode.CurrentOrder(repeated)
		if c.patches.Load() != 1 || c.gets.Load() != 1 || repeatedOrder != order {
			t.Fatal("lost response caused a duplicate failure or revision")
		}
	})
}
