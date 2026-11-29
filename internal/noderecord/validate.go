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
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"
)

var (
	// ErrInvalid means the annotation is not a valid record of this Node. It
	// needs repair. It must not be replaced to let an operation proceed.
	ErrInvalid = errors.New("invalid node record")
)

// Validate checks the rules that hold for every record, whatever operation
// wrote it, and returns all violations wrapped in ErrInvalid. Whether one
// record may follow another is the writer's check, not this one.
//
// Times are compared only for order and only when one writer saved both, so
// the result survives the encoding to whole seconds and tolerates clock
// differences between writers.
func (r *Record) Validate() error {
	c := &checker{}
	c.require(r.SchemaVersion == SchemaVersion, "schemaVersion: must be %d", SchemaVersion)
	c.require(r.NodeUID != "", "nodeUID: required")
	c.require(r.CoordinationRevision >= 0, "coordinationRevision: must not be negative")

	seen := map[types.UID]bool{}
	if req := r.CurrentRequest; req != nil {
		req.validate(c, "currentRequest")
		c.require(req.Execution.Phase != PhaseSuperseded, "currentRequest: Superseded, but no newer offer replaced it")
		c.require(!req.Policy.OOSWorkOpen() || slices.Contains(r.Restrictions.Holders, req.UID),
			"currentRequest: OutOfService work is open, but the request holds no restrictions")
		seen[req.UID] = true
	}
	for i := range r.PreviousRequests {
		q, path := &r.PreviousRequests[i], fmt.Sprintf("previousRequests[%d]", i)
		q.validate(c, path)
		c.require(q.Execution.Phase.Terminal(), "%s: a replaced request must be terminal", path)
		c.require(!q.Policy.OOSWorkOpen(), "%s: a replaced request must be closed", path)
		c.require(!seen[q.UID], "%s.uid: duplicate request", path)
		seen[q.UID] = true
	}

	r.Restrictions.validate(c)
	r.Budget.validate(c)
	return c.err()
}
func (req *RemediationRequest) validate(c *checker, path string) {
	c.require(req.Namespace != "", "%s.namespace: required", path)
	c.require(req.Name != "", "%s.name: required", path)
	c.require(req.UID != "", "%s.uid: required", path)
	c.require(req.ConfigUID != "", "%s.configUID: required", path)
	c.require(req.VolumeMode != "", "%s.volumeMode: required", path)
	c.require(req.BeforeBootID != "", "%s.beforeBootID: required", path)
	req.Execution.validate(c, path+".execution", req.BeforeBootID)
	req.Policy.validate(c, path+".policy")
}

func (e *Execution) validate(c *checker, path, beforeBootID string) {
	// AcceptedAt is set in the update that accepts the request and is
	// never cleared, so each phase allows only some values of it.
	hasAcceptedAtField := e.AcceptedAt != nil
	switch e.Phase {
	// The target has not accepted the request. Only an unaccepted offer
	// can be cancelled.
	case PhaseOffered, PhaseCancelled:
		c.require(!hasAcceptedAtField, "%s.acceptedAt: set, but the phase is %s", path, e.Phase)
	// Both phases follow acceptance.
	case PhaseAccepted, PhaseBootEnded:
		c.require(hasAcceptedAtField, "%s.acceptedAt: required in phase %s", path, e.Phase)
	// A newer offer can replace a request before or after acceptance, so
	// both values are valid.
	case PhaseSuperseded:
	default:
		c.fail("%s.phase: unknown value %q", path, e.Phase)
	}

	// ObservedBootID is empty until a new boot is reported. A reported
	// boot equal to BeforeBootID would show no new boot.
	c.require(e.ObservedBootID == "" || e.ObservedBootID != beforeBootID,
		"%s.observedBootID: must differ from beforeBootID", path)
	// BootObservation is the peer's verdict on ObservedBootID, so it
	// cannot exist without one.
	c.require(e.BootObservation == "" || e.ObservedBootID != "", "%s.bootObservation: requires observedBootID", path)

	switch e.BootObservation {
	// No verdict yet. BootEnded is written together with
	// AcceptedBootEnded, so it cannot appear without it.
	case "":
		c.require(e.Phase != PhaseBootEnded, "%s.bootObservation: BootEnded requires AcceptedBootEnded", path)
	// The boot of an accepted request ended. A report that arrives after a
	// newer offer replaced the request keeps the Superseded phase.
	case BootObservationAcceptedBootEnded:
		c.require(e.Phase == PhaseBootEnded || (e.Phase == PhaseSuperseded && hasAcceptedAtField),
			"%s.bootObservation: AcceptedBootEnded requires BootEnded or an accepted Superseded request", path)
	// The boot of a request that was never accepted ended.
	case BootObservationBootObserved:
		c.require(!hasAcceptedAtField, "%s.bootObservation: BootObserved requires an unaccepted request", path)
	default:
		c.fail("%s.bootObservation: unknown value %q", path, e.BootObservation)
	}
}

