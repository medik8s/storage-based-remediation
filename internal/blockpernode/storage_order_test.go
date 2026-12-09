package blockpernode

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

func TestStorageOrderLimitsEachProducerSeparately(t *testing.T) {
	a := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	b := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	c := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	order := StorageOrder{FailureRevision: "failure-a", FailureProducer: a, FailureSequence: 45, CompletedProducer: b, CompletedSequence: 40}
	for _, tc := range []struct {
		name              string
		producer          sbdprotocol.Producer
		sequence          uint64
		failure, recovery bool
	}{
		{"failure below", a, 44, false, false},
		{"failure equal", a, 45, true, false},
		{"failure above", a, 46, true, true},
		{"completion below", b, 39, false, false},
		{"completion equal", b, 40, true, true},
		{"unmatched producer", c, 1, true, true},
		{"zero", c, 0, false, false},
		{"invalid producer", sbdprotocol.Producer{}, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := order.Accepts(corev1.ConditionTrue, tc.producer, tc.sequence); got != tc.failure {
				t.Fatalf("failure accepted=%t expected=%t", got, tc.failure)
			}
			if got := order.Accepts(corev1.ConditionFalse, tc.producer, tc.sequence); got != tc.recovery {
				t.Fatalf("recovery accepted=%t expected=%t", got, tc.recovery)
			}
		})
	}
	first := order
	order.record(corev1.ConditionTrue, c, 1, "failure-c")
	if order.FailureRevision != "failure-c" || order.FailureProducer != c || order.FailureSequence != 1 || order.CompletedProducer != first.CompletedProducer || order.CompletedSequence != first.CompletedSequence {
		t.Fatalf("new failure record=%+v", order)
	}
	order.record(corev1.ConditionTrue, c, 1, "duplicate")
	if order.FailureRevision != "failure-c" {
		t.Fatal("identical failure changed the revision")
	}
	order.record(corev1.ConditionTrue, c, 2, "later-c")
	if order.FailureRevision != "later-c" || order.FailureSequence != 2 {
		t.Fatal("later submission did not change the revision")
	}
	order.record(corev1.ConditionFalse, a, 46, "unused")
	if order.FailureRevision != "later-c" || order.FailureProducer != c || order.FailureSequence != 2 || order.CompletedProducer != a || order.CompletedSequence != 46 {
		t.Fatalf("recovery changed failure evidence: %+v", order)
	}
	raw, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 5 {
		t.Fatalf("wire record has %d fields: %s", len(fields), raw)
	}
	for _, field := range []string{"failureRevision", "failureProducer", "failureSequence", "completedProducer", "completedSequence"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("wire record lacks %s", field)
		}
	}
}

func TestCurrentOrderAllowsAbsentReportsAndRejectsMalformedData(t *testing.T) {
	node := &corev1.Node{}
	order, ok := CurrentOrder(node)
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	if !ok || !order.Accepts(corev1.ConditionTrue, producer, 1) || !order.Accepts(corev1.ConditionFalse, producer, 1) {
		t.Fatal("absent saved report rejected first publication")
	}
	for _, raw := range []string{"", "invalid", "[]", "null", `{"failureSequence":45}`, `{"failureSequence":"45"}`, `{"failureProducer":{"bootID":"invalid"}}`} {
		node.ObjectMeta = metav1.ObjectMeta{Annotations: map[string]string{StorageOrderAnnotation: raw}}
		if _, ok := CurrentOrder(node); ok {
			t.Fatalf("malformed order accepted: %q", raw)
		}
	}
}

// TestAgentOrderRecordMatchesWatcherContract passes the record produced by the
// production agent writer through the watcher's parsing and ordering checks.
func TestAgentOrderRecordMatchesWatcherContract(t *testing.T) {
	producer := sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
	written := agentStorageOrder{
		FailureRevision:   "agent-failure",
		FailureProducer:   producer,
		FailureSequence:   5,
		CompletedProducer: producer,
		CompletedSequence: 4,
	}
	raw, err := json.Marshal(written)
	if err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "agent-node",
		Annotations: map[string]string{StorageOrderAnnotation: string(raw)},
	}}
	order, ok := CurrentOrder(node)
	if !ok {
		t.Fatalf("watcher rejected the agent record: %s", raw)
	}
	if order.FailureRevision != written.FailureRevision ||
		order.FailureProducer != producer || order.FailureSequence != 5 ||
		order.CompletedProducer != producer || order.CompletedSequence != 4 {
		t.Fatalf("decoded order = %+v, want %+v", order, written)
	}
	if !order.Accepts(corev1.ConditionTrue, producer, 5) {
		t.Fatal("watcher rejected the same failure sequence")
	}
	if order.Accepts(corev1.ConditionFalse, producer, 5) {
		t.Fatal("watcher accepted recovery at the failure sequence")
	}
	if !order.Accepts(corev1.ConditionFalse, producer, 6) {
		t.Fatal("watcher rejected a later recovery")
	}
}
