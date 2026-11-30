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

package noderecord

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The tests below write records through a real API server, so they cover what
// the Writer saves: the conditional write, the retry after a competing write,
// and the record that the next reader finds.

var (
	envClientset *kubernetes.Clientset
	envStartErr  = errors.New("the test environment did not start")

	envNodeSerial atomic.Int64
)

// envRetry is the retry of the writer under test, unless a test needs another.
var envRetry = Retry{Attempts: 3, Delay: 10 * time.Millisecond, CallTimeout: 5 * time.Second}

func TestMain(m *testing.M) {
	environment := &envtest.Environment{}
	if dir := firstEnvTestBinaryDir(); dir != "" {
		environment.BinaryAssetsDirectory = dir
	}

	started := false
	if cfg, err := environment.Start(); err != nil {
		envStartErr = err
	} else {
		started = true
		envClientset, envStartErr = kubernetes.NewForConfig(cfg)
	}

	code := m.Run()

	if started {
		if err := environment.Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "stop the test environment: %v\n", err)
		}
	}
	os.Exit(code)
}

// firstEnvTestBinaryDir returns the first directory under bin/k8s, so that the
// tests also run from an IDE, as internal/controller/suite_test.go does. An
// empty result leaves the binaries to KUBEBUILDER_ASSETS.
func firstEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}

// envNodes returns the Node client of the test environment, or skips the test
// when the environment is not available.
func envNodes(t *testing.T) typedcorev1.NodeInterface {
	t.Helper()
	if envStartErr != nil || envClientset == nil {
		t.Skipf("envtest is not available: %v", envStartErr)
	}
	return envClientset.CoreV1().Nodes()
}

// newEnvNode creates a Node with a name of its own and deletes it afterwards.
func newEnvNode(t *testing.T, nodes typedcorev1.NodeInterface, meta func(*corev1.Node)) *corev1.Node {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: fmt.Sprintf("sbr-record-%d", envNodeSerial.Add(1)),
	}}
	if meta != nil {
		meta(node)
	}
	created, err := nodes.Create(context.Background(), node, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create Node: %v", err)
	}
	t.Cleanup(func() {
		err := nodes.Delete(context.Background(), created.Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete Node %s: %v", created.Name, err)
		}
	})
	return created
}

// storeAnnotation writes the record annotation with a plain read and update,
// without the Writer under test. An empty value removes it.
func storeAnnotation(t *testing.T, nodes typedcorev1.NodeInterface, name, value string) *corev1.Node {
	t.Helper()
	node, err := nodes.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Node: %v", err)
	}
	if value == "" {
		delete(node.Annotations, AnnotationKey)
	} else {
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[AnnotationKey] = value
	}
	updated, err := nodes.Update(context.Background(), node, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("update Node: %v", err)
	}
	return updated
}

// nodeWithFullRecord creates a Node that holds fullRecord, written for its own
// UID. Its record is at revision 3, with cr-b current and cr-a replaced.
func nodeWithFullRecord(t *testing.T, nodes typedcorev1.NodeInterface) *corev1.Node {
	t.Helper()
	node := newEnvNode(t, nodes, nil)
	return storeAnnotation(t, nodes, node.Name, fullRecordFor(node.UID))
}

func readNode(t *testing.T, nodes typedcorev1.NodeInterface, name string) *corev1.Node {
	t.Helper()
	node, err := nodes.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get Node: %v", err)
	}
	return node
}

// readRecord returns the record that the API server holds for the Node.
func readRecord(t *testing.T, nodes typedcorev1.NodeInterface, name string) *Record {
	t.Helper()
	node := readNode(t, nodes, name)
	record, err := Decode(node.Annotations[AnnotationKey], node.UID)
	if err != nil {
		t.Fatalf("Decode the saved record: %v", err)
	}
	return record
}

// envBumpRevision is the smallest change that writes something.
func envBumpRevision(_ context.Context, _ *corev1.Node, record *Record) error {
	record.CoordinationRevision++
	return nil
}

