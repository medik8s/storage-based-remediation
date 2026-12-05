package watcher

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

var testProducer = sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}

func testFrame(sequence uint64) sbdprotocol.PerNodeHeartbeat {
	return sbdprotocol.PerNodeHeartbeat{Producer: testProducer, Sequence: sequence + 1, CompletedSequence: sequence}
}

type testReader struct {
	calls    atomic.Int32
	block    chan struct{}
	released chan struct{}
}

func (r *testReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	n := r.calls.Add(1)
	if r.block != nil {
		<-r.block
		close(r.released)
	}
	return testFrame(uint64(n)), nil
}

type testDevice struct {
	testProbeReader
}

func (testDevice) Close() error { return nil }

type testProbeReader interface {
	Read() (sbdprotocol.PerNodeHeartbeat, error)
}

type testReadFunc func() (sbdprotocol.PerNodeHeartbeat, error)

func (f testReadFunc) Read() (sbdprotocol.PerNodeHeartbeat, error) { return f() }

type testRuntime struct {
	*Runtime
	readers map[types.UID]testProbeReader
}

func runtimeFixture(names ...string) (*testRuntime, client.Client) {
	w := blockpernode.WatcherTargets{Version: 1, ConfigUID: "config-uid", Group: "group"}
	state := NewNodeState()
	state.available = true
	state.epoch = 1
	var objects []client.Object
	for index, name := range names {
		target := blockpernode.WatcherTarget{Name: name, UID: types.UID(name + "-uid"), OwnershipGeneration: "generation", Timing: &blockpernode.ProbeTiming{ProbeInterval: metav1.Duration{Duration: 10 * time.Millisecond}, IOTimeout: metav1.Duration{Duration: 5 * time.Millisecond}, MaxConsecutiveFailures: 2}, Probe: &blockpernode.ProbeMapping{AgentPodUID: "pod", ClaimUID: "claim", DevicePath: blockpernode.DevicePath(index)}}
		owner := blockpernode.ConfigurationOwner{Version: 1, NodeUID: target.UID, ConfigUID: w.ConfigUID, OwnershipGeneration: target.OwnershipGeneration, Phase: blockpernode.Active}
		value, _ := json.Marshal(owner)
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: target.UID, ResourceVersion: "1", Annotations: map[string]string{blockpernode.OwnerAnnotation: string(value), blockpernode.GroupAnnotation: w.Group}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeConditionType(blockpernode.StorageCondition), Status: corev1.ConditionTrue}}}}
		assignment := blockpernode.HeartbeatAssignment{NodeUID: node.UID, ConfigUID: w.ConfigUID, AgentPodUID: "pod", ClaimUID: "claim", WatcherPodUID: "watcher", Generation: "first"}
		raw, _ := json.Marshal(assignment)
		node.Annotations[blockpernode.AssignmentAnnotation] = string(raw)
		raw, _ = json.Marshal(blockpernode.StorageOrder{Writer: blockpernode.ProbeWriter{NodeUID: node.UID, ConfigUID: w.ConfigUID, AgentPodUID: "pod", ClaimUID: "claim", Producer: testProducer}, FailureRevision: "startup"})
		node.Annotations[blockpernode.StorageOrderAnnotation] = string(raw)
		state.nodes[name] = node
		objects = append(objects, node)
		w.Targets = append(w.Targets, target)
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1.Node{}).WithObjects(objects...).Build()
	r := &testRuntime{
		Runtime: &Runtime{PodUID: "watcher", Assignment: w, Nodes: state, Client: c, Log: logr.Discard()},
		readers: map[types.UID]testProbeReader{},
	}
	r.openDevice = func(path string) (probeDevice, error) {
		for _, target := range w.Targets {
			if target.Probe.DevicePath == path && r.readers[target.UID] != nil {
				return testDevice{r.readers[target.UID]}, nil
			}
		}
		return nil, fmt.Errorf("no test reader for %s", path)
	}
	return r, c
}

type countedClient struct {
	client.Client
	gets         atomic.Int32
	patches      atomic.Int32
	lostResponse bool
	changed      chan string
	beforePatch  func(string)
	patchData    func([]byte)
}

func (c *countedClient) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	c.gets.Add(1)
	return c.Client.Get(ctx, key, object, options...)
}
func (c *countedClient) Status() client.SubResourceWriter {
	return &countedStatus{SubResourceWriter: c.Client.Status(), owner: c}
}

type countedStatus struct {
	client.SubResourceWriter
	owner *countedClient
}

func (c *countedStatus) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
	c.owner.patches.Add(1)
	if c.owner.patchData != nil {
		data, err := patch.Data(object)
		if err != nil {
			return err
		}
		c.owner.patchData(data)
	}
	if c.owner.beforePatch != nil {
		c.owner.beforePatch(object.GetName())
	}
	err := c.SubResourceWriter.Patch(ctx, object, patch, options...)
	if err == nil && c.owner.changed != nil {
		select {
		case c.owner.changed <- object.GetName():
		default:
		}
	}
	if err == nil && c.owner.lostResponse {
		return fmt.Errorf("lost successful response")
	}
	return err
}