func (p *Policy) validate(c *checker, path string) {
	// The offer saves these fields. RebootDeadline is OfferedAt plus
	// RebootGracePeriod, so it cannot precede OfferedAt.
	c.require(p.OOSTaintPolicy == OOSTaintPolicyOnTimeout || p.OOSTaintPolicy == OOSTaintPolicyOnReboot,
		"%s.oosTaintPolicy: unknown value %q", path, p.OOSTaintPolicy)
	c.require(p.RebootGracePeriod.Duration > 0, "%s.rebootGracePeriod: must be positive", path)
	c.require(!p.OfferedAt.IsZero(), "%s.offeredAt: required", path)
	c.require(!p.RebootDeadline.Before(&p.OfferedAt), "%s.rebootDeadline: must not precede offeredAt", path)

	// Taint is nil until a peer confirms the taint.
	t := p.Taint
	if t == nil {
		return
	}
	switch t.Result {
	// Boot evidence permits the taint under both policies, at any time.
	case PolicyResultBootChangeVerified:
	// Only OnTimeout permits the taint when the deadline passes. The
	// window starts when the taint is confirmed, so it cannot start
	// before the deadline.
	case PolicyResultRebootGraceExpired:
		c.require(p.OOSTaintPolicy == OOSTaintPolicyOnTimeout,
			"%s.taint.result: RebootGraceExpired requires OnTimeout", path)
		c.require(!t.CleanupStartedAt.Before(&p.RebootDeadline),
			"%s.taint.result: RebootGraceExpired before rebootDeadline", path)
	default:
		c.fail("%s.taint.result: unknown value %q", path, t.Result)
	}
	// The update that confirms the taint saves the window, and the window
	// cannot end before it starts.
	c.require(!t.CleanupStartedAt.IsZero(), "%s.taint.cleanupStartedAt: required", path)
	c.require(!t.CleanupDeadline.Before(&t.CleanupStartedAt),
		"%s.taint.cleanupDeadline: must not precede cleanupStartedAt", path)
}

func (s *Restrictions) validate(c *checker) {
	// Releasing a CR removes its UID once. A duplicate UID would keep the
	// restrictions after that CR is released.
	seen := map[types.UID]bool{}
	for i, uid := range s.Holders {
		c.require(uid != "" && !seen[uid], "restrictions.holders[%d]: empty or duplicate UID", i)
		seen[uid] = true
	}
	// The update that adds the first holder saves PreSBRState, and the
	// update that removes the last holder clears it.
	c.require((s.PreSBRState != nil) == (len(s.Holders) > 0),
		"restrictions.preSBRState: must be saved exactly while a holder exists")
}

func (b *Budget) validate(c *checker) {
	c.require(b.History == HistoryKnown || b.History == HistoryUnknown, "budget.history: unknown value %q", b.History)
	// The attempt ID is the key: a report with a listed ID is not added
	// again, so each ID appears once.
	seen := map[string]bool{}
	for i := range b.Attempts {
		a, path := &b.Attempts[i], fmt.Sprintf("budget.attempts[%d]", i)
		c.require(a.ID != "" && !seen[a.ID], "%s.id: empty or duplicate", path)
		c.require(a.ConfigUID != "", "%s.configUID: required", path)
		c.require(a.BeforeBootID != "", "%s.beforeBootID: required", path)
		// As in Execution, a reported boot equal to BeforeBootID would
		// show no new boot.
		c.require(a.ObservedBootID == "" || a.ObservedBootID != a.BeforeBootID,
			"%s.observedBootID: must differ from beforeBootID", path)
		seen[a.ID] = true
	}
}

// checker collects violations so that one report names all of them.
type checker struct{ violations []error }

func (c *checker) require(ok bool, format string, args ...any) {
	if !ok {
		c.fail(format, args...)
	}
}

func (c *checker) fail(format string, args ...any) {
	c.violations = append(c.violations, fmt.Errorf(format, args...))
}

func (c *checker) err() error {
	if len(c.violations) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalid, errors.Join(c.violations...))
}