// replaceCurrent closes the current request as superseded, moves it to the
// replaced ones, and offers uid in its place.
func replaceCurrent(record *Record, uid types.UID, bootID string, at time.Time) {
	if current := record.CurrentRequest; current != nil {
		closed := metav1.NewTime(at)
		previous := *current
		previous.Execution.Phase = PhaseSuperseded
		previous.Policy.OOSWorkClosedAt = &closed
		record.PreviousRequests = append(record.PreviousRequests, previous)
	}
	next := offer(uid, bootID, at)
	record.CurrentRequest = &next
	record.Restrictions.Holders = append(record.Restrictions.Holders, uid)
	if record.Restrictions.PreSBRState == nil {
		record.Restrictions.PreSBRState = &OriginalRestrictions{}
	}
}

// appendAttempt returns a change that adds one attempt to the budget.
func appendAttempt(id string) Change {
	return func(_ context.Context, _ *corev1.Node, record *Record) error {
		record.Budget.Attempts = append(record.Budget.Attempts, Attempt{
			ID: id, ConfigUID: "cfg-1", BeforeBootID: "boot-1",
		})
		return nil
	}
}

// removeHolder drops uid from the holders of the record.
func removeHolder(record *Record, uid types.UID) {
	kept := make([]types.UID, 0, len(record.Restrictions.Holders))
	for _, holder := range record.Restrictions.Holders {
		if holder != uid {
			kept = append(kept, holder)
		}
	}
	if len(kept) == 0 {
		kept = nil
	}
	record.Restrictions.Holders = kept
}

func TestEnvUpdateSavesRecordAndKeepsOtherFields(t *testing.T) {
	nodes := envNodes(t)
	node := newEnvNode(t, nodes, func(n *corev1.Node) {
		n.Annotations = map[string]string{"example.com/other": "keep"}
		n.Labels = map[string]string{"example.com/role": "test"}
	})
	storeAnnotation(t, nodes, node.Name, fullRecordFor(node.UID))
	writer := Writer{Nodes: nodes, Retry: envRetry}

	if err := writer.Update(context.Background(), node.Name, envBumpRevision); err != nil {
		t.Fatalf("Update: %v", err)
	}

	if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != 4 {
		t.Errorf("coordinationRevision = %d, want 4", got)
	}
	saved := readNode(t, nodes, node.Name)
	if got := saved.Annotations["example.com/other"]; got != "keep" {
		t.Errorf("the unrelated annotation = %q, want %q", got, "keep")
	}
	if got := saved.Labels["example.com/role"]; got != "test" {
		t.Errorf("the label = %q, want %q", got, "test")
	}
}

func TestEnvUpdateSavesNodeChangesWithRecord(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	taint := corev1.Taint{
		Key:    "node.kubernetes.io/out-of-service",
		Value:  "nodeshutdown",
		Effect: corev1.TaintEffectNoExecute,
	}
	change := func(_ context.Context, n *corev1.Node, record *Record) error {
		n.Spec.Unschedulable = true
		n.Spec.Taints = append(n.Spec.Taints, taint)
		record.CoordinationRevision++
		return nil
	}

	if err := writer.Update(context.Background(), node.Name, change); err != nil {
		t.Fatalf("Update: %v", err)
	}

	saved := readNode(t, nodes, node.Name)
	if !saved.Spec.Unschedulable {
		t.Error("the Node is not unschedulable")
	}
	found := false
	for _, got := range saved.Spec.Taints {
		if got.Key == taint.Key && got.Value == taint.Value && got.Effect == taint.Effect {
			found = true
		}
	}
	if !found {
		t.Errorf("taints = %v, want %v among them", saved.Spec.Taints, taint)
	}
	if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != 4 {
		t.Errorf("coordinationRevision = %d, want 4", got)
	}
}

func TestEnvUpdateIgnoresStatus(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	change := func(_ context.Context, n *corev1.Node, _ *Record) error {
		n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{
			Type:               "SBRStorageUnhealthy",
			Status:             corev1.ConditionTrue,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
		})
		return nil
	}

	if err := writer.Update(context.Background(), node.Name, change); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("Update = %v, want ErrUnchanged", err)
	}
	if got := readNode(t, nodes, node.Name).ResourceVersion; got != node.ResourceVersion {
		t.Errorf("resourceVersion = %q, want it to stay %q", got, node.ResourceVersion)
	}
}

