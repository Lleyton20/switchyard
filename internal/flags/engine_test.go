package flags

import (
	"fmt"
	"math"
	"testing"
)

func subject(i int) string { return fmt.Sprintf("user-%d", i) }

func TestBucketRangeAndStability(t *testing.T) {
	for i := 0; i < 10000; i++ {
		b := Bucket("new-checkout", subject(i))
		if b < 0 || b >= 10000 {
			t.Fatalf("bucket %d out of [0,10000) for %s", b, subject(i))
		}
		if again := Bucket("new-checkout", subject(i)); again != b {
			t.Fatalf("bucket not stable for %s: %d then %d", subject(i), b, again)
		}
	}
}

func TestBucketDiffersPerFlag(t *testing.T) {
	// Same subjects, two flags: the on-sets at 50% must not be
	// (nearly) identical, or one flag's rollout would predict
	// another's. Independent bucketing => ~50% overlap expected.
	overlap := 0
	for i := 0; i < 10000; i++ {
		a := Bucket("flag-a", subject(i)) < 5000
		b := Bucket("flag-b", subject(i)) < 5000
		if a && b {
			overlap++
		}
	}
	// Expect ~2500; allow a wide band, this only guards against
	// correlated hashing.
	if overlap < 2000 || overlap > 3000 {
		t.Fatalf("overlap %d suggests correlated buckets across flags", overlap)
	}
}

func TestStickiness(t *testing.T) {
	f := Flag{Key: "new-checkout", Enabled: true, Percentage: 25}
	for i := 0; i < 10000; i++ {
		req := Request{FlagKey: f.Key, SubjectID: subject(i)}
		first := EvaluateFlag(f, req)
		for j := 0; j < 3; j++ {
			if got := EvaluateFlag(f, req); got != first {
				t.Fatalf("subject %s flipped: %+v then %+v", req.SubjectID, first, got)
			}
		}
	}
}

func TestMonotonicRollout(t *testing.T) {
	// Raising the percentage in steps must never flip an included
	// subject out. This is the property that makes gradual rollouts
	// safe: users do not lose a feature mid-rollout.
	wasOn := make(map[string]bool)
	for pct := 0; pct <= 100; pct += 5 {
		f := Flag{Key: "new-checkout", Enabled: true, Percentage: pct}
		for i := 0; i < 10000; i++ {
			id := subject(i)
			on := EvaluateFlag(f, Request{FlagKey: f.Key, SubjectID: id}).Value
			if wasOn[id] && !on {
				t.Fatalf("subject %s flipped out when rollout rose to %d%%", id, pct)
			}
			if on {
				wasOn[id] = true
			}
		}
	}
	if len(wasOn) != 10000 {
		t.Fatalf("at 100%% every subject should be on, got %d/10000", len(wasOn))
	}
}

func TestRolloutDistribution(t *testing.T) {
	// 10k synthetic subjects; the observed share must land within
	// 2 percentage points of the configured percentage. (Std. dev.
	// for p=0.25, n=10000 is ~0.43pp, so 2pp is a ~4.6-sigma band:
	// loose enough to never flake, tight enough to catch a broken
	// hash or off-by-factor threshold.)
	for _, pct := range []int{1, 10, 25, 50, 75, 90, 99} {
		f := Flag{Key: "new-checkout", Enabled: true, Percentage: pct}
		on := 0
		for i := 0; i < 10000; i++ {
			if EvaluateFlag(f, Request{FlagKey: f.Key, SubjectID: subject(i)}).Value {
				on++
			}
		}
		got := 100 * float64(on) / 10000
		if math.Abs(got-float64(pct)) > 2 {
			t.Errorf("rollout %d%%: observed %.2f%% on (%d/10000)", pct, got, on)
		}
	}
}

func TestZeroAndFullRollout(t *testing.T) {
	zero := Flag{Key: "f", Enabled: true, Percentage: 0}
	full := Flag{Key: "f", Enabled: true, Percentage: 100}
	for i := 0; i < 1000; i++ {
		req := Request{FlagKey: "f", SubjectID: subject(i)}
		if EvaluateFlag(zero, req).Value {
			t.Fatalf("0%% rollout turned %s on", req.SubjectID)
		}
		if !EvaluateFlag(full, req).Value {
			t.Fatalf("100%% rollout left %s off", req.SubjectID)
		}
	}
}

func TestTargetingRules(t *testing.T) {
	f := Flag{
		Key: "pro-dashboard", Enabled: true, Percentage: 0,
		Rules: []Rule{
			{Attribute: "plan", Operator: OpEquals, Values: []string{"pro"}},
			{Attribute: "country", Operator: OpIn, Values: []string{"US", "CA"}},
		},
	}
	cases := []struct {
		name   string
		attrs  map[string]string
		wantOn bool
		reason Reason
	}{
		{"both rules match", map[string]string{"plan": "pro", "country": "US"}, true, ReasonTargetingMatch},
		{"in-list second value", map[string]string{"plan": "pro", "country": "CA"}, true, ReasonTargetingMatch},
		{"plan mismatch", map[string]string{"plan": "free", "country": "US"}, false, ReasonDefaultOff},
		{"country mismatch", map[string]string{"plan": "pro", "country": "ZW"}, false, ReasonDefaultOff},
		{"missing attribute", map[string]string{"plan": "pro"}, false, ReasonDefaultOff},
		{"no attributes", nil, false, ReasonDefaultOff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateFlag(f, Request{FlagKey: f.Key, SubjectID: "user-7", Attributes: tc.attrs})
			if got.Value != tc.wantOn || got.Reason != tc.reason {
				t.Fatalf("got value=%v reason=%s, want value=%v reason=%s", got.Value, got.Reason, tc.wantOn, tc.reason)
			}
		})
	}
}

