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
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const testNodeUID types.UID = "node-1"

// fullRecord is a valid record that uses every object of the schema. Request
// cr-a was accepted in boot-1, its boot ended, and a peer confirmed the taint.
// A later offer for cr-b replaced it and was accepted in boot-2. Every object
// also carries a member that this build does not know.
const fullRecord = `{
  "schemaVersion": 1,
  "nodeUID": "node-1",
  "coordinationRevision": 3,
  "currentRequest": {
    "namespace": "sbr-system", "name": "worker-1", "uid": "cr-b",
    "configUID": "cfg-1", "volumeMode": "BlockPerNode", "beforeBootID": "boot-2",
    "execution": {"phase": "Accepted", "acceptedAt": "2026-11-27T10:00:05Z", "future": 1},
    "policy": {
      "oosTaintPolicy": "OnTimeout", "rebootGracePeriod": "1m0s",
      "offeredAt": "2026-11-27T10:00:00Z", "rebootDeadline": "2026-11-27T10:01:00Z", "future": [2]
    },
    "future": "3"
  },
  "previousRequests": [{
    "namespace": "sbr-system", "name": "worker-1", "uid": "cr-a",
    "configUID": "cfg-1", "volumeMode": "BlockPerNode", "beforeBootID": "boot-1",
    "execution": {
      "phase": "BootEnded", "acceptedAt": "2026-11-27T09:00:05Z",
      "observedBootID": "boot-2", "bootObservation": "AcceptedBootEnded"
    },
    "policy": {
      "oosTaintPolicy": "OnReboot", "rebootGracePeriod": "1m0s",
      "offeredAt": "2026-11-27T09:00:00Z", "rebootDeadline": "2026-11-27T09:01:00Z",
      "taint": {
        "result": "BootChangeVerified",
        "cleanupStartedAt": "2026-11-27T09:00:40Z", "cleanupDeadline": "2026-11-27T09:05:40Z", "future": {"a": 4}
      },
      "oosWorkClosedAt": "2026-11-27T10:00:00Z"
    }
  }],
  "restrictions": {
    "preSBRState": {"unschedulable": false, "outOfServiceTaint": true, "future": 5},
    "holders": ["cr-a", "cr-b"],
    "future": 6
  },
  "budget": {
    "history": "Known",
    "attempts": [{
      "id": "attempt-1", "configUID": "cfg-1", "beforeBootID": "boot-0",
      "outageID": "outage-1", "counted": true, "observedBootID": "boot-1", "future": 7
    }],
    "future": 8
  },
  "future": null
}`

func decodeFull(t *testing.T) *Record {
	t.Helper()
	record, err := Decode(fullRecord, testNodeUID)
	if err != nil {
		t.Fatalf("Decode(fullRecord): %v", err)
	}
	return record
}

func mustEncode(t *testing.T, record *Record) string {
	t.Helper()
	value, err := record.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return value
}

func tree(t *testing.T, value string) any {
	t.Helper()
	var out any
	if err := json.Unmarshal([]byte(value), &out); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, value)
	}
	return out
}

// schemaTypes returns every struct type of this package that a Record contains.
func schemaTypes() []reflect.Type {
	var found []reflect.Type
	seen := map[reflect.Type]bool{}
	var visit func(reflect.Type)
	visit = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || t.PkgPath() != reflect.TypeFor[Record]().PkgPath() || seen[t] {
			return
		}
		seen[t] = true
		found = append(found, t)
		for i := range t.NumField() {
			visit(t.Field(i).Type)
		}
	}
	visit(reflect.TypeFor[Record]())
	return found
}

func TestRoundTripKeepsUnknownMembers(t *testing.T) {
	got := mustEncode(t, decodeFull(t))
	if !reflect.DeepEqual(tree(t, got), tree(t, fullRecord)) {
		t.Errorf("round trip changed the record:\n got %s\nwant %s", got, fullRecord)
	}
}

// A new schema type must keep unknown members and must appear in fullRecord,
// or the round trip above does not cover it.
func TestEverySchemaTypeKeepsUnknownMembers(t *testing.T) {
	schema := schemaTypes()
	for _, typ := range schema {
		field, ok := typ.FieldByName("UnknownFields")
		if !ok || field.Tag.Get("json") != "-" {
			t.Errorf(`%s: needs an UnknownFields field tagged json:"-"`, typ.Name())
		}
		if !typ.Implements(reflect.TypeFor[json.Marshaler]()) ||
			!reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()) {
			t.Errorf("%s: needs MarshalJSON and UnmarshalJSON", typ.Name())
		}
	}
	if marked := strings.Count(fullRecord, `"future"`); marked != len(schema) {
		t.Errorf("fullRecord marks %d objects, the schema has %d types", marked, len(schema))
	}
}

