package blockpernode

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

const (
	testWriterNode = "writer-node"
	testOtherNode  = "other-node"
	testUnrelated  = "keep"
	testKubelet    = "KubeletReady"
	testLogicNode  = "node"
	testReady      = "ready"
)

func TestAgentObservationWriterWithAPIServer(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()

	node := createReadyNode(t, ctx, c, testWriterNode)
	other := createNode(t, ctx, c, testOtherNode)
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	writer, jitter := newTestObservationWriter(t, c, node.Name, producer, 3)

	verifyNoConditionBeforeFailure(t, ctx, c, writer)
	verifyFailureTransitions(t, ctx, c, writer, jitter)
	verifyRecovery(t, ctx, c, writer)
	verifyCommittedReboot(t, ctx, c, writer)
	verifyOwnNodeOnly(t, ctx, c, node, other)
}

func TestAgentObservationWriterRetriesConflict(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "conflict-node")
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	writer, _ := newTestObservationWriter(t, c, node.Name, producer, 3)
	if err := writer.Publish(ctx, statusOf(ProbeStatus{})); err != nil {
		t.Fatal(err)
	}
	conflicting := &conflictOnceClient{Client: c, conflicts: 1}
	writer.Client = conflicting
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 1})); err != nil {
		t.Fatal(err)
	}
	if conflicting.conflicts != 0 {
		t.Fatalf("conflicts left = %d", conflicting.conflicts)
	}
	live := getNode(t, ctx, c, node.Name)
	if got := Condition(live); got == nil || got.Status != corev1.ConditionTrue {
		t.Fatalf("conflict retry did not publish True: %+v", got)
	}
}

func TestAgentObservationWriterReplacementProducerIgnoresOldSequence(t *testing.T) {
	oldProducer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	replacement := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	w := &AgentObservationWriter{Producer: replacement, MaxFailures: 3, Interval: 5 * time.Second}
	order := agentStorageOrder{
		FailureProducer: oldProducer, FailureSequence: 45, FailureRevision: "old-revision",
	}
	observation, _, err := w.failureObservation(order, ProbeStatus{Failures: 3, Submitted: 1})
	if err != nil || observation == nil || observation.Sequence != 1 || observation.Revision == "old-revision" {
		t.Fatalf("replacement failure observation=%+v err=%v", observation, err)
	}
}

func TestAgentObservationWriterRecoveryRequiresLaterSubmission(t *testing.T) {
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	other := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	node := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
		Type: StorageCondition, Status: corev1.ConditionTrue,
	}}}}
	order := agentStorageOrder{FailureProducer: other, FailureSequence: 9, FailureRevision: "rev"}
	w := &AgentObservationWriter{Producer: producer, MaxFailures: 3}
	if observation, _, err := w.recoveryObservation(
		node, order, ProbeStatus{Completed: 5, Submitted: 6},
	); err != nil || observation != nil {
		t.Fatalf("baseline observation=%+v err=%v", observation, err)
	}
	// Submission 6 was already in flight when the baseline was read; its
	// completion does not prove a probe started after the decision.
	if observation, _, err := w.recoveryObservation(
		node, order, ProbeStatus{Completed: 6, Submitted: 6},
	); err != nil || observation != nil {
		t.Fatalf("in-flight completion observation=%+v err=%v", observation, err)
	}
	observation, _, err := w.recoveryObservation(node, order, ProbeStatus{Completed: 7, Submitted: 7})
	if err != nil || observation == nil || observation.Unhealthy || observation.Sequence != 7 {
		t.Fatalf("later submission observation=%+v err=%v", observation, err)
	}
}

