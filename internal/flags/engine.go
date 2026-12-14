package flags

import "hash/fnv"

// Reason explains why an evaluation returned the value it did.
// Returning the reason (not just a bool) is what makes a flag system
// debuggable in production: "off because disabled" and "off because
// this subject is outside the rollout" need different responses.
type Reason string

const (
	ReasonTargetingMatch    Reason = "targeting_match"
	ReasonPercentageRollout Reason = "percentage_rollout"
	ReasonDefaultOff        Reason = "default_off"
	ReasonFlagDisabled      Reason = "flag_disabled"
	ReasonFlagNotFound      Reason = "flag_not_found"
)

// bucketSpace is the number of buckets subjects are hashed into.
// 10,000 gives 0.01% rollout granularity while keeping the
// percentage math exact: percentage p includes buckets [0, p*100).
const bucketSpace = 10000

// Bucket maps a (flag, subject) pair to a stable bucket in
// [0, 10000) using FNV-1a 64-bit over "flagKey:subjectID".
//
// Why this construction:
//   - Deterministic: the same subject always lands in the same
//     bucket for a flag, with no stored assignment. Any instance
//     computes the same answer, so evaluation is stateless.
//   - Flag key in the hash: the same subject is bucketed
//     independently per flag, so being in the first 10% of one
//     rollout does not put you in the first 10% of every rollout.
//   - FNV-1a is fast, allocation-free here, and distributes short
//     strings well enough for rollout purposes. It is NOT
//     cryptographic — buckets are predictable, which is fine for
//     feature flags and would not be fine for, say, a lottery.
func Bucket(flagKey, subjectID string) int {
	h := fnv.New64a()
	// hash.Hash Write never returns an error.
	_, _ = h.Write([]byte(flagKey))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(subjectID))
	return int(h.Sum64() % bucketSpace)
}

// Request is one evaluation: who is asking, for which flag, with
// what attributes for targeting.
type Request struct {
	FlagKey    string            `json:"flag_key"`
	SubjectID  string            `json:"subject_id"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Result is the outcome of an evaluation. Bucket is -1 when no
// bucket was computed (flag missing or disabled).
type Result struct {
	FlagKey   string `json:"flag_key"`
	SubjectID string `json:"subject_id"`
	Value     bool   `json:"value"`
	Variant   string `json:"variant,omitempty"`
	Reason    Reason `json:"reason"`
	Bucket    int    `json:"bucket"`
}

// EvaluateFlag evaluates one flag for one subject. It is a pure
// function: same inputs, same result, no I/O, no locks.
//
// Order of checks (mirrors how production flag systems layer rules):
//  1. Disabled flag  -> off, whatever the rules say (kill switch).
//  2. Targeting rules (AND) all match -> on, regardless of rollout.
//  3. Percentage rollout -> on iff bucket < percentage*100.
//     Because the threshold only grows as the percentage rises, a
//     subject who is in at 25% is still in at 50%: raising a
//     rollout never flips an included subject out (monotonicity).
//  4. Otherwise off (default_off).
func EvaluateFlag(f Flag, req Request) Result {
	res := Result{FlagKey: f.Key, SubjectID: req.SubjectID, Bucket: -1}

	if !f.Enabled {
		res.Reason = ReasonFlagDisabled
		return res
	}

	if len(f.Rules) > 0 && rulesMatch(f.Rules, req.Attributes) {
		res.Value = true
		res.Variant = f.Variant
		res.Reason = ReasonTargetingMatch
		res.Bucket = Bucket(f.Key, req.SubjectID)
		return res
	}

	res.Bucket = Bucket(f.Key, req.SubjectID)
	if res.Bucket < f.Percentage*100 {
		res.Value = true
		res.Variant = f.Variant
		res.Reason = ReasonPercentageRollout
		return res
	}

	res.Reason = ReasonDefaultOff
	return res
}

// rulesMatch implements AND semantics: every rule must match.
func rulesMatch(rules []Rule, attrs map[string]string) bool {
	for _, r := range rules {
		if !r.Matches(attrs) {
			return false
		}
	}
	return true
}

// notFoundResult is the safe default for an unknown flag: off, with
// a reason that says why. Evaluation never errors on a missing flag
// so a typo'd key degrades to "feature off" instead of an outage.
func notFoundResult(req Request) Result {
	return Result{
		FlagKey:   req.FlagKey,
		SubjectID: req.SubjectID,
		Value:     false,
		Reason:    ReasonFlagNotFound,
		Bucket:    -1,
	}
}