func TestEnvUpdateLeavesBrokenRecords(t *testing.T) {
	nodes := envNodes(t)
	tests := []struct {
		name       string
		annotation string // empty means no annotation at all
		want       error
	}{
		{name: "no record", want: ErrMissing},
		{name: "not a record", annotation: "not json", want: ErrInvalid},
		{name: "another schema version", annotation: `{"schemaVersion":2,"nodeUID":"node-1"}`, want: ErrUnsupportedSchema},
		{name: "record of another Node", annotation: fullRecord, want: ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := newEnvNode(t, nodes, nil)
			if tt.annotation != "" {
				node = storeAnnotation(t, nodes, node.Name, tt.annotation)
			}
			writer := Writer{Nodes: nodes, Retry: envRetry}

			calls := 0
			change := func(ctx context.Context, n *corev1.Node, record *Record) error {
				calls++
				return envBumpRevision(ctx, n, record)
			}
			if err := writer.Update(context.Background(), node.Name, change); !errors.Is(err, tt.want) {
				t.Fatalf("Update = %v, want %v", err, tt.want)
			}
			if calls != 0 {
				t.Errorf("change ran %d times, want 0", calls)
			}

			saved := readNode(t, nodes, node.Name)
			got, ok := saved.Annotations[AnnotationKey]
			if tt.annotation == "" {
				if ok {
					t.Errorf("the Node gained a record: %s", got)
				}
			} else if got != tt.annotation {
				t.Errorf("the record changed:\n got %s\nwant %s", got, tt.annotation)
			}
			if saved.ResourceVersion != node.ResourceVersion {
				t.Errorf("resourceVersion = %q, want it to stay %q", saved.ResourceVersion, node.ResourceVersion)
			}
		})
	}
}

func TestEnvUpdateNodeNotFound(t *testing.T) {
	nodes := envNodes(t)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	calls := 0
	change := func(ctx context.Context, n *corev1.Node, record *Record) error {
		calls++
		return envBumpRevision(ctx, n, record)
	}

	err := writer.Update(context.Background(), "sbr-record-no-such-node", change)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("Update = %v, want a NotFound error", err)
	}
	if calls != 0 {
		t.Errorf("change ran %d times, want 0", calls)
	}
}

func TestEnvUpdateChangeErrorLeavesNode(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	errChange := errors.New("the change failed")
	change := func(context.Context, *corev1.Node, *Record) error { return errChange }

	if err := writer.Update(context.Background(), node.Name, change); !errors.Is(err, errChange) {
		t.Fatalf("Update = %v, want the error of the change", err)
	}
	saved := readNode(t, nodes, node.Name)
	if saved.ResourceVersion != node.ResourceVersion {
		t.Errorf("resourceVersion = %q, want it to stay %q", saved.ResourceVersion, node.ResourceVersion)
	}
	if got := saved.Annotations[AnnotationKey]; got != fullRecordFor(node.UID) {
		t.Errorf("the record changed:\n%s", got)
	}
}

func TestEnvUpdateRejectsInvalidChange(t *testing.T) {
	nodes := envNodes(t)
	tests := []struct {
		name   string
		change Change
	}{
		{name: "record of another Node", change: func(_ context.Context, _ *corev1.Node, record *Record) error {
			record.NodeUID = "other"
			return nil
		}},
		{name: "lower coordination revision", change: func(_ context.Context, _ *corev1.Node, record *Record) error {
			record.CoordinationRevision--
			return nil
		}},
		{name: "invalid record", change: func(_ context.Context, _ *corev1.Node, record *Record) error {
			record.CurrentRequest.Execution.Phase = PhaseSuperseded
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := nodeWithFullRecord(t, nodes)
			writer := Writer{Nodes: nodes, Retry: envRetry}

			err := writer.Update(context.Background(), node.Name, tt.change)
			if !errors.Is(err, ErrInvalidChange) {
				t.Fatalf("Update = %v, want ErrInvalidChange", err)
			}
			if errors.Is(err, ErrInvalid) {
				t.Errorf("Update = %v, want it not to wrap ErrInvalid, which is about what was read", err)
			}

			saved := readNode(t, nodes, node.Name)
			if saved.ResourceVersion != node.ResourceVersion {
				t.Errorf("resourceVersion = %q, want it to stay %q", saved.ResourceVersion, node.ResourceVersion)
			}
			if got := saved.Annotations[AnnotationKey]; got != fullRecordFor(node.UID) {
				t.Errorf("the record changed:\n%s", got)
			}
		})
	}
}