func TestAgentObservationWriterJitterOncePerFailure(t *testing.T) {
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	jitterCalls := 0
	w := &AgentObservationWriter{
		NodeName: "node", Producer: producer, MaxFailures: 3, Interval: 5 * time.Second,
		Jitter: func(time.Duration) time.Duration { jitterCalls++; return 0 },
	}
	order := agentStorageOrder{
		FailureProducer: producer, FailureSequence: 1, FailureRevision: "rev-1",
	}
	first, jitter, err := w.failureObservation(order, ProbeStatus{Failures: 3, Submitted: 2})
	if err != nil || first == nil || first.Unhealthy != true || jitter != 0 || jitterCalls != 1 {
		t.Fatalf("first failure observation=%+v jitter=%s calls=%d err=%v", first, jitter, jitterCalls, err)
	}
	if first.Revision == order.FailureRevision {
		t.Fatal("new failure reused the previous revision")
	}
	revision := first.Revision
	second, jitter, err := w.failureObservation(order, ProbeStatus{Failures: 3, Submitted: 2})
	if err != nil || second == nil || jitter != 0 || jitterCalls != 1 || second.Revision != revision {
		t.Fatalf("repeated failure observation=%+v jitter=%s calls=%d err=%v", second, jitter, jitterCalls, err)
	}
	third, _, err := w.failureObservation(order, ProbeStatus{Failures: 3, Submitted: 3})
	if err != nil || third == nil || third.Revision == revision || jitterCalls != 2 {
		t.Fatalf("new sequence observation=%+v calls=%d err=%v", third, jitterCalls, err)
	}
}

func TestAgentObservationWriterRecoveryRules(t *testing.T) {
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	other := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	trueCondition := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
		Type: StorageCondition, Status: corev1.ConditionTrue,
	}}}}
	w := &AgentObservationWriter{
		NodeName: "none", Producer: producer, MaxFailures: 3, Interval: 5 * time.Second,
	}
	verifySameWriterRecovery(t, w, producer, trueCondition)
	verifyReplacementRecovery(t, w, other, trueCondition)
	verifyCommittedRecovery(t, w, producer, trueCondition)
}

func verifySameWriterRecovery(
	t *testing.T,
	w *AgentObservationWriter,
	producer sbdprotocol.Producer,
	trueCondition *corev1.Node,
) {
	t.Helper()
	same := agentStorageOrder{
		FailureProducer: producer, FailureSequence: 5, FailureRevision: "rev-5",
	}
	if obs, _, err := w.recoveryObservation(
		trueCondition, same, ProbeStatus{Healthy: true, Completed: 6},
	); err != nil || obs != nil {
		t.Fatalf("first recovery observation=%+v err=%v", obs, err)
	}
	if obs, _, err := w.recoveryObservation(
		trueCondition, same, ProbeStatus{Healthy: true, Completed: 6},
	); err != nil || obs != nil {
		t.Fatalf("baseline-equal observation=%+v err=%v", obs, err)
	}
	obs, _, err := w.recoveryObservation(trueCondition, same, ProbeStatus{Healthy: true, Completed: 7})
	if err != nil || obs == nil || obs.Unhealthy || obs.Sequence != 7 || obs.Revision != "rev-5" {
		t.Fatalf("recovery observation=%+v err=%v", obs, err)
	}
}

func verifyReplacementRecovery(
	t *testing.T,
	w *AgentObservationWriter,
	other sbdprotocol.Producer,
	trueCondition *corev1.Node,
) {
	t.Helper()
	w.resetRecovery()
	replacement := agentStorageOrder{
		FailureProducer: other, FailureSequence: 9, FailureRevision: "rev-replacement",
	}
	if obs, _, err := w.recoveryObservation(
		trueCondition, replacement, ProbeStatus{Healthy: true, Completed: 2},
	); err != nil || obs != nil {
		t.Fatalf("replacement baseline observation=%+v err=%v", obs, err)
	}
	obs, _, err := w.recoveryObservation(trueCondition, replacement, ProbeStatus{Healthy: true, Completed: 3})
	if err != nil || obs == nil || obs.Unhealthy || obs.Sequence != 3 {
		t.Fatalf("replacement recovery observation=%+v err=%v", obs, err)
	}
}

