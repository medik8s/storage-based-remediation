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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The fake below never applies a patch. It shows the call pattern of the
// Writer only; what the Writer actually saves is tested against a real API
// server in writer_envtest_test.go.

const fakeNodeName = "fake-node"

// patchCall is one Patch that the fake received.
type patchCall struct {
	patchType types.PatchType
	body      []byte
}

// fakeNodeClient is a NodeClient that holds one Node and records its calls.
type fakeNodeClient struct {
	mu      sync.Mutex
	node    *corev1.Node
	gets    int
	patches []patchCall

	// getHook and patchHook, when set, replace the result of the call. They
	// receive the number of the call, starting at one.
	getHook   func(ctx context.Context, call int) (*corev1.Node, error)
	patchHook func(ctx context.Context, call int) (*corev1.Node, error)
}

// newFakeNodeClient returns a client whose Node carries testNodeUID and the
// given record annotation. An empty annotation means none at all.
func newFakeNodeClient(resourceVersion, annotation string) *fakeNodeClient {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:            fakeNodeName,
		UID:             testNodeUID,
		ResourceVersion: resourceVersion,
	}}
	if annotation != "" {
		node.Annotations = map[string]string{AnnotationKey: annotation}
	}
	return &fakeNodeClient{node: node}
}

func (f *fakeNodeClient) Get(ctx context.Context, name string, _ metav1.GetOptions) (*corev1.Node, error) {
	f.mu.Lock()
	f.gets++
	call, node, hook := f.gets, f.node, f.getHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, call)
	}
	if node == nil || node.Name != name {
		return nil, apierrors.NewNotFound(corev1.Resource("nodes"), name)
	}
	return node.DeepCopy(), nil
}

func (f *fakeNodeClient) Patch(ctx context.Context, name string, pt types.PatchType, data []byte,
	_ metav1.PatchOptions, _ ...string) (*corev1.Node, error) {
	f.mu.Lock()
	f.patches = append(f.patches, patchCall{patchType: pt, body: append([]byte(nil), data...)})
	call, node, hook := len(f.patches), f.node, f.patchHook
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, call)
	}
	if node == nil || node.Name != name {
		return nil, apierrors.NewNotFound(corev1.Resource("nodes"), name)
	}
	return node.DeepCopy(), nil
}

func (f *fakeNodeClient) getCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets
}

func (f *fakeNodeClient) patchCalls() []patchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]patchCall(nil), f.patches...)
}

// conflictError is the error that a Patch of a stale resourceVersion gives.
func conflictError() error {
	return apierrors.NewConflict(corev1.Resource("nodes"), fakeNodeName, errors.New("the object has been modified"))
}

// countingChange returns a change that increments the revision, and the
// pointer to its call count.
func countingChange() (Change, *int) {
	calls := 0
	return func(_ context.Context, _ *corev1.Node, record *Record) error {
		calls++
		record.CoordinationRevision++
		return nil
	}, &calls
}

func TestUpdatePatchCarriesResourceVersion(t *testing.T) {
	fake := newFakeNodeClient("7", fullRecord)
	writer := Writer{Nodes: fake, Retry: Retry{Attempts: 3}}
	change, calls := countingChange()

	if err := writer.Update(context.Background(), fakeNodeName, change); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if *calls != 1 {
		t.Errorf("change ran %d times, want 1", *calls)
	}

	patches := fake.patchCalls()
	if len(patches) != 1 {
		t.Fatalf("got %d patches, want 1", len(patches))
	}
	if patches[0].patchType != types.StrategicMergePatchType {
		t.Errorf("patch type = %q, want %q", patches[0].patchType, types.StrategicMergePatchType)
	}

	var body struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(patches[0].body, &body); err != nil {
		t.Fatalf("patch body is not JSON: %v\n%s", err, patches[0].body)
	}
	if body.Metadata.ResourceVersion != "7" {
		t.Errorf("patch body = %s, want metadata.resourceVersion \"7\"", patches[0].body)
	}
}

func TestUpdateRetriesOnlyConflicts(t *testing.T) {
	tests := []struct {
		name     string
		apiError func() error
		check    func(error) bool
		want     int
	}{
		{
			name:     "a conflict is read and written again",
			apiError: conflictError,
			check:    apierrors.IsConflict,
			want:     3,
		},
		{
			name:     "another API error ends the update",
			apiError: func() error { return apierrors.NewInternalError(errors.New("boom")) },
			check:    apierrors.IsInternalError,
			want:     1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNodeClient("7", fullRecord)
			fake.patchHook = func(context.Context, int) (*corev1.Node, error) { return nil, tt.apiError() }
			writer := Writer{Nodes: fake, Retry: Retry{Attempts: 3}}
			change, calls := countingChange()

			err := writer.Update(context.Background(), fakeNodeName, change)
			if !tt.check(err) {
				t.Fatalf("Update = %v, want the API error to survive", err)
			}
			if fake.getCount() != tt.want || *calls != tt.want {
				t.Errorf("got %d Gets and %d change calls, want %d of each", fake.getCount(), *calls, tt.want)
			}
			if got := len(fake.patchCalls()); got != tt.want {
				t.Errorf("got %d patches, want %d", got, tt.want)
			}
		})
	}
}