func TestEnvUpdateRetriesAfterConflict(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	// addLabel is the competing writer: another client that updates the same
	// Node between the read and the write of the Writer.
	addLabel := func() {
		current := readNode(t, nodes, node.Name)
		if current.Labels == nil {
			current.Labels = map[string]string{}
		}
		current.Labels["competing"] = "1"
		if _, err := nodes.Update(context.Background(), current, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("the competing writer failed: %v", err)
		}
	}

	calls := 0
	sawLabel := false
	change := func(_ context.Context, n *corev1.Node, record *Record) error {
		calls++
		if calls == 1 {
			addLabel()
		} else if n.Labels["competing"] == "1" {
			sawLabel = true
		}
		record.CoordinationRevision++
		return nil
	}

	if err := writer.Update(context.Background(), node.Name, change); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if calls != 2 {
		t.Errorf("change ran %d times, want 2", calls)
	}
	if !sawLabel {
		t.Error("the second call did not see the Node of the competing writer")
	}

	saved := readNode(t, nodes, node.Name)
	if got := saved.Labels["competing"]; got != "1" {
		t.Errorf("the competing label = %q, want it kept", got)
	}
	if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != 4 {
		t.Errorf("coordinationRevision = %d, want 4, incremented once", got)
	}
}

func TestEnvUpdateDoesNotReapplyStaleDecision(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)

	// The current request is open: it was offered and not yet accepted.
	offered, err := Decode(fullRecordFor(node.UID), node.UID)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	offered.CurrentRequest.Execution = Execution{Phase: PhaseOffered}
	storeAnnotation(t, nodes, node.Name, mustEncode(t, offered))

	// cancel is the competing writer: it cancels the offer that the change is
	// about to accept.
	cancel := func() {
		current := readNode(t, nodes, node.Name)
		record, err := Decode(current.Annotations[AnnotationKey], current.UID)
		if err != nil {
			t.Fatalf("the competing writer cannot read the record: %v", err)
		}
		record.CurrentRequest.Execution.Phase = PhaseCancelled
		current.Annotations[AnnotationKey] = mustEncode(t, record)
		if _, err := nodes.Update(context.Background(), current, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("the competing writer failed: %v", err)
		}
	}

	errNotAllowed := errors.New("the request can no longer be accepted")
	calls := 0
	accept := func(_ context.Context, _ *corev1.Node, record *Record) error {
		calls++
		if !record.CurrentRequest.Execution.Phase.CanBecome(PhaseAccepted) {
			return errNotAllowed
		}
		if calls == 1 {
			cancel()
		}
		accepted := metav1.NewTime(testBase.Add(5 * time.Second))
		record.CurrentRequest.Execution.Phase = PhaseAccepted
		record.CurrentRequest.Execution.AcceptedAt = &accepted
		return nil
	}

	writer := Writer{Nodes: nodes, Retry: envRetry}
	if err := writer.Update(context.Background(), node.Name, accept); !errors.Is(err, errNotAllowed) {
		t.Fatalf("Update = %v, want the decision to be taken again and refused", err)
	}
	if calls != 2 {
		t.Errorf("change ran %d times, want 2", calls)
	}
	if got := readRecord(t, nodes, node.Name).CurrentRequest.Execution.Phase; got != PhaseCancelled {
		t.Errorf("phase = %q, want %q", got, PhaseCancelled)
	}
}