func TestBlockedReaderDoesNotPreventOtherTargetTransition(t *testing.T) {
	for _, name := range []string{"early exit", "other target recovers"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c := runtimeFixture("a", "b")
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				blocked := &testReader{block: make(chan struct{}), released: make(chan struct{})}
				t.Cleanup(func() {
					cancel()
					close(blocked.block)
					<-done
					synctest.Wait()
					select {
					case <-blocked.released:
					default:
						t.Error("cleanup did not release the blocked reader")
					}
					if blocked.calls.Load() != 1 {
						t.Errorf("blocked reader calls=%d", blocked.calls.Load())
					}
				})
				r.readers["a-uid"], r.readers["b-uid"] = blocked, &testReader{}
				go func() { r.Run(ctx); close(done) }()
				time.Sleep(storageVisibilityAllowance + 20*time.Millisecond)
				synctest.Wait()
				if blocked.calls.Load() != 1 {
					t.Fatal("first read did not block")
				}
				if name == "early exit" {
					return
				}
				time.Sleep(50 * time.Millisecond)
				synctest.Wait()
				current := &corev1.Node{}
				if err := c.Get(ctx, client.ObjectKey{Name: "b"}, current); err != nil {
					t.Fatal(err)
				}
				if condition := blockpernode.Condition(current); condition == nil || condition.Status != corev1.ConditionFalse || condition.Reason != "Recovered" {
					t.Fatalf("no independent transition: %+v", condition)
				}
			})
		})
	}
}

type lateCompletionReader struct {
	calls    atomic.Int32
	sequence atomic.Uint64
	started  chan struct{}
	release  chan struct{}
}

func (r *lateCompletionReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	switch r.calls.Add(1) {
	case 1:
		return testFrame(1), nil
	case 2:
		close(r.started)
		<-r.release
		return testFrame(2), nil
	default:
		return testFrame(r.sequence.Load()), nil
	}
}

func TestLateReadCannotContributeRecoveryWhileOtherTargetContinues(t *testing.T) {
	r, c := runtimeFixture("a", "b")
	for index := range r.Assignment.Targets {
		r.Assignment.Targets[index].Timing.ProbeInterval.Duration = 50 * time.Millisecond
		r.Assignment.Targets[index].Timing.IOTimeout.Duration = 40 * time.Millisecond
		r.Assignment.Targets[index].Timing.MaxConsecutiveFailures = 10
	}
	late := &lateCompletionReader{started: make(chan struct{}), release: make(chan struct{})}
	late.sequence.Store(3)
	defer func() {
		select {
		case <-late.release:
		default:
			close(late.release)
		}
	}()
	independent := &testReader{}
	r.readers["a-uid"], r.readers["b-uid"] = late, independent
	counted := &countedClient{Client: c, changed: make(chan string, 8)}
	r.Client = counted
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	select {
	case <-late.started:
	case <-ctx.Done():
		t.Fatal("second read did not block")
	}
	before := independent.calls.Load()
	for independent.calls.Load() < before+3 {
		select {
		case <-ctx.Done():
			t.Fatal("independent target stopped while read was blocked")
		case <-time.After(time.Millisecond):
		}
	}
	if late.calls.Load() != 2 {
		t.Fatalf("blocked device accumulated calls=%d", late.calls.Load())
	}
	select {
	case name := <-counted.changed:
		if name != "b" {
			t.Fatalf("blocked target published %s", name)
		}
	case <-ctx.Done():
		t.Fatal("independent target did not recover")
	}
	other := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: "b"}, other); err != nil {
		t.Fatal(err)
	}
	r.Nodes.mu.Lock()
	r.Nodes.nodes["b"] = other.DeepCopy()
	r.Nodes.mu.Unlock()
	close(late.release)
	observe := func(sequence uint64) {
		t.Helper()
		before := late.calls.Load()
		late.sequence.Store(sequence)
		for late.calls.Load() < before+3 {
			select {
			case <-ctx.Done():
				t.Fatal("late device did not resume timely reads")
			case <-time.After(time.Millisecond):
			}
		}
	}
	observe(3)
	observe(4)
	observe(5)
	target := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, target); err != nil {
		t.Fatal(err)
	}
	if condition := blockpernode.Condition(target); condition == nil || condition.Status != corev1.ConditionTrue {
		t.Fatalf("late completion contributed recovery: %+v", condition)
	}
	continued := independent.calls.Load()
	observe(6)
	// The independent reader also waits for storage visibility after its own status update.
	for independent.calls.Load() <= continued {
		select {
		case <-ctx.Done():
			t.Fatal("independent target stopped after the late read completed")
		case <-time.After(time.Millisecond):
		}
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, target); err != nil {
		t.Fatal(err)
	}
	if condition := blockpernode.Condition(target); condition == nil || condition.Status != corev1.ConditionFalse || condition.Reason != "Recovered" {
		t.Fatalf("three timely advances did not recover: %+v", condition)
	}
	cancel()
	<-done
}

