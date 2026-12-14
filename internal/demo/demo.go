// Package demo runs a self-contained, synthetic-data demonstration
// of Switchyard's guarantees: rollout accuracy, stickiness, and
// monotonicity. No server and no files are involved.
package demo

import (
	"fmt"
	"io"

	"github.com/Lleyton20/switchyard/internal/flags"
)

// Run seeds flags in an in-memory store, evaluates synthetic
// subjects, and prints the evidence. All subjects are synthetic
// ("user-0" .. "user-9999"); nothing here is real user data.
func Run(w io.Writer) error {
	const subjects = 10000
	store := flags.NewStore()

	seed := []flags.Flag{
		{
			Key:         "new-checkout",
			Description: "Redesigned checkout flow, rolling out gradually",
			Enabled:     true,
			Percentage:  25,
		},
		{
			Key:         "pro-dashboard",
			Description: "Analytics dashboard for pro-plan accounts in US/CA",
			Enabled:     true,
			Percentage:  0,
			Rules: []flags.Rule{
				{Attribute: "plan", Operator: flags.OpEquals, Values: []string{"pro"}},
				{Attribute: "country", Operator: flags.OpIn, Values: []string{"US", "CA"}},
			},
		},
		{
			Key:         "beta-search",
			Description: "New search ranking, half of subjects, variant-tagged",
			Enabled:     true,
			Percentage:  50,
			Variant:     "treatment-b",
		},
		{
			Key:         "kill-switched",
			Description: "Disabled flag: the kill switch beats rules and rollout",
			Enabled:     false,
			Percentage:  100,
		},
	}
	for _, f := range seed {
		if _, err := store.Create(f, "demo"); err != nil {
			return err
		}
	}

	fmt.Fprintln(w, "Switchyard demo (synthetic subjects user-0..user-9999, in-memory store)")
	fmt.Fprintln(w)

	// 1. Rollout accuracy: does 25% actually mean ~25%?
	on25 := countOn(store, "new-checkout", subjects, nil)
	fmt.Fprintf(w, "Rollout accuracy   new-checkout at 25%%: %d/%d subjects on (%.2f%%)\n",
		on25, subjects, pct(on25, subjects))
	on50 := countOn(store, "beta-search", subjects, nil)
	fmt.Fprintf(w, "                   beta-search  at 50%%: %d/%d subjects on (%.2f%%)\n",
		on50, subjects, pct(on50, subjects))

	// 2. Stickiness: evaluating the same subjects again must flip
	// nobody. There is no stored assignment — the hash decides.
	flips := 0
	for i := 0; i < subjects; i++ {
		id := subject(i)
		a := store.Evaluate(flags.Request{FlagKey: "new-checkout", SubjectID: id})
		b := store.Evaluate(flags.Request{FlagKey: "new-checkout", SubjectID: id})
		if a.Value != b.Value || a.Bucket != b.Bucket {
			flips++
		}
	}
	fmt.Fprintf(w, "Stickiness         re-evaluating all %d subjects flipped %d results\n", subjects, flips)

	// 3. Monotonicity: raise 25% -> 60%; nobody who was on may turn
	// off. New subjects join, existing ones stay.
	before := onSet(store, "new-checkout", subjects)
	f, err := store.Get("new-checkout")
	if err != nil {
		return err
	}
	f.Percentage = 60
	if _, err := store.Update("new-checkout", f, "demo"); err != nil {
		return err
	}
	after := onSet(store, "new-checkout", subjects)
	flippedOut, joined := 0, 0
	for id := range before {
		if !after[id] {
			flippedOut++
		}
	}
	for id := range after {
		if !before[id] {
			joined++
		}
	}
	fmt.Fprintf(w, "Monotonicity       raising new-checkout 25%% -> 60%%: %d subjects joined, %d flipped out (now %.2f%% on)\n",
		joined, flippedOut, pct(len(after), subjects))

	// 4. Targeting beats rollout: pro-dashboard is at 0% rollout,
	// yet a matching subject is on, and a non-matching one is off.
	pro := store.Evaluate(flags.Request{
		FlagKey: "pro-dashboard", SubjectID: "user-7",
		Attributes: map[string]string{"plan": "pro", "country": "US"},
	})
	free := store.Evaluate(flags.Request{
		FlagKey: "pro-dashboard", SubjectID: "user-7",
		Attributes: map[string]string{"plan": "free", "country": "US"},
	})
	fmt.Fprintf(w, "Targeting          pro-dashboard (0%% rollout): plan=pro,country=US -> %v (%s); plan=free -> %v (%s)\n",
		pro.Value, pro.Reason, free.Value, free.Reason)

	// 5. Kill switch and unknown flag both degrade to a safe off.
	ks := store.Evaluate(flags.Request{FlagKey: "kill-switched", SubjectID: "user-7"})
	missing := store.Evaluate(flags.Request{FlagKey: "no-such-flag", SubjectID: "user-7"})
	fmt.Fprintf(w, "Safe defaults      disabled flag -> %v (%s); unknown flag -> %v (%s)\n",
		ks.Value, ks.Reason, missing.Value, missing.Reason)

	// 6. One concrete subject, so the bucket math is visible.
	one := store.Evaluate(flags.Request{FlagKey: "beta-search", SubjectID: "user-42"})
	fmt.Fprintf(w, "Example            beta-search for user-42: bucket %d/10000, value %v, variant %q, reason %s\n",
		one.Bucket, one.Value, one.Variant, one.Reason)

	m := store.Metrics()
	fmt.Fprintf(w, "\nMetrics after demo: %d evaluations across %d flags; audit log holds %d entries\n",
		m.EvaluationsTotal, m.FlagsTotal, len(store.Audit()))
	return nil
}

func subject(i int) string { return fmt.Sprintf("user-%d", i) }

func pct(on, total int) float64 { return 100 * float64(on) / float64(total) }

func countOn(store *flags.Store, key string, subjects int, attrs map[string]string) int {
	on := 0
	for i := 0; i < subjects; i++ {
		if store.Evaluate(flags.Request{FlagKey: key, SubjectID: subject(i), Attributes: attrs}).Value {
			on++
		}
	}
	return on
}

func onSet(store *flags.Store, key string, subjects int) map[string]bool {
	set := make(map[string]bool)
	for i := 0; i < subjects; i++ {
		id := subject(i)
		if store.Evaluate(flags.Request{FlagKey: key, SubjectID: id}).Value {
			set[id] = true
		}
	}
	return set
}