func TestEnvUpdateGivesUpAfterAttempts(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: Retry{Attempts: 2, Delay: 10 * time.Millisecond, CallTimeout: 5 * time.Second}}

	calls := 0
	change := func(_ context.Context, _ *corev1.Node, record *Record) error {
		calls++
		current := readNode(t, nodes, node.Name)
		if current.Labels == nil {
			current.Labels = map[string]string{}
		}
		current.Labels["competing"] = fmt.Sprintf("%d", calls)
		if _, err := nodes.Update(context.Background(), current, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("the competing writer failed: %v", err)
		}
		record.CoordinationRevision++
		return nil
	}

	if err := writer.Update(context.Background(), node.Name, change); !apierrors.IsConflict(err) {
		t.Fatalf("Update = %v, want a conflict", err)
	}
	if calls != 2 {
		t.Errorf("change ran %d times, want 2", calls)
	}
	if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != 3 {
		t.Errorf("coordinationRevision = %d, want it to stay 3", got)
	}
}

func TestEnvConcurrentUpdatesOneWins(t *testing.T) {
	nodes := envNodes(t)
	node := newEnvNode(t, nodes, nil)
	writer := Writer{Nodes: nodes, Retry: Retry{Attempts: 5, Delay: 10 * time.Millisecond, CallTimeout: 5 * time.Second}}

	if err := writer.Ensure(context.Background(), node.Name); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	errTaken := errors.New("another attempt is already recorded")
	results := make([]error, 2)
	begin := make(chan struct{})
	var group sync.WaitGroup
	for i := range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			change := func(_ context.Context, _ *corev1.Node, record *Record) error {
				if len(record.Budget.Attempts) > 0 {
					return errTaken
				}
				record.Budget.Attempts = append(record.Budget.Attempts, Attempt{
					ID: fmt.Sprintf("attempt-%d", i), ConfigUID: "cfg-1", BeforeBootID: "boot-1",
				})
				return nil
			}
			<-begin
			results[i] = writer.Update(context.Background(), node.Name, change)
		}()
	}
	close(begin)
	group.Wait()

	won, refused := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			won++
		case errors.Is(err, errTaken):
			refused++
		default:
			t.Errorf("Update = %v, want nil or errTaken", err)
		}
	}
	if won != 1 || refused != 1 {
		t.Errorf("%d calls won and %d were refused, want one of each: %v", won, refused, results)
	}
	if got := readRecord(t, nodes, node.Name).Budget.Attempts; len(got) != 1 {
		t.Errorf("the record holds %d attempts, want 1: %v", len(got), got)
	}
}

func TestEnvCoordinationRevisionSurvivesReplacementAndRelease(t *testing.T) {
	nodes := envNodes(t)
	node := nodeWithFullRecord(t, nodes)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	steps := []struct {
		name   string
		change Change
		want   int64
	}{
		{
			name: "a new offer replaces the current request",
			want: 3,
			change: func(_ context.Context, _ *corev1.Node, record *Record) error {
				replaceCurrent(record, "cr-c", "boot-2", testBase)
				return nil
			},
		},
		{
			name: "cr-b releases the restrictions",
			want: 4,
			change: func(_ context.Context, _ *corev1.Node, record *Record) error {
				removeHolder(record, "cr-b")
				record.CoordinationRevision++
				return nil
			},
		},
		{
			name: "cr-a releases the restrictions",
			want: 5,
			change: func(_ context.Context, _ *corev1.Node, record *Record) error {
				removeHolder(record, "cr-a")
				record.CoordinationRevision++
				return nil
			},
		},
		{
			name: "cr-c closes its work and releases the restrictions",
			want: 6,
			change: func(_ context.Context, _ *corev1.Node, record *Record) error {
				closed := metav1.NewTime(testBase.Add(time.Hour))
				record.CurrentRequest.Policy.OOSWorkClosedAt = &closed
				removeHolder(record, "cr-c")
				record.Restrictions.PreSBRState = nil
				record.CoordinationRevision++
				return nil
			},
		},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			if err := writer.Update(context.Background(), node.Name, step.change); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != step.want {
				t.Fatalf("coordinationRevision = %d, want %d", got, step.want)
			}
		})
	}
}

