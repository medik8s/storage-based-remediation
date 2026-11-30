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
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// testBase is the offer time of the builders below. Every time in these tests
// is a whole second in UTC, like the times of fullRecord.
var testBase = time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)

// offer returns a valid Offered request.
func offer(uid types.UID, bootID string, at time.Time) RemediationRequest {
	return RemediationRequest{
		Namespace: "sbr-system", Name: string(uid), UID: uid,
		ConfigUID: "cfg-1", VolumeMode: "BlockPerNode", BeforeBootID: bootID,
		Execution: Execution{Phase: PhaseOffered},
		Policy: Policy{
			OOSTaintPolicy:    OOSTaintPolicyOnTimeout,
			RebootGracePeriod: metav1.Duration{Duration: time.Minute},
			OfferedAt:         metav1.NewTime(at),
			RebootDeadline:    metav1.NewTime(at.Add(time.Minute)),
		},
	}
}

// closedCancelled returns a request that is valid in PreviousRequests:
// Cancelled, never accepted, with its OutOfService work closed.
func closedCancelled(uid types.UID, at time.Time) RemediationRequest {
	request := offer(uid, "boot-1", at)
	request.Execution = Execution{Phase: PhaseCancelled}
	closed := metav1.NewTime(at.Add(2 * time.Minute))
	request.Policy.OOSWorkClosedAt = &closed
	return request
}

// fullRecordFor returns fullRecord with nodeUID set to uid.
func fullRecordFor(uid types.UID) string {
	return strings.Replace(fullRecord, `"nodeUID": "node-1"`, `"nodeUID": "`+string(uid)+`"`, 1)
}

func TestFind(t *testing.T) {
	record := decodeFull(t)

	if got := record.Find("cr-b"); got != record.CurrentRequest {
		t.Errorf(`Find("cr-b") = %p, want the current request %p`, got, record.CurrentRequest)
	}

	previous := record.Find("cr-a")
	if previous != &record.PreviousRequests[0] {
		t.Fatalf(`Find("cr-a") = %p, want &PreviousRequests[0] %p`, previous, &record.PreviousRequests[0])
	}
	previous.BeforeBootID = "boot-9"
	if got := record.PreviousRequests[0].BeforeBootID; got != "boot-9" {
		t.Errorf("a change through the returned pointer is not in the record, got %q", got)
	}

	if got := record.Find("cr-x"); got != nil {
		t.Errorf(`Find("cr-x") = %+v, want nil`, got)
	}
	if got := New(testNodeUID).Find("x"); got != nil {
		t.Errorf(`New().Find("x") = %+v, want nil`, got)
	}
}

