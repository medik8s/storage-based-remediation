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

package noderestrictions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

var (
	// ErrNodeReplaced means the Node that has the name now is not the Node of
	// the request: its UID differs. Its record and its restrictions belong to
	// other requests, so nothing in it was changed.
	ErrNodeReplaced = errors.New("the Node has another UID")

	// errNoNodeUID means the caller named no Node UID. Without it, no live
	// Node can be taken as the Node of the request.
	errNoNodeUID = errors.New("the Node UID of the request is empty")
)

// NodeClient is the typed Node client of client-go: clientset.CoreV1().Nodes().
// Its calls go to the API server. A cached client has other method signatures
// and does not fit.
type NodeClient interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Node, error)
	Patch(ctx context.Context, name string, pt types.PatchType, data []byte, opts metav1.PatchOptions,
		subresources ...string) (*corev1.Node, error)
}

// Retry bounds one operation. Each operation sets its own values; the context
// bounds the whole sequence.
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

// Eligible confirms that the request can still act. It runs after every read,
// before the change, so after a conflict it decides again from fresh data. It
// can read other live objects, such as the remediation CR, through ctx.
//
// Eligible gets copies of the Node and of its record just read; changing them
// has no effect. An error from Eligible ends the operation, leaves the Node as
// it is, and is returned unchanged. A nil Eligible allows every attempt.
type Eligible func(ctx context.Context, node *corev1.Node, record Record) error

// Writer changes the restrictions that SBR adds to a Node for a remediation
// CR, together with their owners in the record. Change them only through it:
// every write it sends is conditional on the resourceVersion that it read.
//
// Each operation runs this sequence:
//
//  1. Read the Node from the API server.
//  2. Compare its UID with nodeUID, the UID saved for the request. A Node
//     with another UID ends the operation.
//  3. Decode its record. A Node without the annotation has an empty record.
//     A value that cannot be read ends the operation, and stays as it is.
//  4. Run check.
//  5. Change the restriction and its owner.
//  6. Write the fields that changed, on the condition that the Node still
//     has the resourceVersion read in step 1. An empty record removes the
//     annotation. If nothing changed, nothing is written.
//  7. On a conflict, start again from step 1, up to Retry.Attempts times.
//
// A nil result means that the live Node is as the operation left it: either
// this call wrote it, or the Node read in step 1 was already so. An unchanged
// Node is therefore enough to confirm that a CR owns no restriction.
// Otherwise an operation returns:
//
//   - ErrNodeReplaced or ErrInvalid for the Node it found;
//   - ErrTaintConflict from AddOutOfServiceTaint;
//   - the error that check returned;
//   - the API error of the read or of the write. Only a conflict is tried
//     again. A NotFound error of the read means that the Node is gone.
//
// Calling an operation again is always safe, because it starts from a new
// read.
//
// A peer that cordons the Node for a CR, for example:
//
//	w := noderecord.Writer{
//		Nodes: clientset.CoreV1().Nodes(),
//		Retry: noderecord.Retry{Attempts: 3, Delay: time.Second, CallTimeout: 2 * time.Second},
//	}
//	err := w.Cordon(ctx, nodeName, nodeUID, crUID, checkRequestCanAct)
type Writer struct {
	Nodes NodeClient
	Retry Retry
}

// Cordon makes the Node unschedulable for the CR with UID crUID. The CR
// becomes the owner only when Cordon changes spec.unschedulable from false to
// true. A Node that is already unschedulable keeps its cordon as it is, with
// its owner or without one: SBR did not add that cordon for this CR.
func (w Writer) Cordon(ctx context.Context, nodeName string, nodeUID, crUID types.UID, check Eligible) error {
	return w.update(ctx, nodeName, nodeUID, crUID, check, (*Record).cordon)
}

// AddOutOfServiceTaint adds the OutOfService taint for the CR with UID crUID,
// and the CR becomes its owner. A Node that already has the exact taint keeps
// it as it is, with its owner or without one. A taint with the same key and
// effect and another value also stays, and ErrTaintConflict is returned.
func (w Writer) AddOutOfServiceTaint(ctx context.Context, nodeName string, nodeUID, crUID types.UID,
	check Eligible) error {
	return w.update(ctx, nodeName, nodeUID, crUID, check, (*Record).addOutOfServiceTaint)
}