func TestExpiryIsEqualForEveryNodeReadyState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		states := []corev1.ConditionStatus{corev1.ConditionTrue, corev1.ConditionFalse, corev1.ConditionUnknown, ""}
		names := []string{"ready", "not-ready", "unknown", "missing"}
		r, c := runtimeFixture(names...)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		baselines := make([]time.Time, len(names))
		for index, name := range names {
			node, _, _ := r.Nodes.Snapshot(name)
			node.Status.Conditions[0].Status = corev1.ConditionFalse
			if states[index] != "" {
				node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeReady, Status: states[index]})
			}
			if err := c.Status().Update(ctx, node); err != nil {
				t.Fatalf("set Ready=%s: %v", states[index], err)
			}
			r.Nodes.nodes[name] = node.DeepCopy()
			missed := index
			r.readers[node.UID] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
				if missed > 0 {
					missed--
					return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("probe not yet readable")
				}
				if baselines[index].IsZero() {
					baselines[index] = time.Now()
				}
				return testFrame(1), nil
			})
			*r.Assignment.Targets[index].Timing = defaultTiming()
		}
		var patchTimes sync.Mutex
		first := map[string]time.Time{}
		r.Client = &countedClient{Client: c, beforePatch: func(name string) {
			patchTimes.Lock()
			if first[name].IsZero() {
				first[name] = time.Now()
			}
			patchTimes.Unlock()
		}}
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		time.Sleep(105*time.Second + time.Millisecond)
		cancel()
		<-done
		synctest.Wait()

		for index, name := range names {
			if baseline, qualified := baselines[index], first[name]; baseline.IsZero() || qualified.Sub(baseline) != 85*time.Second {
				t.Fatalf("Ready=%s: baseline=%s patch=%s, want 85s from baseline", states[index], baseline, qualified)
			}
			node := &corev1.Node{}
			if err := c.Get(context.Background(), client.ObjectKey{Name: name}, node); err != nil {
				t.Fatal(err)
			}
			if condition := blockpernode.Condition(node); condition == nil || condition.Status != corev1.ConditionTrue || condition.Reason != "HeartbeatTimeout" {
				t.Fatalf("Ready=%s changed expiry: %+v", states[index], condition)
			}
			var ready corev1.ConditionStatus
			for _, condition := range node.Status.Conditions {
				if condition.Type == corev1.NodeReady {
					ready = condition.Status
				}
			}
			if ready != states[index] {
				t.Fatalf("storage transition changed Ready: expected=%s actual=%s", states[index], ready)
			}
		}
	})
}

func TestOrdinaryPollsMakeNoAPIRequests(t *testing.T) {
	for _, verbosity := range []int{0, 1} {
		t.Run(fmt.Sprint(verbosity), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, c := runtimeFixture("a")
				node, _, _ := r.Nodes.Snapshot("a")
				node.Status.Conditions[0].Status = corev1.ConditionFalse
				r.Nodes.nodes["a"] = node
				reader := &testReader{}
				r.readers["a-uid"] = reader
				counted := &countedClient{Client: c}
				r.Client = counted
				var logs []string
				r.Log = funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{Verbosity: verbosity})
				ctx, cancel := context.WithTimeout(context.Background(), 1201*time.Millisecond)
				defer cancel()
				r.Run(ctx)
				if reader.calls.Load() < 3 || counted.gets.Load() != 0 || counted.patches.Load() != 0 {
					t.Fatalf("poll calls reads=%d gets=%d patches=%d", reader.calls.Load(), counted.gets.Load(), counted.patches.Load())
				}
				accepted := int32(0)
				for _, line := range logs {
					var entry struct {
						Target            string
						Reason            string
						Classification    string
						Sequence          uint64
						CompletedSequence uint64
					}
					if err := json.Unmarshal([]byte(line), &entry); err != nil {
						t.Fatal(err)
					}
					if entry.Reason != "Baseline" && entry.Reason != "CompletedProgress" {
						t.Fatalf("unexpected log for a stable condition: %s", line)
					}
					if entry.Target != "a" || entry.Classification == "" || entry.CompletedSequence == 0 ||
						entry.CompletedSequence > uint64(reader.calls.Load()) || entry.Sequence != entry.CompletedSequence+1 {
						t.Fatalf("log does not match the observed probe sample: %s", line)
					}
					accepted++
				}
				if want := int32(verbosity) * reader.calls.Load(); accepted != want {
					t.Fatalf("verbosity %d recorded %d routine reads, want %d", verbosity, accepted, want)
				}
			})
		})
	}
}