func verifyCommittedRecovery(
	t *testing.T,
	w *AgentObservationWriter,
	producer sbdprotocol.Producer,
	trueCondition *corev1.Node,
) {
	t.Helper()
	w.resetRecovery()
	w.RebootCommitted = func() bool { return true }
	order := agentStorageOrder{FailureProducer: producer, FailureRevision: "rev"}
	if obs, _, err := w.recoveryObservation(
		trueCondition, order, ProbeStatus{Healthy: true, Completed: 100},
	); err != nil || obs != nil {
		t.Fatalf("committed reboot observation=%+v err=%v", obs, err)
	}
}

func TestAgentObservationWriterReadsLiveNodeAfterUnconfirmedPatch(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "unconfirmed-node")
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	writer, _ := newTestObservationWriter(t, c, node.Name, producer, 3)
	store := &OwnNodeStore{}
	store.set(node)
	writer.NodeSource = store
	failing := &patchErrorOnceClient{Client: c, errors: 1}
	writer.Client = failing

	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 1})); err == nil {
		t.Fatal("expected the unconfirmed patch to return an error")
	}
	if failing.gets != 0 {
		t.Fatalf("first publication made %d Node GETs, want none with a watch source", failing.gets)
	}
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 1})); err != nil {
		t.Fatal(err)
	}
	if failing.gets != 1 {
		t.Fatalf("publication after an unconfirmed patch made %d Node GETs, want one live read", failing.gets)
	}
	live := getNode(t, ctx, c, node.Name)
	if condition := Condition(live); condition == nil || condition.Status != corev1.ConditionTrue {
		t.Fatalf("failure was not published after the live read: %+v", condition)
	}
}

func TestAgentObservationWriterKeepsLiveStateUntilWatchCatchesUp(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "lost-response-node")
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	writer, _ := newTestObservationWriter(t, c, node.Name, producer, 3)
	store := &OwnNodeStore{}
	store.set(node)
	writer.NodeSource = store
	lost := &patchCommitThenErrorClient{Client: c, errors: 1}
	writer.Client = lost

	// The failure patch commits, but its response is lost.
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 1})); err == nil {
		t.Fatal("expected the unconfirmed patch to return an error")
	}
	if lost.gets != 0 {
		t.Fatalf("first publication made %d Node GETs, want none with a watch source", lost.gets)
	}
	live := getNode(t, ctx, c, node.Name)
	if condition := Condition(live); condition == nil || condition.Status != corev1.ConditionTrue {
		t.Fatalf("failure patch did not commit: %+v", condition)
	}

	// The first recovery publication reads live and establishes a baseline.
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 2, Submitted: 2})); err != nil {
		t.Fatal(err)
	}
	if lost.gets != 1 {
		t.Fatalf("baseline publication made %d Node GETs, want one live read", lost.gets)
	}

	// The cache is still stale. Recovery must use another live read rather
	// than reset the baseline from the stale False condition.
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 3, Submitted: 3})); err != nil {
		t.Fatal(err)
	}
	if lost.gets != 2 {
		t.Fatalf("recovery publication made %d Node GETs, want a second live read", lost.gets)
	}
	live = getNode(t, ctx, c, node.Name)
	if condition := Condition(live); condition == nil || condition.Status != corev1.ConditionFalse {
		t.Fatalf("recovery did not use the live state: %+v", condition)
	}

	// Once the watch has caught up, the writer returns to the cache.
	store.set(live)
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 3, Submitted: 3})); err != nil {
		t.Fatal(err)
	}
	if lost.gets != 3 {
		t.Fatalf("cache catch-up publish made %d Node GETs, want one final live read", lost.gets)
	}
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 3, Submitted: 3})); err != nil {
		t.Fatal(err)
	}
	if lost.gets != 3 {
		t.Fatalf("stable publish after catch-up made %d Node GETs, want none", lost.gets)
	}
}

