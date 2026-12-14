# Switchyard — interview walkthrough

How to explain this project, defend the design choices, and answer the
questions an interviewer is likely to ask. Everything here is implemented
and tested in this repo; nothing is aspirational unless labeled as such.

## The 30-second pitch

"Switchyard is a feature-flag service in Go, standard library only. The
interesting problem isn't CRUD — it's percentage rollouts. If you roll a
feature out to 25% of users, the *same* 25% has to keep getting it, and
raising it to 60% must not kick anyone out. I solved that with
deterministic hashing: each subject gets a bucket from 0 to 9999 by
hashing the flag key plus their ID, and a p% rollout includes buckets
below p×100. No assignment table, any instance computes the same answer,
and monotonicity falls out of the math. On top of that there's targeting
rules, a kill switch, an audit log, JSON persistence with atomic writes,
and metrics — all tested, including with the race detector."

## Why consistent hashing instead of random / stored assignment?

Three options for "25% of users":

1. **Random per evaluation** (`rand.Intn(100) < 25`): the same user
   flickers in and out between requests. Useless for a checkout flow.
2. **Stored assignment** (a table of who is in): sticky, but now
   evaluation needs a database read on the hot path, instances need
   shared state, and raising the percentage means writing rows for the
   newly included users. It works — it's just heavier, and the state can
   disagree with itself.
3. **Deterministic hashing** (what Switchyard does): stickiness is a pure
   function. Evaluation is stateless and identical on every instance,
   rollout changes are a single number change, and there's nothing to
   keep in sync.

The trade-off to name out loud: hashing gives you no control over
*which* specific users are in (beyond targeting rules), and if you change
the hash input format, everyone's bucket changes at once. The format
`flagKey:subjectID` is effectively part of the API once shipped.

## The monotonicity argument (be able to prove it on a whiteboard)

- Bucket `b(subject)` is fixed — it depends only on the flag key and
  subject ID, not on the percentage.
- At percentage `p`, a subject is in iff `b < 100p`.
- If `p` rises to `p' > p`, the threshold `100p'` is larger, so
  `b < 100p` implies `b < 100p'`. Nobody who was in falls out. ∎

`TestMonotonicRollout` checks this empirically: 10,000 synthetic subjects,
percentage stepped 0 → 100 in 5% increments, asserting no subject ever
flips from on to off, and that at 100% everyone is on.

Related choices worth explaining:

- **10,000 buckets, not 100:** 0.01% granularity (roll out to 0.5% first)
  while keeping percentage math exact — `p%` is exactly `100p` buckets,
  no floating point anywhere.
- **Flag key inside the hash:** otherwise the first 10% of users would be
  the same people for every flag, and they'd get every experimental
  feature at once. `TestBucketDiffersPerFlag` asserts two flags' on-sets
  overlap only at the chance level.
- **FNV-1a, not SHA-256:** rollouts need speed and decent distribution,
  not cryptographic strength. FNV-1a is ~27 ns/op with zero allocations
  here. The honest caveat: buckets are predictable — if users could game
  their subject ID to get into a rollout, you'd want a keyed hash
  (HMAC) with a server secret. For feature flags behind real auth, the
  subject ID isn't user-controlled.
- **Distribution check:** the demo shows 25% → 25.63% and 50% → 49.64%
  over 10,000 synthetic subjects, and `TestRolloutDistribution` asserts
  within 2 percentage points at seven percentages. (Std. dev. at p=0.25,
  n=10,000 is ~0.43pp, so 2pp is a ~4.6-sigma band — it won't flake, but
  it catches a broken hash or a threshold bug.)

## Evaluation order, and why

1. Disabled → off. The kill switch must beat everything, including
   targeting — when a feature is melting production at 3 a.m., "off"
   means off.
