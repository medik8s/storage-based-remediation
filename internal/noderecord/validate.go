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

	"k8s.io/apimachinery/pkg/types"
)

var (
	// ErrInvalid means the annotation is not a valid record of this Node. It
	// needs repair. It must not be replaced to let an operation proceed.
	ErrInvalid = errors.New("invalid node record")
)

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