func TestUnknownMembersFollowTheirEntry(t *testing.T) {
	record := decodeFull(t)
	newer := Attempt{ID: "attempt-0", ConfigUID: "cfg-1", BeforeBootID: "boot-x"}
	record.Budget.Attempts = append([]Attempt{newer}, record.Budget.Attempts...)

	again, err := Decode(mustEncode(t, record), testNodeUID)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got := again.Budget.Attempts[0].UnknownFields; got != nil {
		t.Errorf("attempt-0 gained unknown members: %v", got)
	}
	if got := string(again.Budget.Attempts[1].UnknownFields["future"]); got != "7" {
		t.Errorf("attempt-1 lost its unknown member, got %q", got)
	}
}

func TestDecodeRejects(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  error
	}{
		{"empty value", ``, ErrInvalid},
		{"not an object", `[]`, ErrInvalid},
		{"missing schema version", `{"nodeUID":"node-1"}`, ErrInvalid},
		{"newer schema version", `{"schemaVersion":2,"nodeUID":"node-1"}`, ErrUnsupportedSchema},
		{"newer schema is not interpreted", `{"schemaVersion":2,"nodeUID":7,"currentRequest":"moved"}`, ErrUnsupportedSchema},
		{"wrong member type", `{"schemaVersion":1,"nodeUID":"node-1","budget":"Unknown"}`, ErrInvalid},
		{"record of another Node", `{"schemaVersion":1,"nodeUID":"node-0","budget":{"history":"Unknown"}}`, ErrInvalid},
		{"missing history", `{"schemaVersion":1,"nodeUID":"node-1"}`, ErrInvalid},
		{"unknown phase", strings.Replace(fullRecord, `"phase": "Accepted"`, `"phase": "Rebooting"`, 1), ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if record, err := Decode(tt.value, testNodeUID); !errors.Is(err, tt.want) || record != nil {
				t.Errorf("Decode = %v, %v; want nil, %v", record, err, tt.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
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
		{name: "full record", mutate: func(*Record) {}},
		{name: "no request, no holder", mutate: func(r *Record) { *r = *New(testNodeUID) }},
		{name: "released current request stays as evidence", mutate: func(r *Record) {
			r.CurrentRequest.Policy.OOSWorkClosedAt = timeAt("10:02:00")
			r.Restrictions.Holders = []types.UID{"cr-a"}
		}},
		{name: "holder without an entry", mutate: func(r *Record) { r.PreviousRequests = nil }},
		{name: "unaccepted offer cancelled after a boot change", mutate: func(r *Record) {
			r.CurrentRequest.Execution = Execution{
				Phase: PhaseCancelled, ObservedBootID: "boot-3", BootObservation: BootObservationBootObserved,
			}
		}},
		{name: "superseded request with late evidence", mutate: func(r *Record) {
			r.PreviousRequests[0].Execution.Phase = PhaseSuperseded
		}},
		{name: "taint at the reboot deadline", mutate: func(r *Record) {
			r.CurrentRequest.Policy.Taint = &TaintConfirmation{
				Result: PolicyResultRebootGraceExpired, CleanupStartedAt: at("10:01:00"), CleanupDeadline: at("10:06:00"),
			}
		}},

		{name: "negative revision", invalid: true, mutate: func(r *Record) { r.CoordinationRevision = -1 }},
		{name: "current is superseded", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.Phase = PhaseSuperseded
		}},
		{name: "open request is not a holder", invalid: true, mutate: func(r *Record) {
			r.Restrictions.Holders = []types.UID{"cr-a"}
		}},
		{name: "replaced request is not terminal", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution = Execution{Phase: PhaseAccepted, AcceptedAt: timeAt("09:00:05")}
		}},
		{name: "replaced request is open", invalid: true, mutate: func(r *Record) { r.PreviousRequests[0].Policy.OOSWorkClosedAt = nil }},
		{name: "duplicate request", invalid: true, mutate: func(r *Record) { r.PreviousRequests[0].UID = r.CurrentRequest.UID }},
		{name: "request without boot ID", invalid: true, mutate: func(r *Record) { r.CurrentRequest.BeforeBootID = "" }},
		{name: "accepted without time", invalid: true, mutate: func(r *Record) { r.CurrentRequest.Execution.AcceptedAt = nil }},
		{name: "cancelled after acceptance", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.Phase = PhaseCancelled
		}},
		{name: "observed boot equals the request boot", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.ObservedBootID = r.CurrentRequest.BeforeBootID
		}},
		{name: "verdict without observed boot", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution.ObservedBootID = ""
		}},
		{name: "BootEnded without verdict", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Execution.BootObservation = ""
		}},
		{name: "AcceptedBootEnded while still Accepted", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.ObservedBootID = "boot-3"
			r.CurrentRequest.Execution.BootObservation = BootObservationAcceptedBootEnded
		}},
		{name: "BootObserved for an accepted request", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Execution.ObservedBootID = "boot-3"
			r.CurrentRequest.Execution.BootObservation = BootObservationBootObserved
		}},
		{name: "unknown policy", invalid: true, mutate: func(r *Record) { r.CurrentRequest.Policy.OOSTaintPolicy = "Never" }},
		{name: "zero grace", invalid: true, mutate: func(r *Record) { r.CurrentRequest.Policy.RebootGracePeriod.Duration = 0 }},
		{name: "deadline before offer", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Policy.RebootDeadline = at("09:59:59")
		}},
		{name: "grace expiry under OnReboot", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Policy.Taint.Result = PolicyResultRebootGraceExpired
		}},
		{name: "grace expiry before the deadline", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Policy.Taint = &TaintConfirmation{
				Result: PolicyResultRebootGraceExpired, CleanupStartedAt: at("10:00:59"), CleanupDeadline: at("10:05:59"),
			}
		}},
		{name: "cleanup window ends before it starts", invalid: true, mutate: func(r *Record) {
			r.PreviousRequests[0].Policy.Taint.CleanupDeadline = at("09:00:39")
		}},
		{name: "holders without the original values", invalid: true, mutate: func(r *Record) {
			r.Restrictions.PreSBRState = nil
		}},
		{name: "original values without holders", invalid: true, mutate: func(r *Record) {
			r.CurrentRequest.Policy.OOSWorkClosedAt = timeAt("10:02:00")
			r.Restrictions.Holders = nil
		}},
		{name: "duplicate holder", invalid: true, mutate: func(r *Record) {
			r.Restrictions.Holders = append(r.Restrictions.Holders, "cr-a")
		}},
		{name: "absent history", invalid: true, mutate: func(r *Record) { r.Budget.History = "" }},
		{name: "duplicate attempt", invalid: true, mutate: func(r *Record) {
			r.Budget.Attempts = append(r.Budget.Attempts, r.Budget.Attempts[0])
		}},
		{name: "attempt observed in its own boot", invalid: true, mutate: func(r *Record) {
			r.Budget.Attempts[0].ObservedBootID = "boot-0"
		}},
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

