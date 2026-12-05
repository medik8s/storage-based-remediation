package watcher

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type trackedProbeDevice struct {
	testProbeReader
	closes atomic.Int32
}

func (d *trackedProbeDevice) Close() error {
	d.closes.Add(1)
	return nil
}

func TestOpenFailureOnlyAffectsItsTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runtimeFixture("a", "b")
		for _, target := range r.Assignment.Targets {
			*target.Timing = defaultTiming()
		}
		readerA, readerB := &testReader{}, &testReader{}
		deviceA, deviceB := &trackedProbeDevice{testProbeReader: readerA}, &trackedProbeDevice{testProbeReader: readerB}
		var opensA, opensB atomic.Int32
		var allowA atomic.Bool
		r.openDevice = func(path string) (probeDevice, error) {
			switch path {
			case blockpernode.DevicePath(0):
				opensA.Add(1)
				if !allowA.Load() {
					return nil, fmt.Errorf("probe unavailable")
				}
				return deviceA, nil
			case blockpernode.DevicePath(1):
				opensB.Add(1)
				return deviceB, nil
			default:
				return nil, fmt.Errorf("unexpected probe path %s", path)
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		checkCondition := func(name string, want corev1.ConditionStatus) {
			t.Helper()
			node := &corev1.Node{}
			if err := c.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
				t.Fatal(err)
			}
			if got := blockpernode.Condition(node); got == nil || got.Status != want {
				t.Fatalf("target %s condition=%+v, want %s", name, got, want)
			}
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		checkCondition("b", corev1.ConditionTrue)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		checkCondition("b", corev1.ConditionFalse)
		checkCondition("a", corev1.ConditionTrue)
		if opensA.Load() < 1 || readerA.calls.Load() != 0 || opensB.Load() < 1 {
			t.Fatalf("open attempts A=%d B=%d, reads A=%d", opensA.Load(), opensB.Load(), readerA.calls.Load())
		}
		allowA.Store(true)
		time.Sleep(15 * time.Second)
		synctest.Wait()
		checkCondition("a", corev1.ConditionTrue)
		if readerA.calls.Load() < 3 || opensA.Load() < 4 {
			t.Fatalf("reopened target reads=%d opens=%d", readerA.calls.Load(), opensA.Load())
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		checkCondition("a", corev1.ConditionFalse)
		cancel()
		<-done
		if deviceA.closes.Load() == 0 || deviceB.closes.Load() == 0 {
			t.Fatalf("device close calls A=%d B=%d", deviceA.closes.Load(), deviceB.closes.Load())
		}
	})
}

func TestBlockedOpenIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := runtimeFixture("a")
		*r.Assignment.Targets[0].Timing = defaultTiming()
		reader := &testReader{}
		device := &trackedProbeDevice{testProbeReader: reader}
		allowOpen := make(chan struct{})
		var opens atomic.Int32
		r.openDevice = func(string) (probeDevice, error) {
			opens.Add(1)
			<-allowOpen
			return device, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() {
			cancel()
			close(allowOpen)
			<-done
			synctest.Wait()
			if got := opens.Load(); got > maxInFlightReads {
				t.Errorf("blocked open attempts=%d, want at most %d", got, maxInFlightReads)
			}
			if device.closes.Load() > maxInFlightReads || reader.calls.Load() > maxInFlightReads {
				t.Errorf("after the canceled open: close calls=%d reads=%d", device.closes.Load(), reader.calls.Load())
			}
		})
		time.Sleep(25 * time.Second)
		synctest.Wait()
		if opens.Load() > maxInFlightReads || opens.Load() < 1 {
			t.Fatalf("blocked device open calls=%d", opens.Load())
		}
		cancel()
		<-done
	})
}

func TestDeadlineAndPollCheckQueuedRead(t *testing.T) {
	ctx := context.Background()
	started := time.Unix(0, 0)
	expired := started.Add(time.Second)
	for _, event := range []readEvent{readPoll, readDeadline} {
		for range 64 {
			clock := make(chan time.Time, 1)
			clock <- expired
			results := make(chan readResult, 1)
			results <- readResult{completed: started.Add(990 * time.Millisecond)}
			var poll, deadline <-chan time.Time
			if event == readPoll {
				poll = clock
			} else {
				deadline = clock
			}
			got, sample := waitReadEvent(ctx, poll, deadline, results)
			if (got != event && got != readCompleted) || sample == nil || !sample.completed.Equal(started.Add(990*time.Millisecond)) {
				t.Fatalf("event=%d sample=%+v, want the queued read", got, sample)
			}
		}
	}
}

func TestReadMustCompleteByOriginalDeadline(t *testing.T) {
	for _, completion := range []time.Duration{990 * time.Millisecond, 1010 * time.Millisecond} {
		t.Run(completion.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c := runtimeFixture("a")
				timing := r.Assignment.Targets[0].Timing
				timing.ProbeInterval.Duration, timing.IOTimeout.Duration = 2*time.Second, time.Second
				var sequence uint64
				r.readers["a-uid"] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
					sequence++
					if sequence == 2 {
						time.Sleep(completion)
					}
					return testFrame(sequence), nil
				})
				counted := &countedClient{Client: c}
				r.Client = counted
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second+time.Millisecond)
				defer cancel()
				r.Run(ctx)
				want := int32(0)
				if completion < time.Second {
					want = 1
				}
				if got := counted.patches.Load(); got != want {
					t.Fatalf("completed at %s: attempts=%d, want %d", completion, got, want)
				}
			})
		})
	}
}

type blockingFirstReader struct {
	calls    atomic.Int32
	first    chan struct{}
	released chan struct{}
	once     sync.Once
}

func (r *blockingFirstReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	call := r.calls.Add(1)
	if call == 2 {
		<-r.first
		r.once.Do(func() { close(r.released) })
	}
	return testFrame(uint64(call)), nil
}

func TestBlockedReadGetsAFreshAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := runtimeFixture("a")
		r.Assignment.Targets[0].Timing.ProbeInterval.Duration = 20 * time.Millisecond
		r.Assignment.Targets[0].Timing.IOTimeout.Duration = 10 * time.Millisecond
		reader := &blockingFirstReader{first: make(chan struct{}), released: make(chan struct{})}
		r.readers["a-uid"] = reader
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() {
			cancel()
			close(reader.first)
			<-done
			synctest.Wait()
			select {
			case <-reader.released:
			default:
				t.Error("blocked read was not released")
			}
		})
		deadline := time.Now().Add(3 * time.Second)
		for reader.calls.Load() < 3 {
			if time.Now().After(deadline) {
				t.Fatalf("blocked read did not get a fresh attempt: calls=%d", reader.calls.Load())
			}
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()
		}
	})
}