func TestTransitionUsesOriginalAgeAndResolvesLostResponse(t *testing.T) {
	r, c := runtimeFixture("a")
	target := r.Assignment.Targets[0]
	node, epoch, _ := r.Nodes.Snapshot("a")
	counted := &countedClient{Client: c, lostResponse: true}
	r.Client = counted
	r.transition(context.Background(), target, node, epoch, corev1.ConditionFalse, "Recovered", time.Now().Add(-time.Second), testFrame(100))
	if counted.patches.Load() != 0 {
		t.Fatal("stale evidence caused request")
	}
	r.transition(context.Background(), target, node, epoch, corev1.ConditionFalse, "Recovered", time.Now(), testFrame(100))
	if counted.patches.Load() != 1 || counted.gets.Load() != 1 {
		t.Fatalf("lost response caused duplicate request: patches=%d gets=%d", counted.patches.Load(), counted.gets.Load())
	}
	r.Nodes.Invalidate()
	r.transition(context.Background(), target, node, epoch, corev1.ConditionFalse, "Recovered", time.Now(), testFrame(100))
	if counted.patches.Load() != 1 {
		t.Fatal("unavailable state caused patch")
	}
}

type controlledReader struct {
	sequence atomic.Uint64
	calls    atomic.Int32
}

func (r *controlledReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	sequence := r.sequence.Load()
	r.calls.Add(1)
	return testFrame(sequence), nil
}

func TestAPIRecoveryRequiresRelistAndThreeFreshAdvances(t *testing.T) {
	r, c := runtimeFixture("a")
	node, _, _ := r.Nodes.Snapshot("a")
	r.Nodes = NewNodeState()
	r.Assignment.Targets[0].Timing.ProbeInterval.Duration = 30 * time.Millisecond
	r.Assignment.Targets[0].Timing.IOTimeout.Duration = 20 * time.Millisecond
	reader := &controlledReader{}
	reader.sequence.Store(1)
	r.readers["a-uid"] = reader
	counted := &countedClient{Client: c, changed: make(chan string, 1)}
	r.Client = counted
	var outage atomic.Bool
	var failedLists, lists, watches atomic.Int32
	endFirstWatch := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if request.URL.Query().Get("watch") != "true" {
			if outage.Load() {
				failedLists.Add(1)
				http.Error(w, "API unavailable", http.StatusServiceUnavailable)
				return
			}
			lists.Add(1)
			_ = json.NewEncoder(w).Encode(&corev1.NodeList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"}, ListMeta: metav1.ListMeta{ResourceVersion: "1"}, Items: []corev1.Node{*node}})
			return
		}
		watchNumber := watches.Add(1)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if watchNumber == 1 {
			select {
			case <-endFirstWatch:
			case <-request.Context().Done():
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "ERROR", "object": metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: http.StatusGone}})
			return
		}
		<-request.Context().Done()
	}))
	defer server.Close()
	apiClient, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synchronized := make(chan struct{})
	go func() { r.Nodes.Synchronize(ctx, apiClient); close(synchronized) }()
	wait := func(description string, check func() bool) {
		t.Helper()
		limit := time.NewTimer(4 * time.Second)
		defer limit.Stop()
		for !check() {
			select {
			case <-limit.C:
				t.Fatal(description)
			case <-time.After(time.Millisecond):
			}
		}
	}
	wait("initial Node list did not synchronize", func() bool { _, _, available := r.Nodes.Snapshot("a"); return available })
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	observe := func(sequence uint64) {
		t.Helper()
		before := reader.calls.Load()
		reader.sequence.Store(sequence)
		wait("reader did not consume the selected sequence", func() bool { return reader.calls.Load() >= before+3 })
	}
	observe(1)
	observe(2)
	observe(3)
	if counted.patches.Load() != 0 {
		t.Fatal("two advances caused recovery")
	}
	outage.Store(true)
	close(endFirstWatch)
	wait("watch failure did not remove synchronized authority", func() bool { _, _, available := r.Nodes.Snapshot("a"); return !available })
	reader.sequence.Store(100)
	wait("outage did not prevent a replacement list", func() bool { return failedLists.Load() > 0 })
	if counted.patches.Load() != 0 {
		t.Fatal("unavailable API state retained recovery evidence")
	}
	outage.Store(false)
	wait("API recovery did not establish a new list and watch", func() bool {
		_, _, available := r.Nodes.Snapshot("a")
		return available && lists.Load() == 2 && watches.Load() == 2
	})
	observe(100)
	observe(101)
	observe(102)
	if counted.patches.Load() != 0 {
		t.Fatal("recovery retained advances from before the outage")
	}
	observe(103)
	select {
	case <-counted.changed:
	case <-time.After(time.Second):
		t.Fatal("three fresh advances did not recover the target")
	}
	if counted.gets.Load() != 0 || counted.patches.Load() != 1 {
		t.Fatalf("unexpected transition requests: gets=%d patches=%d", counted.gets.Load(), counted.patches.Load())
	}
	cancel()
	<-done
	<-synchronized
}