// grownRecord returns the record of fullRecordFor(uid), padded with closed
// requests until its encoding is longer than size.
func grownRecord(t *testing.T, uid types.UID, size int) *Record {
	t.Helper()
	record, err := Decode(fullRecordFor(uid), uid)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	for i := 0; ; i++ {
		if len(mustEncode(t, record)) > size {
			return record
		}
		record.PreviousRequests = append(record.PreviousRequests,
			closedCancelled(types.UID(fmt.Sprintf("pad-%d", i)), testBase))
	}
}

func TestEnvSizeLimits(t *testing.T) {
	nodes := envNodes(t)
	writer := Writer{Nodes: nodes, Retry: envRetry}
	ctx := context.Background()

	// storeGrown gives a new Node a record that is longer than size.
	storeGrown := func(t *testing.T, size int) (*corev1.Node, string) {
		t.Helper()
		node := newEnvNode(t, nodes, nil)
		value := mustEncode(t, grownRecord(t, node.UID, size))
		return storeAnnotation(t, nodes, node.Name, value), value
	}

	t.Run("an offer needs the reserve", func(t *testing.T) {
		node, value := storeGrown(t, MaxSize-OfferReserve)

		change := func(_ context.Context, _ *corev1.Node, record *Record) error {
			replaceCurrent(record, "cr-c", "boot-2", testBase)
			return nil
		}
		if err := writer.Update(ctx, node.Name, change); !errors.Is(err, ErrFull) {
			t.Fatalf("Update = %v, want ErrFull", err)
		}
		if got := readNode(t, nodes, node.Name).Annotations[AnnotationKey]; got != value {
			t.Errorf("the record changed:\n got %s\nwant %s", got, value)
		}
	})

	t.Run("another entry uses the reserve", func(t *testing.T) {
		node, value := storeGrown(t, MaxSize-OfferReserve)

		// The reserve is for offers only, so the attempt must fit.
		preview, err := Decode(value, node.UID)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if err := appendAttempt("attempt-2")(ctx, nil, preview); err != nil {
			t.Fatalf("append an attempt: %v", err)
		}
		if size := len(mustEncode(t, preview)); size > MaxSize {
			t.Fatalf("the record with the new attempt is %d bytes, want at most %d", size, MaxSize)
		}

		if err := writer.Update(ctx, node.Name, appendAttempt("attempt-2")); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if got := readRecord(t, nodes, node.Name).Budget.Attempts; len(got) != 2 {
			t.Errorf("the record holds %d attempts, want 2", len(got))
		}
	})

	t.Run("a full record takes no new entry", func(t *testing.T) {
		node, value := storeGrown(t, MaxSize)

		if err := writer.Update(ctx, node.Name, appendAttempt("attempt-2")); !errors.Is(err, ErrFull) {
			t.Fatalf("Update = %v, want ErrFull", err)
		}
		if got := readNode(t, nodes, node.Name).Annotations[AnnotationKey]; got != value {
			t.Errorf("the record changed:\n got %s\nwant %s", got, value)
		}
	})

	t.Run("a full record still takes a change without a new entry", func(t *testing.T) {
		node, _ := storeGrown(t, MaxSize)

		if err := writer.Update(ctx, node.Name, envBumpRevision); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if got := readRecord(t, nodes, node.Name).CoordinationRevision; got != 4 {
			t.Errorf("coordinationRevision = %d, want 4", got)
		}
	})

	t.Run("the first offer of a new record fits", func(t *testing.T) {
		node := newEnvNode(t, nodes, nil)
		if err := writer.Ensure(ctx, node.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}

		change := func(_ context.Context, _ *corev1.Node, record *Record) error {
			replaceCurrent(record, "cr-a", "boot-1", testBase)
			return nil
		}
		if err := writer.Update(ctx, node.Name, change); err != nil {
			t.Fatalf("Update: %v", err)
		}
		saved := readRecord(t, nodes, node.Name)
		if saved.CurrentRequest == nil || saved.CurrentRequest.UID != "cr-a" {
			t.Errorf("currentRequest = %+v, want the offer of cr-a", saved.CurrentRequest)
		}
	})
}