func TestAgentObservationWriterWithNodeSourceSkipsNodeReads(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "watched-node")
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	writer, _ := newTestObservationWriter(t, c, node.Name, producer, 3)
	counted := &statusPatchCounter{Client: c}
	writer.Client = counted
	store := &OwnNodeStore{}
	store.set(node)
	writer.NodeSource = store

	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 2})); err != nil {
		t.Fatal(err)
	}
	if counted.gets != 0 || counted.patches != 0 {
		t.Fatalf("stable publication made %d GETs and %d PATCHes, want none", counted.gets, counted.patches)
	}
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 1})); err != nil {
		t.Fatal(err)
	}
	if counted.gets != 0 {
		t.Fatalf("failure publication made %d Node GETs, want none with a watch source", counted.gets)
	}
	if counted.patches != 1 {
		t.Fatalf("failure publication made %d PATCHes, want one", counted.patches)
	}
	live := getNode(t, ctx, c, node.Name)
	if condition := Condition(live); condition == nil || condition.Status != corev1.ConditionTrue {
		t.Fatalf("failure was not published: %+v", condition)
	}
}

func TestAgentObservationWriterEmitsEventsBeforeCondition(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "event-node")
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	log := newEventLog()
	writer, _ := newTestObservationWriter(t, c, node.Name, producer, 3)
	writer.Events = log.publisher()

	// Below the threshold nothing is published, but the probe reason is still
	// visible as an event.
	if err := writer.Publish(ctx, statusOf(ProbeStatus{
		Failures: 1, Cause: ProbeReasonIOFailed, LastError: "write failed",
	})); err != nil {
		t.Fatal(err)
	}
	if condition := Condition(getNode(t, ctx, c, node.Name)); condition != nil {
		t.Fatalf("pre-threshold failure wrote a condition: %+v", condition)
	}
	if got := log.next(t); got != wantIOFailedEvent {
		t.Fatalf("event = %q, want the probe cause", got)
	}
}

func TestAgentObservationWriterEmitsOneEventPerReasonTransition(t *testing.T) {
	log := newEventLog()
	w := &AgentObservationWriter{
		NodeName: "events-node", MaxFailures: 3, Events: log.publisher(),
	}
	failed := ProbeStatus{Failures: 1, Cause: ProbeReasonIOFailed, LastError: "write failed"}
	w.emitProbeEvents(failed)
	w.emitProbeEvents(ProbeStatus{Failures: 2, Cause: ProbeReasonIOFailed})
	w.emitProbeEvents(ProbeStatus{Failures: 3, Cause: ProbeReasonIOFailed})
	w.emitProbeEvents(ProbeStatus{Failures: 3, Cause: ProbeReasonIOFailed})
	w.emitProbeEvents(ProbeStatus{})

	want := []string{
		"Warning ProbeIOFailed",
		"Warning StoragePathUnhealthy",
		"Normal ProbeRecovered",
	}
	for _, wantEvent := range want {
		if got := log.next(t); got != wantEvent {
			t.Fatalf("event = %q, want %q", got, wantEvent)
		}
	}
	if extra := log.remaining(); extra != 0 {
		t.Fatalf("unexpected %d extra events", extra)
	}
}

func TestAgentObservationWriterEmitsEventWhenCauseChanges(t *testing.T) {
	log := newEventLog()
	w := &AgentObservationWriter{NodeName: "cause-node", MaxFailures: 3, Events: log.publisher()}
	w.emitProbeEvents(ProbeStatus{Failures: 1, Cause: ProbeReasonIOFailed})
	w.emitProbeEvents(ProbeStatus{Failures: 2, Cause: ProbeReasonNotAttached})
	if got := log.next(t); got != wantIOFailedEvent {
		t.Fatalf("first event = %q", got)
	}
	if got := log.next(t); got != "Warning ProbeNotAttached" {
		t.Fatalf("second event = %q", got)
	}
}