func TestLocalRecoveryBeforeThirdAdvanceResetsWatcherEvidence(t *testing.T) {
	r, c := runtimeFixture("a")
	r.Assignment.Targets[0].Timing.ProbeInterval.Duration = 30 * time.Millisecond
	r.Assignment.Targets[0].Timing.IOTimeout.Duration = 20 * time.Millisecond
	reader := &controlledReader{}
	reader.sequence.Store(1)
	r.readers["a-uid"] = reader
	counted := &countedClient{Client: c}
	r.Client = counted
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	waitReads := func() {
		t.Helper()
		before := reader.calls.Load()
		limit := time.NewTimer(3 * time.Second)
		defer limit.Stop()
		for reader.calls.Load() < before+3 {
			select {
			case <-limit.C:
				t.Fatal("reader did not continue")
			case <-time.After(time.Millisecond):
			}
		}
	}
	waitReads()
	reader.sequence.Store(2)
	waitReads()
	if counted.patches.Load() != 0 {
		t.Fatal("one watcher advance caused recovery")
	}
	local := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, local); err != nil {
		t.Fatal(err)
	}
	if err := blockpernode.PatchAgentObservation(ctx, c, local, blockpernode.AgentStorageObservation{Revision: "local-success", Sequence: 2}, 2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, local); err != nil {
		t.Fatal(err)
	}
	r.Nodes.mu.Lock()
	r.Nodes.nodes["a"] = local.DeepCopy()
	r.Nodes.mu.Unlock()
	reader.sequence.Store(3)
	waitReads()
	reader.sequence.Store(4)
	waitReads()
	if counted.patches.Load() != 0 {
		t.Fatal("watcher wrote after independent local recovery")
	}
	if err := blockpernode.PatchAgentObservation(ctx, c, local, blockpernode.AgentStorageObservation{Revision: "local-failure", Unhealthy: true, Sequence: 4}, 4, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, local); err != nil {
		t.Fatal(err)
	}
	r.Nodes.mu.Lock()
	r.Nodes.nodes["a"] = local.DeepCopy()
	r.Nodes.mu.Unlock()
	waitReads()
	reader.sequence.Store(5)
	waitReads()
	reader.sequence.Store(6)
	waitReads()
	if counted.patches.Load() != 0 {
		t.Fatal("watcher retained advances across local transitions")
	}
	reader.sequence.Store(7)
	waitReads()
	if counted.patches.Load() != 1 {
		t.Fatal("three new advances did not recover the new local failure")
	}
	cancel()
	<-done
}

type visibilityReader struct {
	starts  chan time.Time
	release chan struct{}
	calls   atomic.Int32
}

func (r *visibilityReader) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	call := r.calls.Add(1)
	select {
	case r.starts <- time.Now():
	default:
	}
	if call == 1 {
		<-r.release
	}
	return testFrame(41), nil
}

func TestWatcherWaitsForStorageVisibilityAfterEachAgentRevision(t *testing.T) {
	r, c := runtimeFixture("a")
	reader := &visibilityReader{starts: make(chan time.Time, 64), release: make(chan struct{})}
	defer func() {
		select {
		case <-reader.release:
		default:
			close(reader.release)
		}
	}()
	r.readers["a-uid"] = reader
	counted := &countedClient{Client: c}
	r.Client = counted
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan struct{})
	initial := time.Now()
	go func() { r.Run(ctx); close(done) }()
	waitFirstRead := func(installed time.Time) {
		t.Helper()
		for {
			select {
			case started := <-reader.starts:
				if !started.After(installed) {
					continue
				}
				if started.Sub(installed) <= time.Second {
					t.Fatalf("baseline read started %s after the Node snapshot, expected more than one second", started.Sub(installed))
				}
				return
			case <-ctx.Done():
				t.Fatal("watcher did not read after the visibility interval")
			}
		}
	}
	waitFirstRead(initial)
	r.Nodes.mu.Lock()
	replacement := time.Now()
	r.Nodes.nodes["a"].Annotations[blockpernode.AgentObservationAnnotation] = `{"revision":"failure-42","unhealthy":true,"sequence":42}`
	r.Nodes.mu.Unlock()
	close(reader.release)
	waitFirstRead(replacement)
	before := reader.calls.Load()
	for reader.calls.Load() < before+3 {
		select {
		case <-ctx.Done():
			t.Fatal("watcher did not continue reading")
		case <-time.After(time.Millisecond):
		}
	}
	if counted.patches.Load() != 0 || counted.gets.Load() != 0 {
		t.Fatal("a delayed completion or repeated frame caused a health request")
	}
	cancel()
	<-done
}