func TestEnsure(t *testing.T) {
	nodes := envNodes(t)
	writer := Writer{Nodes: nodes, Retry: envRetry}
	ctx := context.Background()

	t.Run("a Node without a record gets one", func(t *testing.T) {
		node := newEnvNode(t, nodes, nil)

		if err := writer.Ensure(ctx, node.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		want := mustEncode(t, New(node.UID))
		if got := readNode(t, nodes, node.Name).Annotations[AnnotationKey]; got != want {
			t.Errorf("the record = %s, want %s", got, want)
		}
	})

	t.Run("a valid record is left alone", func(t *testing.T) {
		node := nodeWithFullRecord(t, nodes)

		if err := writer.Ensure(ctx, node.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		saved := readNode(t, nodes, node.Name)
		if saved.ResourceVersion != node.ResourceVersion {
			t.Errorf("resourceVersion = %q, want it to stay %q", saved.ResourceVersion, node.ResourceVersion)
		}
		if got := saved.Annotations[AnnotationKey]; got != fullRecordFor(node.UID) {
			t.Errorf("the record changed:\n%s", got)
		}
	})

	broken := []struct {
		name       string
		annotation string
		want       error
	}{
		{name: "a broken record is reported", annotation: "not json", want: ErrInvalid},
		{
			name:       "a record of another schema version is reported",
			annotation: `{"schemaVersion":2,"nodeUID":"node-1"}`,
			want:       ErrUnsupportedSchema,
		},
	}
	for _, tt := range broken {
		t.Run(tt.name, func(t *testing.T) {
			node := newEnvNode(t, nodes, nil)
			node = storeAnnotation(t, nodes, node.Name, tt.annotation)

			if err := writer.Ensure(ctx, node.Name); !errors.Is(err, tt.want) {
				t.Fatalf("Ensure = %v, want %v", err, tt.want)
			}
			saved := readNode(t, nodes, node.Name)
			if saved.ResourceVersion != node.ResourceVersion {
				t.Errorf("resourceVersion = %q, want it to stay %q", saved.ResourceVersion, node.ResourceVersion)
			}
			if got := saved.Annotations[AnnotationKey]; got != tt.annotation {
				t.Errorf("the record changed:\n got %s\nwant %s", got, tt.annotation)
			}
		})
	}

	t.Run("the other annotations and labels survive", func(t *testing.T) {
		node := newEnvNode(t, nodes, func(n *corev1.Node) {
			n.Annotations = map[string]string{"example.com/other": "keep"}
			n.Labels = map[string]string{"example.com/role": "test"}
		})

		if err := writer.Ensure(ctx, node.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		saved := readNode(t, nodes, node.Name)
		if got, want := saved.Annotations[AnnotationKey], mustEncode(t, New(node.UID)); got != want {
			t.Errorf("the record = %s, want %s", got, want)
		}
		if got := saved.Annotations["example.com/other"]; got != "keep" {
			t.Errorf("the unrelated annotation = %q, want %q", got, "keep")
		}
		if got := saved.Labels["example.com/role"]; got != "test" {
			t.Errorf("the label = %q, want %q", got, "test")
		}
	})

	t.Run("a Node that is gone", func(t *testing.T) {
		if err := writer.Ensure(ctx, "sbr-record-no-such-node"); !apierrors.IsNotFound(err) {
			t.Fatalf("Ensure = %v, want a NotFound error", err)
		}
	})
}

func TestEnvConcurrentEnsure(t *testing.T) {
	nodes := envNodes(t)
	node := newEnvNode(t, nodes, nil)
	writer := Writer{Nodes: nodes, Retry: envRetry}

	results := make([]error, 2)
	begin := make(chan struct{})
	var group sync.WaitGroup
	for i := range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-begin
			results[i] = writer.Ensure(context.Background(), node.Name)
		}()
	}
	close(begin)
	group.Wait()

	for i, err := range results {
		if err != nil {
			t.Errorf("Ensure of goroutine %d = %v, want nil", i, err)
		}
	}
	want := mustEncode(t, New(node.UID))
	if got := readNode(t, nodes, node.Name).Annotations[AnnotationKey]; got != want {
		t.Errorf("the record = %s, want %s", got, want)
	}
}