func TestAgentObservationWriterEventsAreOptional(t *testing.T) {
	w := &AgentObservationWriter{NodeName: "no-events", MaxFailures: 3}
	w.emitProbeEvents(ProbeStatus{Failures: 3, Cause: ProbeReasonIOFailed})
	w.emitProbeEvents(ProbeStatus{})
}

// wantIOFailedEvent is the expected publisher capture for the probe I/O
// failure cause event.
const wantIOFailedEvent = "Warning " + ProbeReasonIOFailed

// eventLog captures the events handed to the injected publisher as
// "type reason" strings.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func newEventLog() *eventLog { return &eventLog{} }

func (l *eventLog) publisher() func(eventType, reason, message string) {
	return func(eventType, reason, message string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.events = append(l.events, eventType+" "+reason)
	}
}

func (l *eventLog) next(t *testing.T) string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 {
		t.Fatal("timed out waiting for an event")
	}
	got := l.events[0]
	l.events = l.events[1:]
	return got
}

func (l *eventLog) remaining() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func startWriterTestEnv(t *testing.T) (context.Context, client.Client, func()) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for real API checks")
	}
	environment := &envtest.Environment{}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	if err != nil {
		_ = environment.Stop()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return ctx, c, func() {
		cancel()
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	}
}

func createReadyNode(t *testing.T, ctx context.Context, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := createNode(t, ctx, c, name)
	node.Annotations = map[string]string{"example.test/unrelated": testUnrelated}
	if err := c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	node = getNode(t, ctx, c, name)
	node.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionTrue,
		LastTransitionTime: metav1.Now(), Reason: testKubelet, Message: testReady,
	}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	return getNode(t, ctx, c, name)
}

func createNode(t *testing.T, ctx context.Context, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	return getNode(t, ctx, c, name)
}

func verifyNoConditionBeforeFailure(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	writer *AgentObservationWriter,
) {
	t.Helper()
	if err := writer.Publish(ctx, statusOf(ProbeStatus{})); err != nil {
		t.Fatal(err)
	}
	live := getNode(t, ctx, c, writer.NodeName)
	if Condition(live) != nil {
		t.Fatalf("unexpected storage condition before a failure: %+v", Condition(live))
	}
	if raw := live.Annotations[StorageOrderAnnotation]; raw != "" {
		t.Fatalf("unexpected storage order before a failure: %s", raw)
	}
}