func TestNew(t *testing.T) {
	const want = `{"schemaVersion":1,"nodeUID":"node-1","coordinationRevision":0,` +
		`"restrictions":{},"budget":{"history":"Unknown"}}`
	if got := mustEncode(t, New(testNodeUID)); got != want {
		t.Errorf("Encode(New) = %s, want %s", got, want)
	}
}

func TestPreSBRStateKeepsCapturedFalse(t *testing.T) {
	record := decodeFull(t)
	record.Restrictions.PreSBRState = &OriginalRestrictions{}
	const want = `"preSBRState":{"unschedulable":false,"outOfServiceTaint":false}`
	if got := mustEncode(t, record); !strings.Contains(got, want) {
		t.Errorf("Encode = %s, want it to contain %s", got, want)
	}
}

// Timestamps are stored in whole seconds. A record must stay valid, and encode
// to the same value, after it loses the fraction.
func TestEncodeIsStableForSubSecondTimes(t *testing.T) {
	record := decodeFull(t)
	offered := time.Date(2026, 11, 27, 10, 0, 0, 900_000_000, time.UTC)
	policy := &record.CurrentRequest.Policy
	policy.RebootGracePeriod = metav1.Duration{Duration: 1500 * time.Millisecond}
	policy.OfferedAt = metav1.NewTime(offered)
	policy.RebootDeadline = metav1.NewTime(offered.Add(policy.RebootGracePeriod.Duration))
	policy.Taint = &TaintConfirmation{
		Result:           PolicyResultRebootGraceExpired,
		CleanupStartedAt: policy.RebootDeadline,
		CleanupDeadline:  metav1.NewTime(policy.RebootDeadline.Add(5 * time.Minute)),
	}

	first := mustEncode(t, record)
	again, err := Decode(first, testNodeUID)
	if err != nil {
		t.Fatalf("Decode rejects what Encode wrote: %v", err)
	}
	if second := mustEncode(t, again); second != first {
		t.Errorf("second encoding differs:\n first %s\nsecond %s", first, second)
	}
}

func TestPhaseMachine(t *testing.T) {
	permitted := map[[2]Phase]bool{
		{PhaseOffered, PhaseAccepted}:    true,
		{PhaseOffered, PhaseCancelled}:   true,
		{PhaseOffered, PhaseSuperseded}:  true,
		{PhaseAccepted, PhaseSuperseded}: true,
		{PhaseAccepted, PhaseBootEnded}:  true,
	}
	phases := []Phase{PhaseOffered, PhaseAccepted, PhaseCancelled, PhaseSuperseded, PhaseBootEnded, "", "Rebooting"}
	for _, from := range phases {
		for _, to := range phases {
			if got := from.CanBecome(to); got != permitted[[2]Phase{from, to}] {
				t.Errorf("%q.CanBecome(%q) = %v", from, to, got)
			}
		}
	}
	for _, phase := range phases {
		want := phase == PhaseCancelled || phase == PhaseSuperseded || phase == PhaseBootEnded
		if got := phase.Terminal(); got != want {
			t.Errorf("%q.Terminal() = %v, want %v", phase, got, want)
		}
	}
}
