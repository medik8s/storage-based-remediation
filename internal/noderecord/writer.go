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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

const (
	// MaxSize is the size of the encoded record, in bytes, beyond which no
	// request or attempt is added. It is an eighth of the 262144 bytes that
	// Kubernetes allows for all annotations of one object.
	MaxSize = 32 << 10

	// OfferReserve is the part of MaxSize that offers leave free. Offers are
	// refused first, so the budget history still fits after that.
	OfferReserve = MaxSize / 4
)

var (
	// ErrMissing means the Node has no record. Update never creates one. If
	// the Node had a record before, it needs repair.
	ErrMissing = errors.New("node record is missing")

	// ErrFull means the record has no room for the new request or attempt.
	// Nothing is removed to make room.
	ErrFull = errors.New("node record is full")

	// ErrInvalidChange means the change would save a record that is invalid,
	// that describes another Node, or that has a lower coordinationRevision.
	// The record on the Node is intact; the fault is in the change.
	ErrInvalidChange = errors.New("invalid node record change")

	// ErrUnchanged means the change left the Node as it was, so nothing was
	// written.
	ErrUnchanged = errors.New("node record change left the Node unchanged")
)

// NodeClient is the typed Node client of client-go: clientset.CoreV1().Nodes().
// Its calls go to the API server. A cached client has other method signatures
// and does not fit.
type NodeClient interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Node, error)
	Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts metav1.PatchOptions,
		subresources ...string) (*corev1.Node, error)
}

// Retry bounds one Update or Ensure. Each operation sets its own values; the
// context bounds the whole sequence.
type Retry struct {
	// Attempts is how many times the Node is read and the write is tried.
	// A value below one means one.
	Attempts int
	// Delay is the wait after a conflict, before the next read.
	Delay time.Duration
	// CallTimeout limits each API call. Zero leaves only the limit of the
	// context.
	CallTimeout time.Duration
}

// Change alters the Node and its record for one operation. It runs after
// every read, on the Node and the record just read, and it must decide from
// them alone: after a conflict, an earlier decision may no longer be allowed.
// It can read other live objects, such as the remediation CR, through ctx.
//
// Change can alter the metadata and the spec of the Node, so a cordon or a
// taint is saved together with the record. An error from Change leaves the
// Node as it is.
type Change func(ctx context.Context, node *corev1.Node, record *Record) error

// Writer changes the record of a Node. Write the annotation only through it:
// every write it sends is conditional on the resourceVersion that it read.
//
// The target that accepts an offer, for example, has two tries, one second
// between them, two seconds per call, and a context of 30 seconds:
//
//	w := noderecord.Writer{
//		Nodes: clientset.CoreV1().Nodes(),
//		Retry: noderecord.Retry{Attempts: 2, Delay: time.Second, CallTimeout: 2 * time.Second},
//	}
//	err := w.Update(ctx, nodeName, accept)
type Writer struct {
	Nodes NodeClient
	Retry Retry
}

// Update changes the record of the named Node:
//
//  1. Read the Node from the API server.
//  2. Decode its record. A missing or broken record ends the update, and the
//     annotation stays as it is.
//  3. Run change.
//  4. Write the fields that change altered, on the condition that the Node
//     still has the resourceVersion read in step 1.
//  5. On a conflict, start again from step 1, up to Retry.Attempts times.
//
// A nil result means that this call changed the Node. Otherwise Update returns:
//
//   - ErrMissing, ErrInvalid, or ErrUnsupportedSchema for the record it found;
//   - ErrInvalidChange, ErrFull, or ErrUnchanged for what change did;
//   - the error that change returned;
//   - the API error of the read or of the write. Only a conflict is tried
//     again.
//
// Calling Update again is always safe, because it starts from a new read.
func (w Writer) Update(ctx context.Context, nodeName string, change Change) error {
	return w.write(ctx, nodeName, func(ctx context.Context, node *corev1.Node) error {
		value, found := node.Annotations[AnnotationKey]
		if !found {
			return ErrMissing
		}
		before, err := Decode(value, node.UID)
		if err != nil {
			return err
		}
		// change gets its own copy, so before stays as it was read.
		record, err := Decode(value, node.UID)
		if err != nil {
			return err
		}
		if err := change(ctx, node, record); err != nil {
			return err
		}
		encoded, err := encodeChange(before, record)
		if err != nil {
			return err
		}
		//`Encode` might have changed spaces/tabs, so we compare the encoded string with the original one.
		// If they are different, we update the annotation.
		unchanged, err := before.Encode()
		if err != nil {
			return err
		}
		if encoded != unchanged {
			setRecord(node, encoded)
		}
		return nil
	})
}

// Ensure creates the record of a Node that has none, and checks the record of
// a Node that has one. A broken record is reported and stays as it is.
//
// Ensure is the only way to create a record. Call it only for a Node that
// never had one: if a record existed and is now missing, the Node needs
// repair, not a new record.
func (w Writer) Ensure(ctx context.Context, nodeName string) error {
	err := w.write(ctx, nodeName, func(_ context.Context, node *corev1.Node) error {
		if value, found := node.Annotations[AnnotationKey]; found {
			_, err := Decode(value, node.UID)
			return err
		}
		encoded, err := New(node.UID).Encode()
		if err != nil {
			return err
		}
		setRecord(node, encoded)
		return nil
	})
	// A valid record is already there.
	if errors.Is(err, ErrUnchanged) {
		return nil
	}
	return err
}