func TestSameStatusAgentFailureDiscardsWatcherRecoveryEvidence(t *testing.T) {
	r, c := runtimeFixture("a")
	r.Assignment.Targets[0].Timing.ProbeInterval.Duration = 30 * time.Millisecond
	r.Assignment.Targets[0].Timing.IOTimeout.Duration = 20 * time.Millisecond
	node, _, _ := r.Nodes.Snapshot("a")
	if err := publishTestAgentObservation(c, node, blockpernode.AgentStorageObservation{Revision: "failure-42", Unhealthy: true, Sequence: 42}); err != nil {
		t.Fatal(err)
	}
	r.Nodes.nodes["a"] = node.DeepCopy()
	firstAnnotation := blockpernode.AgentObservation(node)
	if firstAnnotation == "" {
		t.Fatal("test fixture omitted the first agent record")
	}
	reader := &controlledReader{}
	reader.sequence.Store(41)
	r.readers["a-uid"] = reader
	counted := &countedClient{Client: c}
	r.Client = counted
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	observe := func(sequence uint64) {
		t.Helper()
		before := reader.calls.Load()
		reader.sequence.Store(sequence)
		for reader.calls.Load() < before+3 {
			select {
			case <-ctx.Done():
				t.Fatal("watcher did not read the selected sequence")
			case <-time.After(time.Millisecond):
			}
		}
	}
	observe(41)
	observe(42)
	observe(43)
	if counted.patches.Load() != 0 {
		t.Fatal("two advances recovered the published failure")
	}
	transition := blockpernode.Condition(node).LastTransitionTime
	if err := publishTestAgentObservation(c, node, blockpernode.AgentStorageObservation{Revision: "failure-45", Unhealthy: true, Sequence: 45}); err != nil {
		t.Fatal(err)
	}
	if !blockpernode.Condition(node).LastTransitionTime.Equal(&transition) {
		t.Fatal("same-status local report changed the transition time")
	}
	r.Nodes.mu.Lock()
	r.Nodes.nodes["a"] = node.DeepCopy()
	r.Nodes.mu.Unlock()
	annotation := blockpernode.AgentObservation(node)
	if annotation == "" || annotation == firstAnnotation {
		t.Fatal("test fixture did not publish a distinct second failure revision")
	}
	observe(43)
	observe(44)
	observe(45)
	if counted.patches.Load() != 0 {
		t.Fatal("watcher kept recovery evidence across a same-status revision")
	}
	observe(46)
	if counted.patches.Load() != 1 || counted.gets.Load() != 0 {
		t.Fatalf("fresh recovery requests: GET=%d PATCH=%d", counted.gets.Load(), counted.patches.Load())
	}
	current := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, current); err != nil {
		t.Fatal(err)
	}
	if blockpernode.AgentObservation(current) != annotation || blockpernode.Condition(current).Status != corev1.ConditionFalse {
		t.Fatal("watcher recovery changed the agent report")
	}
	cancel()
	<-done
}

type conflictClient struct {
	*countedClient
	beforePatch func()
}

func (c *conflictClient) Status() client.SubResourceWriter {
	return &conflictStatus{SubResourceWriter: c.countedClient.Status(), owner: c}
}

type conflictStatus struct {
	client.SubResourceWriter
	owner *conflictClient
}

func (c *conflictStatus) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
	if c.owner.beforePatch != nil {
		before := c.owner.beforePatch
		c.owner.beforePatch = nil
		before()
	}
	return c.SubResourceWriter.Patch(ctx, object, patch, options...)
}

func TestWatcherRetryChecksAgentRevisionAndPreservesSampleDeadline(t *testing.T) {
	for _, newFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(newFailure), func(t *testing.T) {
			r, c := runtimeFixture("a")
			r.Assignment.Targets[0].Timing.ProbeInterval.Duration = 500 * time.Millisecond
			r.Assignment.Targets[0].Timing.IOTimeout.Duration = 400 * time.Millisecond
			node, epoch, _ := r.Nodes.Snapshot("a")
			counted := &countedClient{Client: c}
			r.Client = &conflictClient{countedClient: counted, beforePatch: func() {
				live := &corev1.Node{}
				if err := c.Get(context.Background(), client.ObjectKey{Name: "a"}, live); err != nil {
					t.Fatal(err)
				}
				if newFailure {
					if err := publishTestAgentObservation(c, live, blockpernode.AgentStorageObservation{Revision: "new-failure", Unhealthy: true, Sequence: 45}); err != nil {
						t.Fatal(err)
					}
				} else {
					live.Labels = map[string]string{"example.test/unrelated": "value"}
					if err := c.Update(context.Background(), live); err != nil {
						t.Fatal(err)
					}
				}
			}}
			r.transition(context.Background(), r.Assignment.Targets[0], node, epoch, corev1.ConditionFalse, "Recovered", time.Now(), testFrame(100))
			wantPatches, wantStatus := int32(2), corev1.ConditionFalse
			if newFailure {
				wantPatches, wantStatus = 1, corev1.ConditionTrue
			}
			if counted.gets.Load() != 1 || counted.patches.Load() != wantPatches {
				t.Fatalf("conflict requests: GET=%d PATCH=%d", counted.gets.Load(), counted.patches.Load())
			}
			current := &corev1.Node{}
			if err := c.Get(context.Background(), client.ObjectKey{Name: "a"}, current); err != nil {
				t.Fatal(err)
			}
			if blockpernode.Condition(current).Status != wantStatus {
				t.Fatal("watcher retry did not respect the live agent revision")
			}
		})
	}
}