func verifyFailureTransitions(
	t *testing.T,
	ctx context.Context,
	c client.Client,
	writer *AgentObservationWriter,
	jitter *jitterCounter,
) {
	t.Helper()
	if err := writer.Publish(ctx, statusOf(ProbeStatus{
		Failures: 3, Submitted: 1, Cause: ProbeReasonIOFailed, LastError: "probe failed",
	})); err != nil {
		t.Fatal(err)
	}
	live := getNode(t, ctx, c, writer.NodeName)
	condition := requireCondition(t, live, corev1.ConditionTrue)
	if condition.Reason != ProbeReasonIOFailed {
		t.Fatalf("condition reason = %q, want the probe cause %q", condition.Reason, ProbeReasonIOFailed)
	}
	if !strings.Contains(condition.Message, "probe failed") {
		t.Fatalf("condition message = %q, want the probe error", condition.Message)
	}
	order := readAgentStorageOrder(live)
	if order.FailureSequence != 1 || order.FailureProducer != writer.Producer || order.FailureRevision == "" {
		t.Fatalf("failure boundary not recorded: %+v", order)
	}
	if raw := live.Annotations[StorageOrderAnnotation]; strings.Contains(raw, `"writer"`) {
		t.Fatalf("agent wrote a writer registration: %s", raw)
	}
	transition := condition.LastTransitionTime
	revision := order.FailureRevision
	observation := decodeObservation(t, live)
	if !observation.Unhealthy || observation.Sequence != 1 || observation.Revision != revision {
		t.Fatalf("observation = %+v, order = %+v", observation, order)
	}
	if jitter.calls != 1 {
		t.Fatalf("failure jitter calls = %d, want 1", jitter.calls)
	}

	counted := &statusPatchCounter{Client: c}
	writer.Client = counted
	if err := writer.Publish(ctx, statusOf(ProbeStatus{
		Failures: 3, Submitted: 1, Cause: ProbeReasonIOFailed,
	})); err != nil {
		t.Fatal(err)
	}
	if counted.patches != 0 || jitter.calls != 1 {
		t.Fatalf("coalesced failure wrote %d patches and %d jitters", counted.patches, jitter.calls)
	}

	if err := writer.Publish(ctx, statusOf(ProbeStatus{
		Failures: 3, Submitted: 2, Cause: ProbeReasonIOFailed,
	})); err != nil {
		t.Fatal(err)
	}
	if counted.patches != 1 {
		t.Fatalf("new failure wrote %d status patches, want 1", counted.patches)
	}
	live = getNode(t, ctx, c, writer.NodeName)
	condition = requireCondition(t, live, corev1.ConditionTrue)
	order = readAgentStorageOrder(live)
	if order.FailureSequence != 2 || order.FailureRevision == revision {
		t.Fatalf("new failure did not advance the boundary: %+v", order)
	}
	if !condition.LastTransitionTime.Equal(&transition) {
		t.Fatalf("same-status failure changed LastTransitionTime: %s -> %s",
			transition.Time, condition.LastTransitionTime.Time)
	}
	writer.Client = c
}

func verifyRecovery(t *testing.T, ctx context.Context, c client.Client, writer *AgentObservationWriter) {
	t.Helper()
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 2})); err != nil {
		t.Fatal(err)
	}
	live := getNode(t, ctx, c, writer.NodeName)
	requireCondition(t, live, corev1.ConditionTrue)
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 2})); err != nil {
		t.Fatal(err)
	}
	live = getNode(t, ctx, c, writer.NodeName)
	requireCondition(t, live, corev1.ConditionTrue)
	conflicting := &conflictOnceClient{Client: c, conflicts: 1}
	writer.Client = conflicting
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 3})); err != nil {
		t.Fatal(err)
	}
	if conflicting.conflicts != 0 {
		t.Fatalf("recovery conflict was not retried: %d left", conflicting.conflicts)
	}
	writer.Client = c
	live = getNode(t, ctx, c, writer.NodeName)
	requireCondition(t, live, corev1.ConditionFalse)
	order := readAgentStorageOrder(live)
	if order.CompletedSequence != 3 || order.CompletedProducer != writer.Producer {
		t.Fatalf("recovery did not record the completed process and sequence: %+v", order)
	}
}

func verifyCommittedReboot(t *testing.T, ctx context.Context, c client.Client, writer *AgentObservationWriter) {
	t.Helper()
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Failures: 3, Submitted: 5})); err != nil {
		t.Fatal(err)
	}
	writer.RebootCommitted = func() bool { return true }
	if err := writer.Publish(ctx, statusOf(ProbeStatus{Healthy: true, Completed: 6})); err != nil {
		t.Fatal(err)
	}
	live := getNode(t, ctx, c, writer.NodeName)
	requireCondition(t, live, corev1.ConditionTrue)
	writer.RebootCommitted = nil
}

func verifyOwnNodeOnly(t *testing.T, ctx context.Context, c client.Client, node, other *corev1.Node) {
	t.Helper()
	otherLive := getNode(t, ctx, c, other.Name)
	if Condition(otherLive) != nil || otherLive.Annotations[AgentObservationAnnotation] != "" ||
		otherLive.Annotations[StorageOrderAnnotation] != "" {
		t.Fatalf("writer modified another Node: %+v", otherLive)
	}
	live := getNode(t, ctx, c, node.Name)
	if live.Annotations["example.test/unrelated"] != testUnrelated || len(live.Status.Conditions) != 2 {
		t.Fatalf("writer changed unrelated Node data: %+v", live)
	}
}