func TestOOSWorkOpen(t *testing.T) {
	closed := metav1.NewTime(testBase)
	tests := []struct {
		name   string
		policy Policy
		want   bool
	}{
		{name: "work is open while the time is nil", policy: Policy{}, want: true},
		{name: "work is closed once the time is set", policy: Policy{OOSWorkClosedAt: &closed}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.policy.OOSWorkOpen(); got != tt.want {
				t.Errorf("OOSWorkOpen() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDecodeMatchesNamesWithoutCase(t *testing.T) {
	value := strings.Replace(fullRecord, `"nodeUID": "node-1"`, `"NodeUID": "node-1"`, 1)

	record, err := Decode(value, testNodeUID)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if record.NodeUID != testNodeUID {
		t.Errorf("NodeUID = %q, want %q", record.NodeUID, testNodeUID)
	}
	for key := range record.UnknownFields {
		if strings.EqualFold(key, "nodeUID") {
			t.Errorf("a known member was kept as unknown: %q", key)
		}
	}
	if encoded := mustEncode(t, record); !strings.Contains(encoded, `"nodeUID":"node-1"`) {
		t.Errorf(`Encode = %s, want it to contain "nodeUID":"node-1"`, encoded)
	}
}

// An unknown member that has the name of a known field is dropped, and the
// field wins. This documents what the code does today; the decision is still
// open and it may become an error instead.
func TestEncodeDropsUnknownMemberNamedLikeAField(t *testing.T) {
	record := decodeFull(t)
	if record.UnknownFields == nil {
		record.UnknownFields = map[string]json.RawMessage{}
	}
	record.UnknownFields["nodeUID"] = json.RawMessage(`"other"`)
	record.UnknownFields["NODEUID"] = json.RawMessage(`"other"`)

	members, ok := tree(t, mustEncode(t, record)).(map[string]any)
	if !ok {
		t.Fatal("Encode did not write a JSON object")
	}
	if got := members["nodeUID"]; got != string(testNodeUID) {
		t.Errorf("nodeUID = %v, want %q", got, testNodeUID)
	}
	if got, ok := members["NODEUID"]; ok {
		t.Errorf("NODEUID was written as %v, want it dropped", got)
	}
}

func TestNestedUnknownFieldsStayNilWhenAllKnown(t *testing.T) {
	record, err := Decode(mustEncode(t, New(testNodeUID)), testNodeUID)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if record.UnknownFields != nil {
		t.Errorf("record.UnknownFields = %v, want nil", record.UnknownFields)
	}
	if record.Restrictions.UnknownFields != nil {
		t.Errorf("restrictions.UnknownFields = %v, want nil", record.Restrictions.UnknownFields)
	}
	if record.Budget.UnknownFields != nil {
		t.Errorf("budget.UnknownFields = %v, want nil", record.Budget.UnknownFields)
	}
}

func TestValidateMoreRules(t *testing.T) {
	at := func(clock string) metav1.Time {
		parsed, err := time.Parse(time.RFC3339, "2026-11-27T"+clock+"Z")
		if err != nil {
			t.Fatal(err)
		}
		return metav1.NewTime(parsed)
	}
	timeAt := func(clock string) *metav1.Time { v := at(clock); return &v }

	tests := []struct {
		name    string
		mutate  func(*Record)
		invalid bool
	}{
		{name: "offer cancelled by a boot change it did not ask for", mutate: func(r *Record) {
			r.CurrentRequest.Execution = Execution{
				Phase: PhaseOffered, ObservedBootID: "boot-3", BootObservation: BootObservationBootObserved,
			}
		}},
		{name: "replaced offer that was never accepted", mutate: func(r *Record) {
			r.PreviousRequests[0].Execution = Execution{Phase: PhaseSuperseded}
		}},
		{name: "taint confirmed before the reboot deadline", mutate: func(r *Record) {
			r.CurrentRequest.Policy.Taint = &TaintConfirmation{
				Result: PolicyResultBootChangeVerified, CleanupStartedAt: at("10:00:30"), CleanupDeadline: at("10:05:30"),
			}
		}},
		{name: "cleanup window of zero length", mutate: func(r *Record) {
			taint := r.PreviousRequests[0].Policy.Taint
			taint.CleanupDeadline = taint.CleanupStartedAt
		}},
		{name: "attempt without an outage and without a verdict", mutate: func(r *Record) {
			r.Budget.Attempts[0].OutageID = ""
			r.Budget.Attempts[0].Counted = nil
		}},
		{name: "known history without attempts", mutate: func(r *Record) {
			r.Budget = Budget{History: HistoryKnown}
		}},
		{name: "two replaced requests", mutate: func(r *Record) {
			r.PreviousRequests = append(r.PreviousRequests, closedCancelled("cr-0", testBase))
		}},

		{name: "another schema version", invalid: true, mutate: func(r *Record) { r.SchemaVersion = 2 }},
		{name: "record of no Node", invalid: true, mutate: func(r *Record) { r.NodeUID = "" }},
		{name: "request without a namespace", invalid: true, mutate: func(r *Record) { r.CurrentRequest.Namespace = "" }},
		{name: "request without a name", invalid: true, mutate: func(r *Record) { r.CurrentRequest.Name = "" }},
		// An empty UID also leaves the open request out of the holders.
		{name: "request without a UID", invalid: true, mutate: func(r *Record) { r.CurrentRequest.UID = "" }},
		{name: "request without a config", invalid: true, mutate: func(r *Record) { r.CurrentRequest.ConfigUID = "" }},
		{name: "request without a volume mode", invalid: true, mutate: func(r *Record) { r.CurrentRequest.VolumeMode = "" }},
		{name: "offer with an acceptance time", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.Phase = PhaseOffered
		}},
		{name: "unknown boot observation", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution.BootObservation = "Rebooted"
		}},
		{name: "AcceptedBootEnded for a request that was never accepted", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution = Execution{
				Phase: PhaseSuperseded, ObservedBootID: "boot-2", BootObservation: BootObservationAcceptedBootEnded,
			}
		}},
		{name: "BootObserved for a superseded request that was accepted", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution = Execution{
				Phase: PhaseSuperseded, AcceptedAt: timeAt("09:00:05"),
				ObservedBootID: "boot-2", BootObservation: BootObservationBootObserved,
			}
		}},
		{name: "unknown taint result", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Policy.Taint.Result = "Manual"
		}},
		{name: "taint without a cleanup start", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Policy.Taint.CleanupStartedAt = metav1.Time{}
		}},
		{name: "request without an offer time", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Policy.OfferedAt = metav1.Time{}
		}},
		{name: "duplicate request among the replaced ones", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests = append(r.PreviousRequests, r.PreviousRequests[0])
		}},
		{name: "holder without a UID", invalid: true, mutate: func(r *Record) {
			r.Restrictions.Holders = append(r.Restrictions.Holders, "")
		}},
		{name: "attempt without an ID", invalid: true, mutate: func(r *Record) { r.Budget.Attempts[0].ID = "" }},
		{name: "attempt without a config", invalid: true, mutate: func(r *Record) { r.Budget.Attempts[0].ConfigUID = "" }},
		{name: "attempt without a boot ID", invalid: true, mutate: func(r *Record) { r.Budget.Attempts[0].BeforeBootID = "" }},
		{name: "unknown history", invalid: true, mutate: func(r *Record) { r.Budget.History = "Partial" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			record := decodeFull(t)
			tt.mutate(record)
			value, err := record.Encode()
			if tt.invalid {
				if !errors.Is(err, ErrInvalid) || value != "" {
					t.Fatalf("Encode = %q, %v; want ErrInvalid", value, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if _, err := Decode(value, testNodeUID); err != nil {
				t.Errorf("Decode rejects what Encode wrote: %v", err)
			}
		})
	}
}

func TestValidateReportsAllViolations(t *testing.T) {
	record := decodeFull(t)
	record.CoordinationRevision = -1
	record.CurrentRequest.BeforeBootID = ""

	err := record.Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("Validate = %v, want ErrInvalid", err)
	}
	for _, want := range []string{"coordinationRevision", "currentRequest.beforeBootID"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate = %q, want it to report %q", err, want)
		}
	}
}

func TestValidatePathsUseJSONNames(t *testing.T) {
	record := decodeFull(t)
	record.CurrentRequest.BeforeBootID = ""
	record.PreviousRequests[0].Namespace = ""
	record.Restrictions.PreSBRState = nil

	err := record.Validate()
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("Validate = %v, want ErrInvalid", err)
	}
	for _, want := range []string{"currentRequest.", "previousRequests[0].", "restrictions.preSBRState"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Validate = %q, want it to report a path that contains %q", err, want)
		}
	}
}

func TestDecodeRejectsMore(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  error
	}{
		{"null", `null`, ErrInvalid},
		{"schema version is a string", `{"schemaVersion":"1"}`, ErrInvalid},
		{"schema version zero", `{"schemaVersion":0,"nodeUID":"node-1"}`, ErrUnsupportedSchema},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if record, err := Decode(tt.value, testNodeUID); !errors.Is(err, tt.want) || record != nil {
				t.Errorf("Decode = %v, %v; want nil, %v", record, err, tt.want)
			}
		})
	}
}
