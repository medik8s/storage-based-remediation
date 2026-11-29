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
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

var (
	// ErrUnsupportedSchema means another schema version wrote the annotation.
	// This build must neither interpret nor overwrite it.
	ErrUnsupportedSchema = errors.New("unsupported node record schema version")
)

// Decode parses the annotation value read from the live Node with the given
// UID. A missing annotation is the caller's case; Decode handles a present one.
func Decode(value string, nodeUID types.UID) (*Record, error) {
	var header struct {
		SchemaVersion *int `json:"schemaVersion"`
	}
	if err := json.Unmarshal([]byte(value), &header); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if header.SchemaVersion == nil {
		return nil, fmt.Errorf("%w: schemaVersion: required", ErrInvalid)
	}
	if *header.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: %d, this build supports %d", ErrUnsupportedSchema, *header.SchemaVersion, SchemaVersion)
	}

	record := &Record{}
	if err := json.Unmarshal([]byte(value), record); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := record.Validate(); err != nil {
		return nil, err
	}
	if record.NodeUID != nodeUID {
		return nil, fmt.Errorf("%w: it describes Node UID %q, not %q", ErrInvalid, record.NodeUID, nodeUID)
	}
	return record, nil
}

// Encode returns the annotation value. It refuses an invalid record, so no
// writer can save one.
func (r *Record) Encode() (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return string(data), nil
}

// Every object in the record keeps the JSON members that this build does not
// know. decode saves them in UnknownFields, and encode writes them back. This
// way, an older build does not delete a newer field when it updates the record.
// Unknown members stay inside their own object, so they move or leave with it.

// decode reads one JSON object into *known. Members that W has no field for
// are saved in *unknown. The caller passes known and unknown from the same
// struct.
func decode[W any](data []byte, known *W, unknown *map[string]json.RawMessage) error {
	// Read every member as raw JSON. This fails if data is not a JSON object.
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}

	var decoded W
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}

	// delete the members that W has a field for. encoding/json matches names
	// without case, so compare in lower case.
	names := memberNames[W]()
	for name := range members {
		if names[strings.ToLower(name)] {
			delete(members, name)
		}
	}
	// Save the known fields.
	*known = decoded
	// Save the unknown fields only if there are any.
	if len(members) > 0 {
		*unknown = members
	}
	return nil
}

// encode writes the record object as JSON, then adds back the members
// that this build does not know. If one of those members has the same
// name as a known field, the known field is kept and the member is dropped.
// TODO: decide whether a name clash should be an error.
func encode[W any](known W, unknown map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(known)
	if err != nil || len(unknown) == 0 {
		return data, err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	names := memberNames[W]()
	for name, raw := range unknown {
		if !names[strings.ToLower(name)] {
			members[name] = raw
		}
	}
	return json.Marshal(members)
}

// memberNames returns the JSON member names that the fields of W consume, in
// lower case because encoding/json matches names without regard to case.
func memberNames[W any]() map[string]bool {
	t := reflect.TypeFor[W]()
	names := make(map[string]bool, t.NumField())
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "-" {
			names[strings.ToLower(name)] = true
		}
	}
	return names
}

// A wire type has the fields of its schema type and none of its methods, so
// encoding/json handles the known members without calling back into the
// methods below.
type (
	recordWire               Record
	requestWire              RemediationRequest
	executionWire            Execution
	policyWire               Policy
	taintConfirmationWire    TaintConfirmation
	restrictionsWire         Restrictions
	originalRestrictionsWire OriginalRestrictions
	budgetWire               Budget
	attemptWire              Attempt
)

func (r *Record) UnmarshalJSON(data []byte) error {
	return decode(data, (*recordWire)(r), &r.UnknownFields)
}

func (r Record) MarshalJSON() ([]byte, error) {
	return encode(recordWire(r), r.UnknownFields)
}

func (q *RemediationRequest) UnmarshalJSON(data []byte) error {
	return decode(data, (*requestWire)(q), &q.UnknownFields)
}

func (q RemediationRequest) MarshalJSON() ([]byte, error) {
	return encode(requestWire(q), q.UnknownFields)
}

func (e *Execution) UnmarshalJSON(data []byte) error {
	return decode(data, (*executionWire)(e), &e.UnknownFields)
}

func (e Execution) MarshalJSON() ([]byte, error) {
	return encode(executionWire(e), e.UnknownFields)
}

func (p *Policy) UnmarshalJSON(data []byte) error {
	return decode(data, (*policyWire)(p), &p.UnknownFields)
}

func (p Policy) MarshalJSON() ([]byte, error) {
	return encode(policyWire(p), p.UnknownFields)
}

func (t *TaintConfirmation) UnmarshalJSON(data []byte) error {
	return decode(data, (*taintConfirmationWire)(t), &t.UnknownFields)
}

func (t TaintConfirmation) MarshalJSON() ([]byte, error) {
	return encode(taintConfirmationWire(t), t.UnknownFields)
}

func (s *Restrictions) UnmarshalJSON(data []byte) error {
	return decode(data, (*restrictionsWire)(s), &s.UnknownFields)
}

func (s Restrictions) MarshalJSON() ([]byte, error) {
	return encode(restrictionsWire(s), s.UnknownFields)
}

func (o *OriginalRestrictions) UnmarshalJSON(data []byte) error {
	return decode(data, (*originalRestrictionsWire)(o), &o.UnknownFields)
}

func (o OriginalRestrictions) MarshalJSON() ([]byte, error) {
	return encode(originalRestrictionsWire(o), o.UnknownFields)
}

func (b *Budget) UnmarshalJSON(data []byte) error {
	return decode(data, (*budgetWire)(b), &b.UnknownFields)
}

func (b Budget) MarshalJSON() ([]byte, error) {
	return encode(budgetWire(b), b.UnknownFields)
}

func (a *Attempt) UnmarshalJSON(data []byte) error {
	return decode(data, (*attemptWire)(a), &a.UnknownFields)
}

func (a Attempt) MarshalJSON() ([]byte, error) {
	return encode(attemptWire(a), a.UnknownFields)
}
