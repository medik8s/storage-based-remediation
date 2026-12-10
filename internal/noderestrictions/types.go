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

// Package noderecord defines the ownership record stored in the
// sbr.medik8s.io/remediation-owner Node annotation in BlockPerNode mode.
//
// The record names the remediation CR for which SBR added each restriction of
// the Node. Both members are optional:
//
//	{"cordonOwnerUID":"<CR UID>","oosOwnerUID":"<CR UID>"}
//
// A restriction without an owner was not added by SBR, and SBR never removes
// it. A Node without owners has no annotation.
//
// The record only says which restriction a CR can release. Which request is
// active, whether it is accepted, and when OutOfService applies are decided
// from the remediation CR and its status.
//
// An owner and its restriction change together: every writer reads the live
// Node, changes both, and updates the Node with a resourceVersion
// precondition. Cordon, AddOutOfServiceTaint, and Release make the change;
// Writer saves it.
package noderestrictions

import (
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// AnnotationKey is the Node annotation whose value is an encoded Record.
const AnnotationKey = "sbr.medik8s.io/remediation-owner"

var (
	// ErrTaintConflict means the Node has a taint with the key and the effect
	// of the OutOfService taint and another value. The taint stays as it is.
	// The peer reports the conflict and waits.
	ErrTaintConflict = errors.New("the Node has an out-of-service taint with another value")

	// errNoRequestUID means the caller named no remediation CR. An empty UID
	// can own nothing, and it must not match a restriction without an owner.
	errNoRequestUID = errors.New("the remediation CR UID is empty")
)

// outOfServiceTaint is the taint that SBR adds:
// node.kubernetes.io/out-of-service=nodeshutdown:NoExecute.
var outOfServiceTaint = corev1.Taint{
	Key:    corev1.TaintNodeOutOfService,
	Value:  "nodeshutdown",
	Effect: corev1.TaintEffectNoExecute,
}

// Record says which remediation CR owns each restriction that SBR added to
// the Node. An empty UID means that SBR did not add the restriction.
type Record struct {
	// CordonOwnerUID is the UID of the CR for which SBR changed
	// spec.unschedulable from false to true.
	CordonOwnerUID types.UID `json:"cordonOwnerUID,omitempty"`

	// OOSOwnerUID is the UID of the CR for which SBR added the OutOfService
	// taint to spec.taints.
	OOSOwnerUID types.UID `json:"oosOwnerUID,omitempty"`
}
