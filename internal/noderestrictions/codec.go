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
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

// ErrInvalid means the annotation value is not a record that this build can
// read. The Node needs repair. The value is not replaced, and no owner is
// guessed from it.
var ErrInvalid = errors.New("invalid node ownership record")

// Decode parses the annotation value read from the live Node. The value must
// be a JSON object whose only members are cordonOwnerUID and oosOwnerUID, each
// a non-empty string. A missing annotation is the caller's case: that Node has
// an empty Record.
func Decode(value string) (*Record, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &members); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	// The JSON value null decodes without an error and leaves the map nil.
	if members == nil {
		return nil, fmt.Errorf("%w: not a JSON object", ErrInvalid)
	}
	// A name that repeats leaves only its last value in the map. Which value
	// the writer meant cannot be established, and ownership is never guessed.
	written, err := countMembers(value)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if written != len(members) {
		return nil, fmt.Errorf("%w: a member name repeats", ErrInvalid)
	}

	record := &Record{}
	for name, raw := range members {
		var owner *types.UID
		switch name {
		case "cordonOwnerUID":
			owner = &record.CordonOwnerUID
		case "oosOwnerUID":
			owner = &record.OOSOwnerUID
		default:
			return nil, fmt.Errorf("%w: unknown member %q", ErrInvalid, name)
		}
		// A null member decodes without an error and leaves the UID empty.
		if err := json.Unmarshal(raw, owner); err != nil || *owner == "" {
			return nil, fmt.Errorf("%w: %s: must be a non-empty string", ErrInvalid, name)
		}
	}
	return record, nil
}

// countMembers returns how many members the JSON object was written with,
// counting every repetition of a name separately.
func countMembers(value string) (int, error) {
	decoder := json.NewDecoder(strings.NewReader(value))
	// The opening brace.
	if _, err := decoder.Token(); err != nil {
		return 0, err
	}
	count := 0
	for decoder.More() {
		// The name of the member.
		if _, err := decoder.Token(); err != nil {
			return 0, err
		}
		// Its value, read whole so that the next token is the next name.
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

// Encode returns the annotation value. An empty record has no value to save:
// its Node carries no annotation.
func (r *Record) Encode() (string, error) {
	data, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return string(data), nil
}