// The fake Node status writer discards annotations. Envtest checks the atomic
// server behavior. These runtime tests separately deliver the same metadata.
func publishTestAgentObservation(c client.Client, node *corev1.Node, observation blockpernode.AgentStorageObservation) error {
	order, _ := blockpernode.CurrentOrder(node)
	if err := blockpernode.PatchAgentObservation(context.Background(), c, node, observation, observation.Sequence, time.Now()); err != nil {
		return err
	}
	value, err := json.Marshal(observation)
	if err != nil {
		return err
	}
	node.Annotations[blockpernode.AgentObservationAnnotation] = string(value)
	if observation.Unhealthy {
		order.FailureProducer = order.Writer.Producer
		order.FailureRevision, order.FailureSequence = observation.Revision, observation.Sequence
	} else {
		order.CompletedSequence = observation.Sequence
	}
	value, _ = json.Marshal(order)
	node.Annotations[blockpernode.StorageOrderAnnotation] = string(value)
	return c.Update(context.Background(), node)
}

func TestRetiredWatcherCannotPublishAfterReplacement(t *testing.T) {
	for _, change := range []string{"watcher Pod", "agent Pod and PVC", "assignment generation", "writer process"} {
		t.Run(change, func(t *testing.T) {
			r, c := runtimeFixture("a")
			target := r.Assignment.Targets[0]
			target.Timing.ProbeInterval.Duration = time.Second
			stale, epoch, _ := r.Nodes.Snapshot("a")
			stale.Status.Conditions[0].Status = corev1.ConditionFalse
			ctx := context.Background()
			if err := c.Status().Update(ctx, stale); err != nil {
				t.Fatal(err)
			}
			r.Nodes.nodes["a"] = stale.DeepCopy()
			current := stale.DeepCopy()
			a := blockpernode.AssignedProbe(current)
			order, _ := blockpernode.CurrentOrder(current)
			switch change {
			case "watcher Pod":
				a.WatcherPodUID = "replacement"
			case "agent Pod and PVC":
				a.AgentPodUID, a.ClaimUID = "new-agent", "new-claim"
			case "writer process":
				order.Writer.Incarnation = uuid.New()
			}
			if change != "writer process" {
				a.Generation = "replacement-generation"
			}
			assignment, _ := json.Marshal(a)
			current.Annotations[blockpernode.AssignmentAnnotation] = string(assignment)
			data, _ := json.Marshal(order)
			current.Annotations[blockpernode.StorageOrderAnnotation] = string(data)
			if err := c.Update(ctx, current); err != nil {
				t.Fatal(err)
			}
			// Keep the watch cache behind the API. Its first patch must conflict.
			r.transition(ctx, target, stale, epoch, corev1.ConditionTrue, "HeartbeatTimeout", time.Now(), testFrame(41))
			if err := c.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
				t.Fatal(err)
			}
			if blockpernode.Condition(current).Status != corev1.ConditionFalse {
				t.Fatal("stale expiry changed storage health")
			}
			// Even with a fresh Node version, the retired actor or producer cannot publish.
			if change != "assignment generation" {
				r.Nodes.nodes["a"] = current.DeepCopy()
				r.transition(ctx, target, current, epoch, corev1.ConditionTrue, "HeartbeatTimeout", time.Now(), testFrame(41))
				if err := c.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
					t.Fatal(err)
				}
				if blockpernode.Condition(current).Status != corev1.ConditionFalse {
					t.Fatal("retired identity published against a fresh Node")
				}
			}
		})
	}
}

func TestReadSpanningAssignmentChangeCannotQualify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runtimeFixture("a")
		target := r.Assignment.Targets[0]
		*target.Timing = defaultTiming()
		// The fourth read would complete recovery under the original assignment.
		fourth := make(chan struct{})
		release := make(chan struct{})
		var reads int
		var sequence atomic.Uint64
		r.readers[target.UID] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			reads++
			if reads == 4 {
				close(fourth)
				<-release
				return testFrame(4), nil
			}
			return testFrame(sequence.Load()), nil
		})
		counted := &countedClient{Client: c}
		r.Client = counted
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		defer func() {
			cancel()
			<-done
		}()
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		go func() { r.Run(ctx); close(done) }()
		poll := func(next uint64) {
			t.Helper()
			sequence.Store(next)
			time.Sleep(target.Timing.ProbeInterval.Duration)
			synctest.Wait()
		}
		poll(1)
		poll(2)
		poll(3)
		poll(4)
		select {
		case <-fourth:
		default:
			t.Fatal("read did not start before the assignment change")
		}
		current, _, _ := r.Nodes.Snapshot(target.Name)
		assignment := blockpernode.AssignedProbe(current)
		assignment.Generation = "updated"
		data, err := json.Marshal(assignment)
		if err != nil {
			t.Fatal(err)
		}
		current.Annotations[blockpernode.AssignmentAnnotation] = string(data)
		if err := c.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		r.Nodes.mu.Lock()
		r.Nodes.nodes[target.Name] = current.DeepCopy()
		r.Nodes.mu.Unlock()
		close(release)
		synctest.Wait()
		if counted.patches.Load() != 0 {
			t.Fatal("the old sample attempted recovery")
		}
		poll(100)
		poll(101)
		poll(102)
		if counted.patches.Load() != 0 {
			t.Fatal("the replacement assignment retained an earlier sample")
		}
		poll(103)
		if counted.patches.Load() != 1 {
			t.Fatal("a fresh baseline and three advances did not qualify")
		}
	})
}