// encodeChange checks what a change may not do, whatever the operation, and
// returns the encoded record.
func encodeChange(before, after *Record) (string, error) {
	if after.NodeUID != before.NodeUID {
		return "", fmt.Errorf("%w: nodeUID went from %q to %q", ErrInvalidChange, before.NodeUID, after.NodeUID)
	}
	if after.CoordinationRevision < before.CoordinationRevision {
		return "", fmt.Errorf("%w: coordinationRevision went from %d to %d",
			ErrInvalidChange, before.CoordinationRevision, after.CoordinationRevision)
	}
	encoded, err := after.Encode()
	if err != nil {
		// %v, not %w: ErrInvalid is for the record that is on the Node.
		return "", fmt.Errorf("%w: %v", ErrInvalidChange, err)
	}
	if err := checkRoom(before, after, len(encoded)); err != nil {
		return "", err
	}
	return encoded, nil
}

// checkRoom refuses a change that adds an entry to a record without room for
// it. An offer must leave OfferReserve free. An attempt must fit in MaxSize.
//
// A change that adds no entry is never refused. Cancelling, closing, and
// releasing must always succeed, and what they add to existing entries is
// small and bounded.
func checkRoom(before, after *Record, size int) error {
	limit := MaxSize
	switch {
	case isOffer(before, after):
		limit -= OfferReserve
	case entries(after) <= entries(before):
		return nil
	}
	if size > limit {
		return fmt.Errorf("%w: %d bytes with the new entry, the limit is %d", ErrFull, size, limit)
	}
	return nil
}

// isOffer reports whether the change makes another request current.
func isOffer(before, after *Record) bool {
	if after.CurrentRequest == nil {
		return false
	}
	return before.CurrentRequest == nil || before.CurrentRequest.UID != after.CurrentRequest.UID
}

// entries counts the requests and the attempts of a record.
func entries(r *Record) int {
	count := len(r.PreviousRequests) + len(r.Budget.Attempts)
	if r.CurrentRequest != nil {
		count++
	}
	return count
}

func setRecord(node *corev1.Node, encoded string) {
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[AnnotationKey] = encoded
}

// write runs the read, edit, and conditional write sequence, and repeats it
// after a conflict.
func (w Writer) write(ctx context.Context, nodeName string, edit func(context.Context, *corev1.Node) error) error {
	for attempt := 1; ; attempt++ {
		conflict, err := w.try(ctx, nodeName, edit)
		if !conflict || attempt >= w.Retry.Attempts {
			return err
		}
		if err := wait(ctx, w.Retry.Delay); err != nil {
			return fmt.Errorf("write Node %q: %w", nodeName, err)
		}
	}
}

// try runs the sequence once. It reports a conflict only for its own write.
func (w Writer) try(
	ctx context.Context, nodeName string, edit func(context.Context, *corev1.Node) error,
) (conflict bool, err error) {
	// Without a resourceVersion in the options, the API server answers with
	// the latest state of the Node, never with an older one.
	callCtx, cancel := w.callContext(ctx)
	node, err := w.Nodes.Get(callCtx, nodeName, metav1.GetOptions{})
	cancel()
	if err != nil {
		return false, fmt.Errorf("read Node %q: %w", nodeName, err)
	}

	read := node.DeepCopy()
	if err := edit(ctx, node); err != nil {
		return false, err
	}
	patch, err := conditionalPatch(read, node)
	if err != nil {
		return false, err
	}

	callCtx, cancel = w.callContext(ctx)
	_, err = w.Nodes.Patch(callCtx, nodeName, types.StrategicMergePatchType, patch, metav1.PatchOptions{})
	cancel()
	if err != nil {
		return apierrors.IsConflict(err), fmt.Errorf("write Node %q: %w", nodeName, err)
	}
	return false, nil
}

func (w Writer) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if w.Retry.CallTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, w.Retry.CallTimeout)
}

// conditionalPatch returns the patch that turns read into edited. The patch
// names only the fields that differ, so every other field of the Node keeps
// the value it has on the server. The API server applies the patch only while
// the Node still has the resourceVersion of read.
func conditionalPatch(read, edited *corev1.Node) ([]byte, error) {
	if read.ResourceVersion == "" {
		return nil, errors.New("the Node was read without a resourceVersion, so the write cannot be conditional")
	}
	// The precondition is not the caller's to change, and status has its own
	// subresource.
	edited.ResourceVersion = read.ResourceVersion
	edited.Status = read.Status

	was, err := json.Marshal(read)
	if err != nil {
		return nil, err
	}
	is, err := json.Marshal(edited)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(was, is) {
		return nil, ErrUnchanged
	}

	// Without its resourceVersion, the base differs from edited in that field
	// too, so the patch carries it and the API server compares it. Kubernetes
	// patches Node taints the same way.
	base := read.DeepCopy()
	base.ResourceVersion = ""
	baseJSON, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	return strategicpatch.CreateTwoWayMergePatch(baseJSON, is, corev1.Node{})
}

// wait pauses for d, and reports whether ctx ended meanwhile.
func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
	return ctx.Err()
}
