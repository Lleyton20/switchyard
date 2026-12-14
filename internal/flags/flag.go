// Package flags is the core of Switchyard: the flag model, the
// deterministic evaluation engine, and the concurrency-safe store.
//
// It has no dependencies outside the Go standard library and no
// knowledge of HTTP, so the engine can be unit-tested (and benchmarked)
// without a server.
package flags

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Operator is a targeting-rule comparison.
type Operator string

const (
	// OpEquals matches when the attribute equals the single value.
	OpEquals Operator = "equals"
	// OpIn matches when the attribute is one of the values.
	OpIn Operator = "in"
)

// Rule is one targeting condition, e.g. plan equals "pro" or
// country in ["US", "CA"]. A flag's rules are combined with AND:
// every rule must match for the targeting step to turn the flag on.
type Rule struct {
	Attribute string   `json:"attribute"`
	Operator  Operator `json:"operator"`
	Values    []string `json:"values"`
}

// Matches reports whether the subject attributes satisfy this rule.
// A missing attribute never matches.
func (r Rule) Matches(attrs map[string]string) bool {
	got, ok := attrs[r.Attribute]
	if !ok {
		return false
	}
	for _, want := range r.Values {
		if got == want {
			return true
		}
	}
	return false
}

// Flag is a single feature flag.
//
// Percentage is the percentage rollout (0-100) applied to subjects
// who do not match the targeting rules. Variant is an optional string
// returned alongside a true evaluation (for example "treatment-b");
// it is empty for a plain boolean flag.
type Flag struct {
	Key         string    `json:"key"`
	Description string    `json:"description,omitempty"`
	Enabled     bool      `json:"enabled"`
	Percentage  int       `json:"percentage_rollout"`
	Rules       []Rule    `json:"targeting_rules,omitempty"`
	Variant     string    `json:"variant,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// keyPattern: starts alphanumeric, then alphanumerics, '-' or '_'.
// Keys end up in URLs and in the hash input, so keep them boring.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

const maxKeyLen = 64

// ErrInvalid wraps every validation failure so callers can map it to
// a 400 without string matching.
var ErrInvalid = errors.New("invalid flag")

// Validate checks the flag's shape. It does not check uniqueness;
// that is the store's job.
func (f Flag) Validate() error {
	if f.Key == "" {
		return fmt.Errorf("%w: key is required", ErrInvalid)
	}
	if len(f.Key) > maxKeyLen {
		return fmt.Errorf("%w: key must be at most %d characters", ErrInvalid, maxKeyLen)
	}
	if !keyPattern.MatchString(f.Key) {
		return fmt.Errorf("%w: key %q must start alphanumeric and contain only letters, digits, '-' or '_'", ErrInvalid, f.Key)
	}
	if f.Percentage < 0 || f.Percentage > 100 {
		return fmt.Errorf("%w: percentage_rollout must be between 0 and 100, got %d", ErrInvalid, f.Percentage)
	}
	for i, r := range f.Rules {
		if strings.TrimSpace(r.Attribute) == "" {
			return fmt.Errorf("%w: targeting_rules[%d].attribute is required", ErrInvalid, i)
		}
		switch r.Operator {
		case OpEquals:
			if len(r.Values) != 1 {
				return fmt.Errorf("%w: targeting_rules[%d] with operator %q needs exactly 1 value, got %d", ErrInvalid, i, r.Operator, len(r.Values))
			}
		case OpIn:
			if len(r.Values) == 0 {
				return fmt.Errorf("%w: targeting_rules[%d] with operator %q needs at least 1 value", ErrInvalid, i, r.Operator)
			}
		default:
			return fmt.Errorf("%w: targeting_rules[%d].operator %q is not supported (use %q or %q)", ErrInvalid, i, r.Operator, OpEquals, OpIn)
		}
		for _, v := range r.Values {
			if v == "" {
				return fmt.Errorf("%w: targeting_rules[%d] values must not be empty", ErrInvalid, i)
			}
		}
	}
	return nil
}

// clone deep-copies the flag so callers can never mutate store state
// through a returned Rules slice (and vice versa).
func (f Flag) clone() Flag {
	out := f
	if f.Rules != nil {
		out.Rules = make([]Rule, len(f.Rules))
		for i, r := range f.Rules {
			vals := make([]string, len(r.Values))
			copy(vals, r.Values)
			out.Rules[i] = Rule{Attribute: r.Attribute, Operator: r.Operator, Values: vals}
		}
	}
	return out
}