func TestAlreadyUnhealthyTargetNeedsThreeAdvancesAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runtimeFixture("a")
		target := r.Assignment.Targets[0]
		*target.Timing = defaultTiming()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		node, _, _ := r.Nodes.Snapshot(target.Name)
		failure := blockpernode.AgentStorageObservation{Revision: "failure-100", Unhealthy: true, Sequence: 100}
		if err := publishTestAgentObservation(c, node, failure); err != nil {
			t.Fatal(err)
		}
		r.Nodes.nodes[target.Name] = node.DeepCopy()
		var frameMu sync.Mutex
		var frame sbdprotocol.PerNodeHeartbeat
		r.readers[target.UID] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			frameMu.Lock()
			defer frameMu.Unlock()
			return frame, nil
		})
		counted := &countedClient{Client: c}
		r.Client = counted
		done := make(chan struct{})
		go func() { r.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
		poll := func(submitted, completed uint64) {
			t.Helper()
			frameMu.Lock()
			frame = sbdprotocol.PerNodeHeartbeat{Producer: testProducer, Sequence: submitted, CompletedSequence: completed}
			frameMu.Unlock()
			time.Sleep(5 * time.Second)
			synctest.Wait()
		}
		poll(96, 95)
		poll(98, 97)
		poll(100, 99)
		time.Sleep(85 * time.Second)
		synctest.Wait()
		if counted.patches.Load() != 0 {
			t.Fatal("expiry at the recorded failure sequence attempted a patch")
		}
		poll(102, 101)
		poll(103, 102)
		if counted.patches.Load() != 0 {
			t.Fatal("an advance from before expiry qualified recovery")
		}
		poll(104, 103)
		current := &corev1.Node{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
			t.Fatal(err)
		}
		if condition := blockpernode.Condition(current); condition == nil || condition.Status != corev1.ConditionFalse ||
			condition.Reason != "Recovered" || counted.patches.Load() != 1 {
			t.Fatalf("three advances after expiry: condition=%+v patches=%d", condition, counted.patches.Load())
		}
	})
}

func TestTransitionUsesPatchTimeAndLogsOnlySuccessfulStatusChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c := runtimeFixture("a")
		target := r.Assignment.Targets[0]
		*target.Timing = defaultTiming()
		var logs []string
		r.Log = funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{})
		counted := &countedClient{Client: c, lostResponse: true}
		r.Client = counted
		ctx := context.Background()
		patch := func(status corev1.ConditionStatus, reason string, sequence uint64) (time.Time, time.Time) {
			t.Helper()
			node, epoch, _ := r.Nodes.Snapshot(target.Name)
			sampled := time.Now().Add(-2 * time.Second)
			attempted := time.Now()
			r.transition(ctx, target, node, epoch, status, reason, sampled, testFrame(sequence))
			if err := c.Get(ctx, client.ObjectKeyFromObject(node), node); err != nil {
				t.Fatal(err)
			}
			r.Nodes.nodes[target.Name] = node
			return attempted, blockpernode.Condition(node).LastTransitionTime.Time
		}
		patch(corev1.ConditionFalse, "Recovered", 10)
		if len(logs) != 0 || counted.patches.Load() != 1 {
			t.Fatalf("patch without a successful response: patches=%d logs=%v", counted.patches.Load(), logs)
		}
		counted.lostResponse = false
		time.Sleep(5 * time.Second)
		attempt, failureTime := patch(corev1.ConditionTrue, "HeartbeatTimeout", 12)
		if !failureTime.Equal(attempt) {
			t.Fatalf("failure transition time=%s, want patch time %s", failureTime, attempt)
		}
		time.Sleep(5 * time.Second)
		_, unchanged := patch(corev1.ConditionTrue, "HeartbeatTimeout", 13)
		if !unchanged.Equal(failureTime) || len(logs) != 1 || counted.patches.Load() != 3 {
			t.Fatalf("same status: transition time=%s, patches=%d, logs=%v", unchanged, counted.patches.Load(), logs)
		}
		time.Sleep(5 * time.Second)
		attempt, recovered := patch(corev1.ConditionFalse, "Recovered", 16)
		if !recovered.Equal(attempt) {
			t.Fatalf("recovery transition time=%s, want patch time %s", recovered, attempt)
		}
		want := []struct {
			status corev1.ConditionStatus
			reason string
		}{{corev1.ConditionTrue, "HeartbeatTimeout"}, {corev1.ConditionFalse, "Recovered"}}
		if len(logs) != len(want) {
			t.Fatalf("transition log records=%v", logs)
		}
		for i, line := range logs {
			var got struct {
				Target string
				Status corev1.ConditionStatus
				Reason string
			}
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatal(err)
			}
			if got.Target != target.Name || got.Status != want[i].status || got.Reason != want[i].reason {
				t.Fatalf("transition record %d=%s", i, line)
			}
		}
	})
}