// Release removes the restrictions that the CR with UID crUID owns, and their
// owners, in one write. The cordon is removed when cordonOwnerUID matches. The
// taint is removed when oosOwnerUID matches and the Node still has the exact
// taint; a taint that changed since stays, and only its owner is removed.
//
// A restriction without an owner and a restriction of another CR stay as they
// are, so a Release that arrives late cannot remove what a newer CR owns.
func (w Writer) Release(ctx context.Context, nodeName string, nodeUID, crUID types.UID, check Eligible) error {
	return w.update(ctx, nodeName, nodeUID, crUID, check, (*Record).release)
}

// update runs one operation: apply changes the Node and its record for the
// CR with UID crUID.
func (w Writer) update(ctx context.Context, nodeName string, nodeUID, crUID types.UID, check Eligible,
	apply func(*Record, *corev1.Node, types.UID) error) error {
	if nodeUID == "" {
		return errNoNodeUID
	}
	if crUID == "" {
		return errNoRequestUID
	}
	return w.write(ctx, nodeName, func(ctx context.Context, node *corev1.Node) error {
		if node.UID != nodeUID {
			return fmt.Errorf("%w: Node %q has UID %q, not %q", ErrNodeReplaced, nodeName, node.UID, nodeUID)
		}
		record := &Record{}
		if value, found := node.Annotations[AnnotationKey]; found {
			var err error
			if record, err = Decode(value); err != nil {
				return err
			}
		}
		if check != nil {
			if err := check(ctx, node.DeepCopy(), *record); err != nil {
				return err
			}
		}
		before := *record
		if err := apply(record, node, crUID); err != nil {
			return err
		}
		// An unchanged record keeps the annotation as it was read, unless the
		// annotation is empty: a Node without owners carries no annotation.
		_, found := node.Annotations[AnnotationKey]
		if *record == before && !(record.empty() && found) {
			return nil
		}
		return setRecord(node, record)
	})
}

// cordon makes the Node unschedulable and makes crUID the owner, unless the
// Node is already unschedulable.
func (r *Record) cordon(node *corev1.Node, crUID types.UID) error {
	if node.Spec.Unschedulable {
		return nil
	}
	node.Spec.Unschedulable = true
	r.CordonOwnerUID = crUID
	return nil
}

// addOutOfServiceTaint adds the exact taint and makes crUID its owner, unless
// the Node already has a taint with its key and effect.
func (r *Record) addOutOfServiceTaint(node *corev1.Node, crUID types.UID) error {
	for _, taint := range node.Spec.Taints {
		if taint.Key != outOfServiceTaint.Key || taint.Effect != outOfServiceTaint.Effect {
			continue
		}
		if taint.Value != outOfServiceTaint.Value {
			return fmt.Errorf("%w: %q, not %q", ErrTaintConflict, taint.Value, outOfServiceTaint.Value)
		}
		return nil
	}
	node.Spec.Taints = append(node.Spec.Taints, outOfServiceTaint)
	r.OOSOwnerUID = crUID
	return nil
}

// release removes the restrictions that crUID owns, and their owners.
func (r *Record) release(node *corev1.Node, crUID types.UID) error {
	if r.CordonOwnerUID == crUID {
		node.Spec.Unschedulable = false
		r.CordonOwnerUID = ""
	}
	if r.OOSOwnerUID == crUID {
		node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, isOutOfServiceTaint)
		r.OOSOwnerUID = ""
	}
	return nil
}

// isOutOfServiceTaint reports whether the taint has the key, the value, and
// the effect of the taint that SBR adds.
func isOutOfServiceTaint(taint corev1.Taint) bool {
	return taint.Key == outOfServiceTaint.Key &&
		taint.Value == outOfServiceTaint.Value &&
		taint.Effect == outOfServiceTaint.Effect
}

// empty reports whether no restriction has an owner.
func (r *Record) empty() bool {
	return *r == Record{}
}

// setRecord stores the record in the annotation. A Node without owners
// carries no annotation.
func setRecord(node *corev1.Node, record *Record) error {
	if record.empty() {
		delete(node.Annotations, AnnotationKey)
		return nil
	}
	encoded, err := record.Encode()
	if err != nil {
		return err
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[AnnotationKey] = encoded
	return nil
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
	// Nothing to write: the Node just read is already as the edit left it.
	if patch == nil {
		return false, nil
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

// conditionalPatch returns the patch that turns read into edited, or nil when
// the two do not differ. The patch names only the fields that differ, so
// every other field of the Node keeps the value it has on the server. The API
// server applies the patch only while the Node still has the resourceVersion
// of read.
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
		return nil, nil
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
