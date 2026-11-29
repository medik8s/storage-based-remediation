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

// Package noderecord defines the record stored in the
// sbr.medik8s.io/remediation-owner Node annotation in BlockPerNode mode.
//
// The record is the only authority for a requested reboot and for the
// OutOfService work that follows it. Remediation CR status reports the record
// and never authorizes execution.
//
//	Record
//	├── Current               the request of the latest offer; the only one that can act
//	│   ├── (identity)        fixed by the offer
//	│   ├── Execution         reboot phase and boot evidence
//	│   └── Policy            OutOfService policy, deadline, taint confirmation, closure
//	├── Replaced              replaced requests; evidence only
//	├── Restrictions          pre-SBR cordon and taint, and the CRs that still require them
//	├── Budget                autonomous reboot attempts
//	└── CoordinationRevision  fence for the Node update that precedes finalizer removal
//
// Authority follows the structure. Only Current can be accepted or resumed,
// and a peer can apply OutOfService only for Current. Only Restrictions.Holders
// keeps the cordon and the taint. Only Budget limits autonomous reboots.
// Replaced is the part that a retention policy may trim; holders and budget
// history are never dropped to make space.
//
// Every writer decodes the live annotation, changes the fields of its own
// operation, and updates the Node with a resourceVersion precondition. Each
// object keeps the members it does not know, so a build that predates a field
// preserves it.
package noderecord

import (
	"encoding/json"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// AnnotationKey is the Node annotation whose value is an encoded Record.
	AnnotationKey = "sbr.medik8s.io/remediation-owner"

	// SchemaVersion is the layout this build reads and writes. Adding an
	// optional member keeps the version, because older builds preserve unknown
	// members. A new enumeration value, or any other change that an older
	// build must not act on, raises it.
	SchemaVersion = 1
)