func requireCondition(t *testing.T, node *corev1.Node, status corev1.ConditionStatus) *corev1.NodeCondition {
	t.Helper()
	condition := Condition(node)
	if condition == nil || condition.Status != status {
		t.Fatalf("storage condition = %+v, want %s", condition, status)
	}
	return condition
}

type jitterCounter struct {
	calls int
}

func newTestObservationWriter(
	t *testing.T,
	c client.Client,
	nodeName string,
	producer sbdprotocol.Producer,
	maxFailures int,
) (*AgentObservationWriter, *jitterCounter) {
	t.Helper()
	w, err := NewAgentObservationWriter(c, nodeName, producer, maxFailures, 5*time.Second, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	jitter := &jitterCounter{}
	w.Jitter = func(max time.Duration) time.Duration {
		if max != 5*time.Second {
			t.Fatalf("jitter bound = %s, want 5s", max)
		}
		jitter.calls++
		return 0
	}
	return w, jitter
}

func statusOf(status ProbeStatus) func() ProbeStatus {
	return func() ProbeStatus { return status }
}

func getNode(t *testing.T, ctx context.Context, c client.Client, name string) *corev1.Node {
	t.Helper()
	node := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	return node
}

func decodeObservation(t *testing.T, node *corev1.Node) AgentStorageObservation {
	t.Helper()
	var observation AgentStorageObservation
	if err := json.Unmarshal([]byte(AgentObservation(node)), &observation); err != nil {
		t.Fatal(err)
	}
	return observation
}

type patchErrorOnceClient struct {
	client.Client
	errors int
	gets   int
}

func (c *patchErrorOnceClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	c.gets++
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *patchErrorOnceClient) Status() client.SubResourceWriter {
	return &patchErrorStatus{SubResourceWriter: c.Client.Status(), parent: c}
}

type patchErrorStatus struct {
	client.SubResourceWriter
	parent *patchErrorOnceClient
}

func (s *patchErrorStatus) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
) error {
	if s.parent.errors > 0 {
		s.parent.errors--
		return apierrors.NewInternalError(fmt.Errorf("patch response lost"))
	}
	return s.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

type patchCommitThenErrorClient struct {
	client.Client
	errors int
	gets   int
}

func (c *patchCommitThenErrorClient) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	c.gets++
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *patchCommitThenErrorClient) Status() client.SubResourceWriter {
	return &patchCommitThenErrorStatus{SubResourceWriter: c.Client.Status(), parent: c}
}

type patchCommitThenErrorStatus struct {
	client.SubResourceWriter
	parent *patchCommitThenErrorClient
}

func (s *patchCommitThenErrorStatus) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
) error {
	if err := s.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	if s.parent.errors > 0 {
		s.parent.errors--
		return apierrors.NewInternalError(fmt.Errorf("patch response lost"))
	}
	return nil
}

type conflictOnceClient struct {
	client.Client
	conflicts int
}

func (c *conflictOnceClient) Status() client.SubResourceWriter {
	return &conflictStatus{SubResourceWriter: c.Client.Status(), parent: c}
}

type conflictStatus struct {
	client.SubResourceWriter
	parent *conflictOnceClient
}

func (s *conflictStatus) Patch(
	ctx context.Context,
	obj client.Object,
	patch client.Patch,
	opts ...client.SubResourcePatchOption,
) error {
	if s.parent.conflicts > 0 {
		s.parent.conflicts--
		return apierrors.NewConflict(schema.GroupResource{Resource: "nodes"}, obj.GetName(), fmt.Errorf("stale node"))
	}
	return s.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}
