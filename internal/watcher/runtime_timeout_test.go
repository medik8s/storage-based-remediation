package watcher

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

func timeoutRuntime(t *testing.T, timeout time.Duration, failures int) (*testRuntime, *countedClient) {
	t.Helper()
	r, c := runtimeFixture("a")
	timing := r.Assignment.Targets[0].Timing
	timing.ProbeInterval.Duration = 2 * time.Second
	timing.IOTimeout.Duration = timeout
	timing.MaxConsecutiveFailures = failures
	node, _, _ := r.Nodes.Snapshot("a")
	node.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := c.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	r.Nodes.nodes["a"] = node
	counted := &countedClient{Client: c}
	r.Client = counted
	return r, counted
}

func runTimeoutRuntime(t *testing.T, r *testRuntime, release chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if release != nil {
			select {
			case <-release:
			default:
				close(release)
			}
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
	})
}

func TestPendingReadFailureThreshold(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 5 * time.Second} {
		for _, failures := range []int{2, 3} {
			t.Run(fmt.Sprintf("timeout=%s/failures=%d", timeout, failures), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r, c := timeoutRuntime(t, timeout, failures)
					var failureSequence atomic.Uint64
					c.patchData = func(data []byte) {
						node := &corev1.Node{}
						if err := json.Unmarshal(data, node); err != nil {
							t.Error(err)
							return
						}
						var order blockpernode.StorageOrder
						if err := json.Unmarshal([]byte(node.Annotations[blockpernode.StorageOrderAnnotation]), &order); err != nil {
							t.Error(err)
							return
						}
						failureSequence.Store(order.FailureSequence)
					}
					release := make(chan struct{})
					var calls atomic.Int32
					r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
						if calls.Add(1) == 1 {
							return testFrame(20), nil
						}
						<-release
						return testFrame(21), nil
					})
					runTimeoutRuntime(t, r, release)
					failureAt := 4*time.Second + min(2*time.Second, timeout) + time.Duration(failures-1)*2*time.Second
					time.Sleep(failureAt - time.Millisecond)
					synctest.Wait()
					if got := c.patches.Load(); got != 0 {
						t.Fatalf("before the threshold: patch attempts=%d", got)
					}
					time.Sleep(2 * time.Millisecond)
					synctest.Wait()
					if got := c.patches.Load(); got != 1 {
						t.Fatalf("at the threshold: patch attempts=%d, want 1", got)
					}
					if got := failureSequence.Load(); got != 21 {
						t.Fatalf("failure sequence=%d, want last submitted sequence 21", got)
					}
					node := &corev1.Node{}
					if err := c.Client.Get(context.Background(), client.ObjectKey{Name: "a"}, node); err != nil {
						t.Fatal(err)
					}
					if condition := blockpernode.Condition(node); condition == nil || condition.Status != corev1.ConditionTrue || condition.Reason != "ProbeReadTimeout" {
						t.Fatalf("timeout condition=%+v", condition)
					}
					time.Sleep(10 * time.Second)
					synctest.Wait()
					if got := calls.Load(); got != 3 {
						t.Fatalf("read calls after timeout threshold = %d, want 3 (baseline, blocked read, recovery read)", got)
					}
				})
			})
		}
	}
}

func TestSeparateLateReadsCountEachDeadlineOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := timeoutRuntime(t, 5*time.Second, 3)
		var calls atomic.Int32
		r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			call := calls.Add(1)
			if call > 1 {
				time.Sleep(2100 * time.Millisecond)
			}
			return testFrame(uint64(call)), nil
		})
		runTimeoutRuntime(t, r, nil)
		time.Sleep(10200 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 0 {
			t.Fatalf("two deadlines and two late completions produced %d patches", got)
		}
		time.Sleep(3801 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 1 {
			t.Fatalf("three separate late reads produced %d patches, want 1", got)
		}
	})
}

func TestPendingReadNeedsCurrentSuccessfulBaseline(t *testing.T) {
	for _, reset := range []string{"startup", "read error", "API state change", "agent revision"} {
		t.Run(reset, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c := timeoutRuntime(t, time.Second, 2)
				release := make(chan struct{})
				var calls atomic.Int32
				r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
					call := calls.Add(1)
					if reset != "startup" && call == 1 {
						return testFrame(20), nil
					}
					if reset == "read error" && call == 2 {
						return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("read failed")
					}
					<-release
					return testFrame(21), nil
				})
				runTimeoutRuntime(t, r, release)
				time.Sleep(4500 * time.Millisecond)
				synctest.Wait()
				if reset == "API state change" {
					r.Nodes.Invalidate()
				} else if reset == "agent revision" {
					r.Nodes.mu.Lock()
					node := r.Nodes.nodes["a"].DeepCopy()
					node.Annotations[blockpernode.AgentObservationAnnotation] = `{"revision":"changed"}`
					r.Nodes.nodes["a"] = node
					r.Nodes.mu.Unlock()
				}
				time.Sleep(20 * time.Second)
				synctest.Wait()
				if got := c.patches.Load(); got != 0 {
					t.Fatalf("%s permitted %d timeout patches without a current baseline", reset, got)
				}
			})
		})
	}
}

func TestTimelyReadRestartsTimeoutCount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := timeoutRuntime(t, time.Second, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			call := calls.Add(1)
			if call == 2 {
				time.Sleep(1100 * time.Millisecond)
			}
			if call >= 4 {
				<-release
			}
			return testFrame(uint64(call)), nil
		})
		runTimeoutRuntime(t, r, release)
		time.Sleep(10999 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 0 {
			t.Fatalf("one timeout before and after a timely read produced %d patches", got)
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 1 {
			t.Fatalf("new consecutive timeout count produced %d patches, want 1", got)
		}
	})
}

func TestTimeoutRecoveryNeedsThreeFreshAdvances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := timeoutRuntime(t, time.Second, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			call := calls.Add(1)
			if call == 2 {
				<-release
			}
			return testFrame(uint64(call)), nil
		})
		runTimeoutRuntime(t, r, release)
		time.Sleep(7100 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 1 {
			t.Fatalf("timeout patches=%d, want 1", got)
		}
		node := &corev1.Node{}
		if err := c.Get(context.Background(), client.ObjectKey{Name: "a"}, node); err != nil {
			t.Fatal(err)
		}
		r.Nodes.mu.Lock()
		r.Nodes.nodes["a"] = node
		r.Nodes.mu.Unlock()
		close(release)
		time.Sleep(8899 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 1 {
			t.Fatalf("before three fresh advances: patches=%d, want 1", got)
		}
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if got := c.patches.Load(); got != 2 {
			t.Fatalf("after three fresh advances: patches=%d, want 2", got)
		}
	})
}
