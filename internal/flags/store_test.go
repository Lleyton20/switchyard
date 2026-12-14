package flags

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func testFlag() Flag {
	return Flag{
		Key: "new-checkout", Description: "checkout", Enabled: true, Percentage: 25,
		Rules: []Rule{{Attribute: "plan", Operator: OpEquals, Values: []string{"pro"}}},
	}
}

func TestStoreCRUD(t *testing.T) {
	s := NewStore()

	created, err := s.Create(testFlag(), "lleyton")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Fatal("create should stamp timestamps")
	}

	if _, err := s.Create(testFlag(), "lleyton"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate create: want ErrExists, got %v", err)
	}
	if _, err := s.Create(Flag{Key: "bad key"}, "lleyton"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid create: want ErrInvalid, got %v", err)
	}

	got, err := s.Get("new-checkout")
	if err != nil || got.Percentage != 25 {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if _, err := s.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: want ErrNotFound, got %v", err)
	}

	// Returned flags are copies: mutating one must not corrupt the store.
	got.Rules[0].Values[0] = "hacked"
	again, _ := s.Get("new-checkout")
	if again.Rules[0].Values[0] != "pro" {
		t.Fatal("store state mutated through returned flag")
	}

	updated := testFlag()
	updated.Percentage = 60
	out, err := s.Update("new-checkout", updated, "lleyton")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if out.Percentage != 60 || !out.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("update should change percentage, keep CreatedAt: %+v", out)
	}
	if _, err := s.Update("nope", updated, "lleyton"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update missing: want ErrNotFound, got %v", err)
	}

	if err := s.Delete("new-checkout", "lleyton"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := s.Delete("new-checkout", "lleyton"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: want ErrNotFound, got %v", err)
	}
	if len(s.List()) != 0 {
		t.Fatal("list should be empty after delete")
	}
}

func TestStoreListSorted(t *testing.T) {
	s := NewStore()
	for _, key := range []string{"zebra", "alpha", "middle"} {
		if _, err := s.Create(Flag{Key: key, Enabled: true}, "test"); err != nil {
			t.Fatal(err)
		}
	}
	list := s.List()
	want := []string{"alpha", "middle", "zebra"}
	for i, key := range want {
		if list[i].Key != key {
			t.Fatalf("list[%d] = %s, want %s", i, list[i].Key, key)
		}
	}
}

func TestStoreAuditLog(t *testing.T) {
	s := NewStore()
	if _, err := s.Create(testFlag(), "lleyton"); err != nil {
		t.Fatal(err)
	}
	updated := testFlag()
	updated.Percentage = 60
	if _, err := s.Update("new-checkout", updated, ""); err != nil { // empty actor -> "api"
		t.Fatal(err)
	}
	if err := s.Delete("new-checkout", "lleyton"); err != nil {
		t.Fatal(err)
	}

	audit := s.Audit()
	if len(audit) != 3 {
		t.Fatalf("want 3 audit entries, got %d", len(audit))
	}
	if audit[0].Action != "create" || audit[0].Actor != "lleyton" || audit[0].Before != nil ||
		audit[0].After == nil || audit[0].After.Percentage != 25 {
		t.Fatalf("bad create entry: %+v", audit[0])
	}
	if audit[1].Action != "update" || audit[1].Actor != "api" ||
		audit[1].Before.Percentage != 25 || audit[1].After.Percentage != 60 {
		t.Fatalf("bad update entry: %+v", audit[1])
	}
	if audit[2].Action != "delete" || audit[2].After != nil || audit[2].Before == nil {
		t.Fatalf("bad delete entry: %+v", audit[2])
	}
	for i, e := range audit {
		if e.ID != int64(i+1) || e.Timestamp.IsZero() || e.FlagKey != "new-checkout" {
			t.Fatalf("bad audit metadata: %+v", e)
		}
	}
}

func TestStoreEvaluateAndMetrics(t *testing.T) {
	s := NewStore()
	if _, err := s.Create(testFlag(), "test"); err != nil {
		t.Fatal(err)
	}

	res := s.Evaluate(Request{FlagKey: "missing", SubjectID: "user-1"})
	if res.Value || res.Reason != ReasonFlagNotFound || res.Bucket != -1 {
		t.Fatalf("unknown flag should be a safe off, got %+v", res)
	}
	s.Evaluate(Request{FlagKey: "new-checkout", SubjectID: "user-1",
		Attributes: map[string]string{"plan": "pro"}})
	s.Evaluate(Request{FlagKey: "new-checkout", SubjectID: "user-2"})

	m := s.Metrics()
	if m.EvaluationsTotal != 3 || m.FlagsTotal != 1 {
		t.Fatalf("bad metrics totals: %+v", m)
	}
	if m.ByFlag["new-checkout"] != 2 || m.ByFlag["missing"] != 1 {
		t.Fatalf("bad per-flag metrics: %+v", m.ByFlag)
	}
	if m.ByReason[string(ReasonFlagNotFound)] != 1 || m.ByReason[string(ReasonTargetingMatch)] != 1 {
		t.Fatalf("bad per-reason metrics: %+v", m.ByReason)
	}
}

func TestPersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switchyard.json")

	s, err := OpenStore(path) // file does not exist yet: start empty
	if err != nil {
		t.Fatalf("open new store: %v", err)
	}
	if _, err := s.Create(testFlag(), "lleyton"); err != nil {
		t.Fatal(err)
	}
	updated := testFlag()
	updated.Percentage = 60
	if _, err := s.Update("new-checkout", updated, "lleyton"); err != nil {
		t.Fatal(err)
	}

	// Atomic write must not leave temp files behind.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "switchyard.json" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("expected only switchyard.json, found %v", names)
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err := reopened.Get("new-checkout")
	if err != nil {
		t.Fatal(err)
	}
	if got.Percentage != 60 || len(got.Rules) != 1 || got.Rules[0].Values[0] != "pro" {
		t.Fatalf("flag did not round-trip: %+v", got)
	}
	if len(reopened.Audit()) != 2 {
		t.Fatalf("audit log should persist, got %d entries", len(reopened.Audit()))
	}
	// Evaluation is identical after reload (hash, not stored state).
	a := s.Evaluate(Request{FlagKey: "new-checkout", SubjectID: "user-42"})
	b := reopened.Evaluate(Request{FlagKey: "new-checkout", SubjectID: "user-42"})
	if a != b {
		t.Fatalf("evaluation changed across reload: %+v vs %+v", a, b)
	}
}

func TestOpenStoreRejectsCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switchyard.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(path); err == nil {
		t.Fatal("corrupt store file should be an error, not a silent reset")
	}
}

func TestStoreConcurrentUse(t *testing.T) {
	// Run with -race (CI does): concurrent evaluations, reads, and
	// writes must not race or lose metric counts.
	s := NewStore()
	if _, err := s.Create(testFlag(), "test"); err != nil {
		t.Fatal(err)
	}
	const workers = 8
	const perWorker = 500
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				s.Evaluate(Request{FlagKey: "new-checkout", SubjectID: subject(i)})
				_, _ = s.Get("new-checkout")
				_ = s.List()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			f := testFlag()
			f.Percentage = i % 101
			_, _ = s.Update("new-checkout", f, "test")
		}
	}()
	wg.Wait()

	if got := s.Metrics().EvaluationsTotal; got != workers*perWorker {
		t.Fatalf("lost metric counts under concurrency: got %d, want %d", got, workers*perWorker)
	}
}