func TestTargetingBeatsRolloutAndDisabledBeatsTargeting(t *testing.T) {
	rules := []Rule{{Attribute: "plan", Operator: OpEquals, Values: []string{"pro"}}}
	attrs := map[string]string{"plan": "pro"}

	// 0% rollout + matching rules => on via targeting.
	on := Flag{Key: "f", Enabled: true, Percentage: 0, Rules: rules}
	if got := EvaluateFlag(on, Request{FlagKey: "f", SubjectID: "u", Attributes: attrs}); !got.Value || got.Reason != ReasonTargetingMatch {
		t.Fatalf("targeting should beat 0%% rollout, got %+v", got)
	}

	// Disabled + 100% rollout + matching rules => off (kill switch).
	off := Flag{Key: "f", Enabled: false, Percentage: 100, Rules: rules}
	got := EvaluateFlag(off, Request{FlagKey: "f", SubjectID: "u", Attributes: attrs})
	if got.Value || got.Reason != ReasonFlagDisabled {
		t.Fatalf("disabled flag must stay off, got %+v", got)
	}
}

func TestVariantReturnedOnlyWhenOn(t *testing.T) {
	f := Flag{Key: "beta-search", Enabled: true, Percentage: 100, Variant: "treatment-b"}
	got := EvaluateFlag(f, Request{FlagKey: f.Key, SubjectID: "user-1"})
	if !got.Value || got.Variant != "treatment-b" {
		t.Fatalf("want on with variant, got %+v", got)
	}
	f.Percentage = 0
	got = EvaluateFlag(f, Request{FlagKey: f.Key, SubjectID: "user-1"})
	if got.Value || got.Variant != "" {
		t.Fatalf("variant must be empty when off, got %+v", got)
	}
}

func TestValidate(t *testing.T) {
	valid := Flag{Key: "new-checkout_2", Enabled: true, Percentage: 25,
		Rules: []Rule{{Attribute: "plan", Operator: OpEquals, Values: []string{"pro"}}}}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid flag rejected: %v", err)
	}

	cases := []struct {
		name string
		flag Flag
	}{
		{"empty key", Flag{Percentage: 10}},
		{"key with space", Flag{Key: "new checkout", Percentage: 10}},
		{"key with slash", Flag{Key: "a/b", Percentage: 10}},
		{"key starts with dash", Flag{Key: "-abc", Percentage: 10}},
		{"percentage too high", Flag{Key: "f", Percentage: 101}},
		{"percentage negative", Flag{Key: "f", Percentage: -1}},
		{"rule missing attribute", Flag{Key: "f", Rules: []Rule{{Operator: OpEquals, Values: []string{"x"}}}}},
		{"rule bad operator", Flag{Key: "f", Rules: []Rule{{Attribute: "plan", Operator: "contains", Values: []string{"x"}}}}},
		{"equals with two values", Flag{Key: "f", Rules: []Rule{{Attribute: "plan", Operator: OpEquals, Values: []string{"a", "b"}}}}},
		{"in with no values", Flag{Key: "f", Rules: []Rule{{Attribute: "plan", Operator: OpIn}}}},
		{"empty rule value", Flag{Key: "f", Rules: []Rule{{Attribute: "plan", Operator: OpIn, Values: []string{""}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.flag.Validate(); err == nil {
				t.Fatalf("flag %+v should be invalid", tc.flag)
			}
		})
	}
}

func BenchmarkEvaluate(b *testing.B) {
	f := Flag{
		Key: "pro-dashboard", Enabled: true, Percentage: 25,
		Rules: []Rule{
			{Attribute: "plan", Operator: OpEquals, Values: []string{"pro"}},
			{Attribute: "country", Operator: OpIn, Values: []string{"US", "CA"}},
		},
	}
	// Pre-generate subjects and attributes so the benchmark measures
	// evaluation, not string formatting.
	subjects := make([]string, 10000)
	for i := range subjects {
		subjects[i] = subject(i)
	}
	attrs := map[string]string{"plan": "free", "country": "US"} // falls through to rollout

	b.ReportAllocs()
	b.ResetTimer()
	on := 0
	for i := 0; i < b.N; i++ {
		res := EvaluateFlag(f, Request{
			FlagKey:    f.Key,
			SubjectID:  subjects[i%len(subjects)],
			Attributes: attrs,
		})
		if res.Value {
			on++
		}
	}
	b.StopTimer()
	if on == 0 {
		b.Fatal("benchmark never evaluated on; something is wrong")
	}
}

func BenchmarkBucket(b *testing.B) {
	subjects := make([]string, 10000)
	for i := range subjects {
		subjects[i] = subject(i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	sum := 0
	for i := 0; i < b.N; i++ {
		sum += Bucket("new-checkout", subjects[i%len(subjects)])
	}
	b.StopTimer()
	if sum == 0 {
		b.Fatal("bucket sum is zero")
	}
}