func TestUpdateAttemptsBelowOneMeansOne(t *testing.T) {
	for _, attempts := range []int{0, -1} {
		t.Run(fmt.Sprintf("attempts %d", attempts), func(t *testing.T) {
			fake := newFakeNodeClient("7", fullRecord)
			fake.patchHook = func(context.Context, int) (*corev1.Node, error) { return nil, conflictError() }
			writer := Writer{Nodes: fake, Retry: Retry{Attempts: attempts}}
			change, calls := countingChange()

			if err := writer.Update(context.Background(), fakeNodeName, change); !apierrors.IsConflict(err) {
				t.Fatalf("Update = %v, want a conflict", err)
			}
			if fake.getCount() != 1 || *calls != 1 {
				t.Errorf("got %d Gets and %d change calls, want 1 of each", fake.getCount(), *calls)
			}
		})
	}
}

func TestUpdateWaitsDelayBetweenAttempts(t *testing.T) {
	fake := newFakeNodeClient("7", fullRecord)
	fake.patchHook = func(context.Context, int) (*corev1.Node, error) { return nil, conflictError() }
	writer := Writer{Nodes: fake, Retry: Retry{Attempts: 3, Delay: 50 * time.Millisecond}}
	change, _ := countingChange()

	start := time.Now()
	if err := writer.Update(context.Background(), fakeNodeName, change); !apierrors.IsConflict(err) {
		t.Fatalf("Update = %v, want a conflict", err)
	}
	// Three attempts wait twice.
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Errorf("Update took %v, want at least 100ms of delay", elapsed)
	}
}

func TestUpdateStopsWhenContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fake := newFakeNodeClient("7", fullRecord)
	fake.patchHook = func(_ context.Context, call int) (*corev1.Node, error) {
		if call == 1 {
			cancel()
		}
		return nil, conflictError()
	}
	writer := Writer{Nodes: fake, Retry: Retry{Attempts: 3, Delay: 10 * time.Second}}
	change, _ := countingChange()

	start := time.Now()
	err := writer.Update(ctx, fakeNodeName, change)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Update = %v, want it to wrap context.Canceled", err)
	}
	if elapsed > 5*time.Second {
		t.Errorf("Update waited %v after the context ended", elapsed)
	}
}

func TestUpdateCallTimeout(t *testing.T) {
	fake := newFakeNodeClient("7", fullRecord)
	fake.getHook = func(ctx context.Context, _ int) (*corev1.Node, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	writer := Writer{Nodes: fake, Retry: Retry{Attempts: 1, CallTimeout: 50 * time.Millisecond}}
	change, calls := countingChange()

	if err := writer.Update(context.Background(), fakeNodeName, change); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Update = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if *calls != 0 {
		t.Errorf("change ran %d times, want 0", *calls)
	}
	if got := len(fake.patchCalls()); got != 0 {
		t.Errorf("got %d patches, want none", got)
	}
}

func TestUpdateNoPatchWhenNothingToWrite(t *testing.T) {
	errChange := errors.New("the change failed")
	bump := func(_ context.Context, _ *corev1.Node, record *Record) error {
		record.CoordinationRevision++
		return nil
	}

	tests := []struct {
		name       string
		annotation string
		change     Change
		want       error
		wantCalls  int
	}{
		{
			name:       "the Node has no record",
			annotation: "",
			change:     bump,
			want:       ErrMissing,
		},
		{
			name:       "the record is broken",
			annotation: "not json",
			change:     bump,
			want:       ErrInvalid,
		},
		{
			name:       "the record has another schema version",
			annotation: `{"schemaVersion":2,"nodeUID":"node-1"}`,
			change:     bump,
			want:       ErrUnsupportedSchema,
		},
		{
			name:       "the change fails",
			annotation: fullRecord,
			change:     func(context.Context, *corev1.Node, *Record) error { return errChange },
			want:       errChange,
			wantCalls:  1,
		},
		{
			name:       "the change alters nothing",
			annotation: fullRecord,
			change:     func(context.Context, *corev1.Node, *Record) error { return nil },
			want:       ErrUnchanged,
			wantCalls:  1,
		},
		{
			name:       "the change alters only the status",
			annotation: fullRecord,
			change: func(_ context.Context, node *corev1.Node, _ *Record) error {
				node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
					Type: "SBRFakeCondition", Status: corev1.ConditionTrue,
				})
				return nil
			},
			want:      ErrUnchanged,
			wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNodeClient("7", tt.annotation)
			writer := Writer{Nodes: fake, Retry: Retry{Attempts: 3}}
			calls := 0
			change := func(ctx context.Context, node *corev1.Node, record *Record) error {
				calls++
				return tt.change(ctx, node, record)
			}

			if err := writer.Update(context.Background(), fakeNodeName, change); !errors.Is(err, tt.want) {
				t.Fatalf("Update = %v, want %v", err, tt.want)
			}
			if calls != tt.wantCalls {
				t.Errorf("change ran %d times, want %d", calls, tt.wantCalls)
			}
			if got := len(fake.patchCalls()); got != 0 {
				t.Errorf("got %d patches, want none: %s", got, fake.patchCalls()[0].body)
			}
		})
	}
}
