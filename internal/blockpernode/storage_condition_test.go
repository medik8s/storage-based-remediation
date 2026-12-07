package blockpernode

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

func TestConditionalStoragePatchWithAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for real API checks")
	}
	environment := &envtest.Environment{}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	}()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "patch-target", Annotations: map[string]string{"example.test/unrelated": "keep"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(), Reason: "KubeletReady", Message: "ready"}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	stale := node.DeepCopy()
	if err := PatchCondition(ctx, c, node, corev1.ConditionTrue, "HeartbeatTimeout", "target failed", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := PatchCondition(ctx, c, stale, corev1.ConditionFalse, "Recovered", "stale recovery", time.Now()); !apierrors.IsConflict(err) {
		t.Fatalf("stale version error %v", err)
	}
	current := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if current.Annotations["example.test/unrelated"] != "keep" || len(current.Status.Conditions) != 2 {
		t.Fatalf("unrelated fields changed: %+v", current)
	}
	version := current.ResourceVersion
	transition := Condition(current).LastTransitionTime
	if err := PatchCondition(ctx, c, current, corev1.ConditionTrue, "ignored", "same status", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if current.ResourceVersion != version || !Condition(current).LastTransitionTime.Equal(&transition) {
		t.Fatal("same-status request changed the Node")
	}
	if err := PatchCondition(ctx, c, current, corev1.ConditionFalse, "Recovered", "fresh recovery", time.Now()); err != nil {
		t.Fatal(err)
	}
	otherWriter, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	for _, reasons := range [][2]string{{"HeartbeatTimeout", "StorageProbeRecovered"}, {"StorageProbeFailed", "Recovered"}} {
		if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
			t.Fatal(err)
		}
		for index := range current.Status.Conditions {
			if current.Status.Conditions[index].Type == corev1.NodeConditionType(StorageCondition) {
				current.Status.Conditions[index].Status = corev1.ConditionUnknown
			}
		}
		if err := c.Status().Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		first, second := current.DeepCopy(), current.DeepCopy()
		start := make(chan struct{})
		results := make(chan error, 2)
		go func() {
			<-start
			results <- PatchCondition(ctx, c, first, corev1.ConditionTrue, reasons[0], "failure evidence", time.Now())
		}()
		go func() {
			<-start
			results <- PatchCondition(ctx, otherWriter, second, corev1.ConditionFalse, reasons[1], "recovery evidence", time.Now())
		}()
		close(start)
		accepted, conflicts := 0, 0
		for range 2 {
			switch result := <-results; {
			case result == nil:
				accepted++
			case apierrors.IsConflict(result):
				conflicts++
			default:
				t.Fatalf("competing writer failed: %v", result)
			}
		}
		if accepted != 1 || conflicts != 1 {
			t.Fatalf("competing writes accepted=%d conflicts=%d", accepted, conflicts)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
			t.Fatal(err)
		}
		if current.Annotations["example.test/unrelated"] != "keep" || len(current.Status.Conditions) != 2 {
			t.Fatal("competing writers changed unrelated fields")
		}
		for _, condition := range current.Status.Conditions {
			if condition.Type == corev1.NodeReady && (condition.Status != corev1.ConditionTrue || condition.Reason != "KubeletReady" || condition.Message != "ready") {
				t.Fatal("competing writers changed the Ready condition")
			}
		}
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	writer := assignTestWriter(current)
	if err := c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	stream, err := c.Watch(ctx, &corev1.NodeList{}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: current.ResourceVersion, FieldSelector: "metadata.name=" + node.Name}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Stop()
	record := AgentStorageObservation{Revision: "failure-42", Unhealthy: true, Sequence: 42}
	if err := PatchAgentObservation(ctx, c, current, record, record.Sequence, time.Now()); err != nil {
		t.Fatal(err)
	}
	assertAtomic := func(expected AgentStorageObservation) {
		t.Helper()
		select {
		case event := <-stream.ResultChan():
			changed, ok := event.Object.(*corev1.Node)
			if !ok {
				t.Fatalf("unexpected watch object: %+v", event)
			}
			var observation AgentStorageObservation
			order, valid := CurrentOrder(changed)
			if !valid || order.FailureRevision != expected.Revision || order.FailureSequence != expected.Sequence || order.FailureProducer != writer.Producer {
				t.Fatalf("missing failure boundary in watch event: %+v", order)
			}
			if err := json.Unmarshal([]byte(AgentObservation(changed)), &observation); err != nil || observation != expected || Condition(changed).Status != corev1.ConditionTrue {
				t.Fatalf("annotation and condition were not atomic: record=%+v condition=%+v error=%v", observation, Condition(changed), err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("atomic update did not reach the Node watch")
		}
	}
	assertAtomic(record)
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	stale = current.DeepCopy()
	transition = Condition(current).LastTransitionTime
	record.Revision, record.Sequence = "failure-45", 45
	if err := PatchAgentObservation(ctx, c, current, record, record.Sequence, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	assertAtomic(record)
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if !Condition(current).LastTransitionTime.Equal(&transition) || current.ResourceVersion == stale.ResourceVersion {
		t.Fatal("same-status failure did not change the revision while preserving transition time")
	}
	if current.Annotations["example.test/unrelated"] != "keep" || len(current.Status.Conditions) != 2 {
		t.Fatal("atomic patch changed unrelated Node data")
	}
	counted := &statusPatchCounter{Client: c}
	emptyRevision := AgentStorageObservation{Unhealthy: true, Sequence: 46}
	if err := PatchAgentObservation(ctx, counted, current, emptyRevision, emptyRevision.Sequence, time.Now()); err == nil || counted.patches != 0 {
		t.Fatalf("empty revision error=%v patches=%d", err, counted.patches)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if order, ok := CurrentOrder(current); !ok || order.FailureRevision != record.Revision || order.FailureSequence != 45 {
		t.Fatalf("empty revision changed storage ordering: %+v", order)
	}
	if err := PatchCondition(ctx, otherWriter, stale, corev1.ConditionFalse, "Recovered", "earlier watcher progress", time.Now()); !apierrors.IsConflict(err) {
		t.Fatalf("new same-status failure did not reject earlier watcher recovery: %v", err)
	}
	annotation := AgentObservation(current)
	if err := PatchWatcherObservation(ctx, otherWriter, current, corev1.ConditionFalse, "Recovered", time.Now(), 41); err == nil {
		t.Fatal("accepted completion before failure sequence 45")
	}
	patchTime := time.Unix(12345, 0)
	if err := PatchWatcherObservation(ctx, otherWriter, current, corev1.ConditionFalse, "Recovered", patchTime, 100); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if AgentObservation(current) != annotation || Condition(current).Status != corev1.ConditionFalse {
		t.Fatal("watcher patch changed the agent annotation")
	}
	if got := Condition(current).LastTransitionTime.Time; !got.Equal(patchTime) {
		t.Fatalf("changed status transition time=%s, want %s", got, patchTime)
	}
	owner := ConfigurationOwner{ConfigUID: writer.ConfigUID}
	if registered, err := RegisterWriter(ctx, counted, current, owner, writer.AgentPodUID, writer.Producer); err != nil || registered != writer || counted.patches != 0 {
		t.Fatalf("same writer registration: writer=%+v, error=%v, patches=%d", registered, err, counted.patches)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(node), current); err != nil {
		t.Fatal(err)
	}
	if order, ok := CurrentOrder(current); !ok || order.CompletedSequence != 100 || AgentObservation(current) != annotation {
		t.Fatalf("same writer lost accepted progress or agent observation: %+v", order)
	}
	lower := AgentStorageObservation{Revision: "failure-50", Unhealthy: true, Sequence: 50}
	if err := PatchAgentObservation(ctx, counted, current, lower, lower.Sequence, time.Now()); err == nil || counted.patches != 0 {
		t.Fatalf("lower failure accepted: error=%v, patches=%d", err, counted.patches)
	}
	// Restart the writer container in the same Pod on the same claim.
	beforeRestart := current.DeepCopy()
	producer := writer.Producer
	producer.Incarnation = uuid.New()
	if _, err := RegisterWriter(ctx, c, current, owner, "retired-pod", producer); err == nil {
		t.Fatal("registered a retired Pod")
	}
	if _, err := RegisterWriter(ctx, c, current, owner, writer.AgentPodUID, producer); err != nil {
		t.Fatal(err)
	}
	nowOrder, ok := CurrentOrder(current)
	if !ok || nowOrder.FailureRevision != record.Revision || nowOrder.FailureSequence != 45 || nowOrder.FailureProducer != writer.Producer || nowOrder.Writer.Producer != producer || nowOrder.CompletedSequence != 0 {
		t.Fatalf("startup lost failure history: %+v", nowOrder)
	}
	if AgentObservation(current) != "" || Condition(current).Status != corev1.ConditionFalse {
		t.Fatal("startup changed health or reused the retired producer's observation")
	}
	if err := PatchWatcherObservation(ctx, c, beforeRestart, corev1.ConditionTrue, "HeartbeatTimeout", time.Now(), 101); !apierrors.IsConflict(err) {
		t.Fatalf("accepted a retired writer snapshot: %v", err)
	}
	if err := PatchAgentObservation(ctx, c, current, AgentStorageObservation{Revision: "new-process-failure", Unhealthy: true, Sequence: 2}, 2, time.Now()); err != nil {
		t.Fatal(err)
	}
	newOrder, ok := CurrentOrder(current)
	if !ok || newOrder.FailureSequence != 2 || newOrder.FailureProducer != producer || newOrder.FailureRevision == record.Revision {
		t.Fatalf("new writer compared against retired sequence: %+v", newOrder)
	}
	if err := PatchWatcherObservation(ctx, c, current, corev1.ConditionFalse, "Recovered", time.Now(), 1); err == nil {
		t.Fatal("old completion cleared the new writer failure")
	}

}

type statusPatchCounter struct {
	client.Client
	gets    int
	patches int
}

func (c *statusPatchCounter) Get(
	ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	c.gets++
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *statusPatchCounter) Status() client.SubResourceWriter {
	return &countedStorageStatus{SubResourceWriter: c.Client.Status(), counter: c}
}

type countedStorageStatus struct {
	client.SubResourceWriter
	counter *statusPatchCounter
}

func (s *countedStorageStatus) Patch(ctx context.Context, node client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	s.counter.patches++
	return s.SubResourceWriter.Patch(ctx, node, patch, opts...)
}

func assignTestWriter(node *corev1.Node) ProbeWriter {
	w := ProbeWriter{NodeUID: node.UID, ConfigUID: "config-uid", AgentPodUID: "pod", ClaimUID: "claim", Producer: sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}}
	assignment, _ := json.Marshal(HeartbeatAssignment{NodeUID: node.UID, ConfigUID: w.ConfigUID, AgentPodUID: w.AgentPodUID, ClaimUID: w.ClaimUID, Generation: "first", WatcherPodUID: "watcher"})
	order, _ := json.Marshal(StorageOrder{Writer: w, FailureRevision: "startup"})
	node.Annotations[AssignmentAnnotation] = string(assignment)
	node.Annotations[StorageOrderAnnotation] = string(order)
	return w
}

// PatchCondition preserves other Node fields and rejects a changed resource version.
func PatchCondition(ctx context.Context, c client.Client, node *corev1.Node, status corev1.ConditionStatus, reason, message string, now time.Time) error {
	if old := Condition(node); old != nil && old.Status == status {
		return nil
	}
	return patchStorageState(ctx, c, node, status, reason, message, now, nil)
}