// Record is the remediation state of one Node.
type Record struct {
	SchemaVersion int `json:"schemaVersion"`

	// NodeUID is the Node object that the record describes, and the Node of
	// every request and attempt in it. The record never applies to a Node with
	// another UID, even one with the same name.
	NodeUID types.UID `json:"nodeUID"`

	// CoordinationRevision starts at zero and only grows. A peer increments it
	// in the Node update that precedes the removal of a CR finalizer, on every
	// attempt and even when that update releases nothing. No other operation
	// changes it. It does not replace the resourceVersion precondition.
	CoordinationRevision int64 `json:"coordinationRevision"`

	// CurrentRequest is the request of the latest offer, or nil before the first one.
	// It is the only request that the target can accept or resume and the only
	// one that a peer can apply OutOfService for. Only a newer offer replaces
	// it, in the Node update that moves it to Replaced.
	CurrentRequest *RemediationRequest `json:"currentRequest,omitempty"`

	// PreviousRequests holds the replaced requests, oldest offer first. Each one is
	// terminal and closed. They remain to check late boot reports, to report
	// CR status, and to prevent another offer for the same CR.
	PreviousRequests []RemediationRequest `json:"previousRequests,omitempty"`

	Restrictions Restrictions `json:"restrictions"`
	Budget       Budget       `json:"budget"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// RemediationRequest is the entry of one remediation CR. The peer writes it with the first
// offer for that CR. The identity fields never change afterwards: a new CR
// generation, another configuration, or a later boot gives the CR no second
// attempt.
type RemediationRequest struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`

	// UID is the remediation CR UID. It identifies the request.
	UID types.UID `json:"uid"`

	// ConfigUID and VolumeMode identify the SBR configuration of the offer.
	// Another configuration never continues the request.
	ConfigUID  types.UID `json:"configUID"`
	VolumeMode string    `json:"volumeMode"`

	// BeforeBootID is the target boot that the request can reboot. It has the
	// name and value of status.beforeBootID; the design calls it the initial
	// boot ID.
	BeforeBootID string `json:"beforeBootID"`

	Execution Execution `json:"execution"`
	Policy    Policy    `json:"policy"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// Phase is the execution phase of a request.
type Phase string

const (
	// PhaseOffered means a peer saved the request and the target can accept it
	// in the boot named by BeforeBootID.
	PhaseOffered Phase = "Offered"
	// PhaseAccepted means the target committed to the request. It can reboot,
	// or resume, in that boot only. Acceptance is irreversible.
	PhaseAccepted Phase = "Accepted"
	// PhaseCancelled means a peer withdrew an unaccepted offer.
	PhaseCancelled Phase = "Cancelled"
	// PhaseSuperseded means a newer offer replaced the request before it ended.
	PhaseSuperseded Phase = "Superseded"
	// PhaseBootEnded means a peer confirmed that the accepted boot ended.
	PhaseBootEnded Phase = "BootEnded"
)

// Execution is the reboot state of a request. It is independent of the
// OutOfService result in Policy.
type Execution struct {
	// Phase changes only as Phase.CanBecome permits. A peer writes every phase
	// except Accepted, which the target writes.
	Phase Phase `json:"phase"`

	// AcceptedAt is set by the target together with Accepted and kept
	// afterwards, so a Superseded request still shows whether it was accepted.
	AcceptedAt *metav1.Time `json:"acceptedAt,omitempty"`

	// ObservedBootID is a host boot ID that differs from BeforeBootID. The
	// target agent or the reporter writes it after reading this entry through
	// the live API. The first value stays. It authorizes nothing until a peer
	// sets BootObservation.
	ObservedBootID string `json:"observedBootID,omitempty"`

	// BootObservation is the peer's result of checking ObservedBootID against
	// this entry: AcceptedBootEnded for an accepted request, BootObserved for
	// an unaccepted one. It never changes the phase to Accepted.
	BootObservation BootObservation `json:"bootObservation,omitempty"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// nextPhases is the phase machine: every phase and the phases it can change
// to. A newer offer is the only cause of Superseded.
var nextPhases = map[Phase][]Phase{
	PhaseOffered:    {PhaseAccepted, PhaseCancelled, PhaseSuperseded},
	PhaseAccepted:   {PhaseSuperseded, PhaseBootEnded},
	PhaseCancelled:  nil,
	PhaseSuperseded: nil,
	PhaseBootEnded:  nil,
}

// BootObservation is a peer's verdict on an observed boot ID.
type BootObservation string

const (
	// BootObservationAcceptedBootEnded means the boot of an accepted request ended.
	BootObservationAcceptedBootEnded BootObservation = "AcceptedBootEnded"
	// BootObservationBootObserved means the boot of an unaccepted request
	// ended. The cause of the reboot is unknown.
	BootObservationBootObserved BootObservation = "BootObserved"
)

// Policy is the OutOfService state of a request. Only peers write it.
//
// The offer fixes the first four fields. Later acceptance, peer restart, API
// recovery, and configuration changes leave them unchanged. Taint and ClosedAt
// are each set once and are independent:
//
//	Taint == nil, open    pending: a peer can start or retry the taint when the policy permits
//	Taint != nil, open    observing: a peer can check workloads until CleanupDeadline
//	closed                no taint update or check can start for this request again
type Policy struct {
	// OOSTaintPolicy and RebootGracePeriod are the effective configuration
	// values at the offer.
	OOSTaintPolicy    OOSTaintPolicy  `json:"oosTaintPolicy"`
	RebootGracePeriod metav1.Duration `json:"rebootGracePeriod"`

	// OfferedAt is when the first offer was saved. RebootDeadline is OfferedAt
	// plus RebootGracePeriod.
	OfferedAt      metav1.Time `json:"offeredAt"`
	RebootDeadline metav1.Time `json:"rebootDeadline"`

	// Taint is saved by the Node update that confirms the OutOfService taint.
	// Elapsed time alone never sets it.
	Taint *TaintConfirmation `json:"taint,omitempty"`

	// OOSWorkClosedAt is set by NHC stop, CR deletion, replacement by a newer offer,
	// or the end of the cleanup window, before the cleanup result is published.
	// Taint stays: closing removes neither the taint nor the holder.
	OOSWorkClosedAt *metav1.Time `json:"oosWorkClosedAt,omitempty"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// OOSTaintPolicy says when a peer can apply OutOfService. The values are those
// of spec.oosTaintPolicy.
type OOSTaintPolicy string

const (
	// OOSTaintPolicyOnTimeout permits the taint on boot evidence or at RebootDeadline.
	OOSTaintPolicyOnTimeout OOSTaintPolicy = "OnTimeout"
	// OOSTaintPolicyOnReboot permits the taint on boot evidence only.
	OOSTaintPolicyOnReboot OOSTaintPolicy = "OnReboot"
)

// TaintConfirmation records that a peer confirmed the OutOfService taint for a
// request. It does not claim that SBR added the taint; Restrictions.Original
// decides that.
type TaintConfirmation struct {
	// Result is the rule that permitted the taint. The first saved result
	// stays; a late boot report does not change it.
	Result PolicyResult `json:"result"`

	// CleanupStartedAt and CleanupDeadline bound the single window in which
	// peers check remaining workloads and attachments. Retries, restarts, and
	// API interruptions never move them.
	CleanupStartedAt metav1.Time `json:"cleanupStartedAt"`
	CleanupDeadline  metav1.Time `json:"cleanupDeadline"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// PolicyResult is the rule that permitted OutOfService.
type PolicyResult string

const (
	// PolicyResultBootChangeVerified means valid evidence showed that the boot
	// named by the request ended.
	PolicyResultBootChangeVerified PolicyResult = "BootChangeVerified"
	// PolicyResultRebootGraceExpired means RebootDeadline passed under OnTimeout.
	PolicyResultRebootGraceExpired PolicyResult = "RebootGraceExpired"
)

// Restrictions says which CRs still require the cordon and the OutOfService
// taint, and what the Node had before SBR restricted it.
type Restrictions struct {
	// PreSBRState is saved by the update that adds the first holder and cleared
	// by the update that removes the last one. Nil means not captured, which
	// differs from captured as false.
	PreSBRState *OriginalRestrictions `json:"preSBRState,omitempty"`

	// Holders lists the UIDs of the CRs that still require the restrictions.
	// The offer adds a UID; only the release update of that CR removes it.
	// A holder needs no entry in "Current" or "Replaced".
	Holders []types.UID `json:"holders,omitempty"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// OriginalRestrictions is the Node state before the first SBR restriction.
// Releasing the last holder removes only what was false here.
type OriginalRestrictions struct {
	// Unschedulable is spec.unschedulable. A cordon recorded under the
	// sbr.medik8s.io/rejoin-cordon annotation belongs to SBR and is saved as false.
	Unschedulable bool `json:"unschedulable"`

	// OutOfServiceTaint reports whether the
	// node.kubernetes.io/out-of-service=nodeshutdown:NoExecute taint existed.
	OutOfServiceTaint bool `json:"outOfServiceTaint"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// Budget is the autonomous reboot history of the Node. It outlives CRs,
// processes, and configurations. A requested reboot never changes it.
type Budget struct {
	// History says whether Attempts is complete.
	History HistoryState `json:"history"`

	// Attempts lists the known autonomous attempts, oldest first. The attempt
	// ID is the key: a report with a listed ID is not added again.
	Attempts []Attempt `json:"attempts,omitempty"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// HistoryState says how far the listed attempts can be trusted as the whole
// history.
type HistoryState string

const (
	// HistoryKnown means trusted host history backs Attempts, including an
	// empty list.
	HistoryKnown HistoryState = "Known"
	// HistoryUnknown means attempts can be missing. It does not establish an
	// unused allowance, and a listed attempt still counts for its outage.
	HistoryUnknown HistoryState = "Unknown"
)

// Attempt is one autonomous reboot attempt, reported by the local agent or the
// reporter. By itself it cannot offer a request, add a holder, or permit
// OutOfService.
type Attempt struct {
	// ID is the identifier that the agent assigned locally.
	ID string `json:"id"`

	ConfigUID types.UID `json:"configUID"`

	// BeforeBootID is the boot in which the agent chose the reboot.
	BeforeBootID string `json:"beforeBootID"`

	// OutageID identifies the outage period of the attempt. Empty means unknown.
	OutageID string `json:"outageID,omitempty"`

	// Counted reports whether the attempt used the allowance of its outage.
	// Nil means unknown.
	Counted *bool `json:"counted,omitempty"`

	// ObservedBootID is a later host boot ID, read after this entry. It shows
	// that the boot named by BeforeBootID ended.
	ObservedBootID string `json:"observedBootID,omitempty"`

	UnknownFields map[string]json.RawMessage `json:"-"`
}

// New returns the record of a Node that has none: no request, no holder,
// revision zero, and unknown autonomous history.
func New(nodeUID types.UID) *Record {
	return &Record{
		SchemaVersion: SchemaVersion,
		NodeUID:       nodeUID,
		Budget:        Budget{History: HistoryUnknown},
	}
}

// Find returns the entry of the CR with the given UID, or nil.
func (r *Record) Find(uid types.UID) *RemediationRequest {
	if r.CurrentRequest != nil && r.CurrentRequest.UID == uid {
		return r.CurrentRequest
	}
	for i := range r.PreviousRequests {
		if r.PreviousRequests[i].UID == uid {
			return &r.PreviousRequests[i]
		}
	}
	return nil
}

// OOSWorkOpen reports whether a peer can still start or retry the taint, or check
// workloads, for the request.
func (p Policy) OOSWorkOpen() bool { return p.OOSWorkClosedAt == nil }

// Terminal reports whether the phase can no longer change.
func (p Phase) Terminal() bool {
	next, known := nextPhases[p]
	return known && len(next) == 0
}

// CanBecome reports whether a request in phase p can change to next.
func (p Phase) CanBecome(next Phase) bool {
	return slices.Contains(nextPhases[p], next)
}
