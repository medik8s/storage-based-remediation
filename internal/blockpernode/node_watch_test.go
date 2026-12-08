package blockpernode

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestOwnNodeStoreReturnsCopyAndClears(t *testing.T) {
	store := &OwnNodeStore{}
	if store.Current() != nil {
		t.Fatal("empty store returned a Node")
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: testLogicNode}}
	store.set(node)
	current := store.Current()
	if current == nil || current.Name != testLogicNode {
		t.Fatalf("stored Node = %+v", current)
	}
	current.Name = "mutated"
	if store.Current().Name != testLogicNode {
		t.Fatal("store exposed its Node without a copy")
	}
	store.set(nil)
	if store.Current() != nil {
		t.Fatal("cleared store returned a Node")
	}
}

func TestNodeObservationChanged(t *testing.T) {
	base := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "node", UID: "uid", Annotations: map[string]string{},
	}}
	if nodeObservationChanged(base, base.DeepCopy()) {
		t.Fatal("identical Node reported as a relevant change")
	}
	ready := base.DeepCopy()
	ready.Status.Conditions = []corev1.NodeCondition{{
		Type: corev1.NodeReady, Status: corev1.ConditionTrue,
	}}
	if nodeObservationChanged(base, ready) {
		t.Fatal("unrelated kubelet condition reported as a relevant change")
	}
	storage := base.DeepCopy()
	storage.Status.Conditions = []corev1.NodeCondition{{
		Type: StorageCondition, Status: corev1.ConditionTrue,
	}}
	if !nodeObservationChanged(base, storage) {
		t.Fatal("storage condition change was not reported")
	}
	order := base.DeepCopy()
	order.Annotations[StorageOrderAnnotation] = `{"failureRevision":"rev"}`
	if !nodeObservationChanged(base, order) {
		t.Fatal("storage order change was not reported")
	}
	observation := base.DeepCopy()
	observation.Annotations[AgentObservationAnnotation] = `{"revision":"rev"}`
	if !nodeObservationChanged(base, observation) {
		t.Fatal("agent observation change was not reported")
	}
	replaced := base.DeepCopy()
	replaced.UID = "other-uid"
	if !nodeObservationChanged(base, replaced) {
		t.Fatal("Node UID replacement was not reported")
	}
}

func TestWatchOwnNodeRequiresWatchClient(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	store := &OwnNodeStore{}
	if err := WatchOwnNode(ctx, struct{ client.Client }{Client: c}, "node", store, func() {}); err == nil {
		t.Fatal("WatchOwnNode accepted a client without watch support")
	}
}

func TestWatchOwnNodeDeliversRelevantUpdates(t *testing.T) {
	ctx, c, stop := startWriterTestEnv(t)
	defer stop()
	node := createReadyNode(t, ctx, c, "watched-node")
	store := &OwnNodeStore{}
	changed := make(chan struct{}, 10)
	onChange := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	if err := WatchOwnNode(ctx, c, node.Name, store, onChange); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("initial Node notification was not delivered")
	}
	waitForNode(t, store, func(n *corev1.Node) bool { return n != nil && n.Name == "watched-node" })

	live := getNode(t, ctx, c, node.Name)
	live.Status.Conditions[0].Message = "unrelated update"
	if err := c.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
		t.Fatal("unrelated Node update triggered a publication")
	case <-time.After(300 * time.Millisecond):
	}

	live = getNode(t, ctx, c, node.Name)
	live.Status.Conditions = append(live.Status.Conditions, corev1.NodeCondition{
		Type: StorageCondition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
	})
	if err := c.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("storage condition change did not trigger a publication")
	}
	waitForNode(t, store, func(node *corev1.Node) bool {
		condition := Condition(node)
		return condition != nil && condition.Status == corev1.ConditionTrue
	})
}

func waitForNode(t *testing.T, store *OwnNodeStore, predicate func(*corev1.Node) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if predicate(store.Current()) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("own Node store did not reach the expected state: %+v", store.Current())
}