2. Targeting rules (AND) → on. Explicit intent ("pro plan in US/CA gets
   it") beats the statistical rollout.
3. Percentage rollout.
4. Default off.

Every result returns a `reason` (`targeting_match`,
`percentage_rollout`, `default_off`, `flag_disabled`, `flag_not_found`)
and the subject's `bucket`. In production, "the flag is off for me" is
undebuggable without the reason. Unknown flags return off with
`flag_not_found` and HTTP 200, deliberately: evaluation sits on the
caller's hot path, so a typo'd key should degrade to "feature off", not
an error every caller must handle. (Contrast with `GET /flags/{key}`,
which 404s — that's a management operation where the caller *should*
know.)

## Concurrency: mutex choices

- One `sync.RWMutex` guards the flag map + audit log. Reads
  (`Get`/`List`/`Evaluate` lookup) take the read lock; mutations take the
  write lock.
- `Evaluate` copies the flag out under the read lock and evaluates
  **unlocked** — evaluation is a pure function, so holding any lock
  through it would serialize the hot path for no reason.
- Metrics counters have a **separate** mutex, so counting an evaluation
  never contends with flag writers beyond the short lookup.
- Flags are **deep-copied** in and out (rules slices included), so a
  caller mutating a returned flag can't corrupt store state. There's a
  test that tries exactly that.
- `TestStoreConcurrentUse` runs 8 goroutines evaluating/reading while
  another updates the flag, then asserts the metric count is exact. CI
  runs everything with `-race`.

Why not `sync.Map` or atomics everywhere? The workload is
read-heavy with tiny critical sections; an RWMutex is simple, obviously
correct, and the benchmark shows evaluation itself is ~74 ns. Atomics
would help the counters, but the per-flag/per-reason maps need a lock
anyway. If profiling showed lock contention at real scale, the next step
would be copy-on-write snapshots (`atomic.Pointer` to an immutable map,
swapped on mutation) making evaluation fully lock-free — worth naming as
the scaling path, not building speculatively.

## Persistence: atomic JSON writes

Every mutation rewrites `switchyard.json` via: write temp file in the
same directory → `fsync` → `rename` over the target. Rename is atomic on
POSIX, so a crash leaves the old file or the new file, never a torn one.
Same-directory matters: rename across filesystems isn't atomic (and may
not even work). A corrupt file at startup is a hard error, not a silent
reset to empty — silently dropping every flag would be far worse than
refusing to start.

Honest limits: rewriting the whole file per mutation is O(flags + audit)
and the audit log grows unboundedly. Fine at this scale; a real system
moves to a database with the audit log as an append-only table. Metrics
are intentionally **not** persisted — they describe this process.

## API design decisions

- Go 1.22+ `net/http` pattern routing (`"POST /flags/{key}"`) instead of
  a framework — the stdlib now covers method + path params, and wrong
  methods get a correct 405 for free.
- Strict JSON decoding: `DisallowUnknownFields` (a typo'd `percent`
  field fails loudly instead of silently creating a 0% flag) and a 1 MB
  body cap.
- Store errors are sentinel values (`ErrNotFound`, `ErrExists`,
  `ErrInvalid`) wrapped with context and mapped to 404/409/400 in one
  place — no string matching on error messages.
- `PUT` is wholesale replacement; a body key that disagrees with the
  path key is a 400 rather than a silent rename.

## Likely interview questions

**"How would this scale to multiple instances?"**
Evaluation already scales — it's stateless, so N instances behind a load
balancer agree on every subject. What doesn't scale is flag *management*:
each instance has its own JSON file. Fix: move flags + audit to Postgres
(or distribute config via polling/SSE to in-memory copies). The store
interface is the seam; the engine wouldn't change.

**"What if a user must be forced in/out individually?"**
Targeting rules on an attribute (e.g. `user_id in [...]`) cover small
lists today. A real allowlist/denylist feature would be a rule type
checked before percentage, same layering as targeting.

**"How do you roll back a bad rollout?"**
Set `enabled: false` — the kill switch is checked first and takes effect
on the next evaluation. Or lower the percentage; because buckets are
deterministic, lowering shrinks the set predictably from the top of the
bucket range. The audit log shows who changed what, with before/after.

**"Why not just use LaunchDarkly / Unleash?"**
In production, probably should. This project exists to understand the
mechanism those tools are built on — consistent bucketing, rule layering,
kill switches, audit — and to do it in idiomatic Go with no dependencies.

**"Where are the race conditions / what breaks first?"**
The store is the only shared state and it's mutex-guarded and
race-tested. First things to break at scale: whole-file persistence
writes, unbounded audit growth, and metrics-map growth from evaluating
typo'd flag keys (each new key adds a counter entry — a real deployment
would cap or bucket unknown keys).

**"How accurate is a 1% rollout with real (non-synthetic) IDs?"**
Accuracy depends on hash distribution over the actual ID space, not on
the IDs being synthetic — sequential IDs like `user-0..9999` are actually
a decent stress test since they're maximally similar strings. The
distribution test covers 1% explicitly.

## File map for a code walkthrough

- `internal/flags/engine.go` — bucket + evaluation order (start here)
- `internal/flags/flag.go` — model, rule matching, validation
- `internal/flags/store.go` — locking, persistence, audit, metrics
- `internal/api/server.go` — routing, strict decoding, error mapping
- `internal/demo/demo.go` — the one-command proof of the properties
- `internal/flags/engine_test.go` — stickiness / monotonicity /
  distribution property tests + benchmarks
