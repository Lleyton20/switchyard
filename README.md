# Switchyard

**Feature flags with consistent percentage rollouts — Go, stdlib only.**

Switchyard lets you ship a feature to 25% of users, know that exactly the
same users stay in tomorrow, raise it to 60% without kicking anyone out,
force it on for pro-plan accounts, and kill it instantly if something
breaks — with an audit log of every change. It is a single Go binary with
zero external dependencies (`go.mod` has no `require` lines): the HTTP
server, routing, JSON, hashing, and tests are all standard library.

The core idea is one line: a subject's bucket is
`FNV-1a(flagKey + ":" + subjectID) mod 10000`, and a `p%` rollout includes
buckets `[0, p*100)`. No assignment table, no database lookup on the hot
path — any instance computes the same answer for the same subject, and
raising the percentage only ever adds subjects.

## Demo

One command, synthetic subjects, no server or files involved:

```bash
go run ./cmd/switchyard -demo
```

Real captured output:

```text
Switchyard demo (synthetic subjects user-0..user-9999, in-memory store)

Rollout accuracy   new-checkout at 25%: 2563/10000 subjects on (25.63%)
                   beta-search  at 50%: 4964/10000 subjects on (49.64%)
Stickiness         re-evaluating all 10000 subjects flipped 0 results
Monotonicity       raising new-checkout 25% -> 60%: 3410 subjects joined, 0 flipped out (now 59.73% on)
Targeting          pro-dashboard (0% rollout): plan=pro,country=US -> true (targeting_match); plan=free -> false (default_off)
Safe defaults      disabled flag -> false (flag_disabled); unknown flag -> false (flag_not_found)
Example            beta-search for user-42: bucket 2396/10000, value true, variant "treatment-b", reason percentage_rollout

Metrics after demo: 60005 evaluations across 4 flags; audit log holds 5 entries
```

## Quickstart

Requires Go 1.23+ (uses `net/http` method-and-pattern routing).

```bash
go run ./cmd/switchyard -addr :8080 -data switchyard.json
```

Create a flag — 25% rollout, always on for `plan=pro`:

```bash
curl -X POST localhost:8080/flags \
  -H 'Content-Type: application/json' \
  -H 'X-Actor: lleyton' \
  -d '{
    "key": "new-checkout",
    "description": "Redesigned checkout",
    "enabled": true,
    "percentage_rollout": 25,
    "targeting_rules": [
      {"attribute": "plan", "operator": "equals", "values": ["pro"]}
    ]
  }'
```

Evaluate it (same subject, different attributes — targeting wins over the
rollout, and the bucket is identical because it depends only on the flag
key and subject ID):

```bash
curl -X POST localhost:8080/evaluate \
  -d '{"flag_key":"new-checkout","subject_id":"user-42","attributes":{"plan":"free"}}'
# {"flag_key":"new-checkout","subject_id":"user-42","value":false,"reason":"default_off","bucket":4950}

curl -X POST localhost:8080/evaluate \
  -d '{"flag_key":"new-checkout","subject_id":"user-42","attributes":{"plan":"pro"}}'
# {"flag_key":"new-checkout","subject_id":"user-42","value":true,"reason":"targeting_match","bucket":4950}
```

Flags and the audit log persist to `switchyard.json` (atomic
temp-file-plus-rename writes) and reload on restart. Pass `-data ""` for
an in-memory-only run.

## How evaluation works

Order matters — this is the same layering production flag systems use:

1. **Disabled → off** (`flag_disabled`). The kill switch beats everything.
2. **Targeting rules all match → on** (`targeting_match`). Rules combine
   with AND; operators are `equals` (one value) and `in` (value list),
   e.g. `plan equals pro` and `country in [US, CA]`.
3. **Percentage rollout → on iff bucket < percentage × 100**
   (`percentage_rollout`). 10,000 buckets give 0.01% granularity and make
   the percentage math exact.
4. **Otherwise off** (`default_off`).

An unknown flag is not an error: evaluation returns `value: false` with
reason `flag_not_found`, so a typo'd key degrades to "feature off" instead
of breaking the caller. Every result carries its `reason` and `bucket`,
because "off because disabled" and "off because outside the rollout" need
different responses when debugging. Flags may also carry an optional
string `variant` (e.g. `"treatment-b"`) returned when the value is on.

Two properties fall out of the bucket construction and are pinned by tests:

- **Stickiness** — same subject, same flag, same result, forever, with no
  stored assignment.
- **Monotonicity** — raising the percentage never flips an included
  subject out; the included set only grows. Lowering it shrinks from the
  top of the bucket range, deterministically.

Including the flag key in the hash means bucketing is independent per
flag: being in the first 10% of one rollout does not put you in the first
10% of every rollout.

## API

| Method | Path | Description |
|---|---|---|
| `POST` | `/flags` | Create a flag (201; 409 if the key exists) |
| `GET` | `/flags` | List all flags, sorted by key |
| `GET` | `/flags/{key}` | Get one flag (404 if missing) |
| `PUT` | `/flags/{key}` | Replace a flag wholesale |
| `DELETE` | `/flags/{key}` | Delete a flag (204) |
| `POST` | `/evaluate` | `{flag_key, subject_id, attributes}` → `{value, variant, reason, bucket}` |
| `GET` | `/audit` | Audit log, oldest first |
| `GET` | `/metrics` | Evaluation counters: total, per flag, per reason |
| `GET` | `/healthz` | Liveness probe |

Validation: keys must match `[A-Za-z0-9][A-Za-z0-9_-]*` (max 64 chars),
`percentage_rollout` must be 0–100, rule operators must be `equals`/`in`
with the right number of values. Bad input returns `400` with a JSON
`{"error": "..."}` body; unknown JSON fields are rejected so typos fail
loudly. Send `X-Actor: <name>` on mutations to label audit entries
(defaults to `"api"`).

## Architecture

```mermaid
flowchart LR
    Client -->|HTTP JSON| API["internal/api<br/>net/http mux (1.22+ patterns)"]
    API --> Store["internal/flags Store<br/>RWMutex-guarded map"]
    Store --> Engine["Evaluation engine<br/>pure function, FNV-1a bucket"]
    Store -->|atomic temp + rename| Disk[("switchyard.json<br/>flags + audit log")]
    Store --> Metrics["Evaluation counters<br/>total / per-flag / per-reason"]
    Demo["cmd/switchyard -demo"] --> Store
```

- `internal/flags` — flag model + validation, the pure evaluation engine,
  and the concurrency-safe store (persistence, audit, metrics). No HTTP
  knowledge, so the engine is unit-tested and benchmarked directly.
- `internal/api` — thin HTTP layer: decode, validate shape, map store
  errors to status codes, encode.
- `internal/demo` — the synthetic-data demo above.
- `cmd/switchyard` — flags (`-addr`, `-data`, `-demo`), server timeouts,
  wiring.

Concurrency design: evaluations copy the flag out under a read lock, then
evaluate unlocked — evaluation is pure, so the hot path never serializes
behind a writer. Metrics counters use their own mutex. The test suite runs
with `-race` in CI, including a concurrent evaluate/read/write test.

## Performance

Measured on the development machine (AMD EPYC, Go 1.23.4), with
pre-generated subject IDs so the benchmark measures evaluation, not string
formatting:

```text
BenchmarkEvaluate-4   ~74 ns/op   0 B/op   0 allocs/op
BenchmarkBucket-4     ~27 ns/op   0 B/op   0 allocs/op
```

`BenchmarkEvaluate` includes two targeting rules that miss and fall
through to the rollout hash. Reproduce with
`go test ./internal/flags/ -run '^$' -bench . -benchmem`.

## Tests

```bash
go vet ./...
go test ./... -count=1 -race
```

Coverage highlights: bucket stability and per-flag independence,
stickiness over 10,000 subjects, monotonicity across every 5% step from
0 to 100, rollout distribution within 2 percentage points at seven
percentages, targeting-rule semantics, validation table tests, CRUD +
persistence round-trip (including "no temp files left behind" and
corrupt-file rejection), audit-log contents, metrics counts, concurrent
use under the race detector, and HTTP handlers via `httptest`
(status codes, error bodies, actor header, method-not-allowed).

## What this demonstrates

| Skill infra/platform postings ask for | Where it lives here |
|---|---|
| Go (stdlib fluency, no framework crutch) | Entire service; zero dependencies |
| Consistent hashing / deterministic bucketing | `internal/flags/engine.go`, monotonic rollout proof in tests |
| Concurrency (mutexes, race detector) | `Store` locking design; `-race` CI; concurrent-use test |
| HTTP API design | Method-pattern routing, status-code mapping, strict JSON decoding, error shape |
| Persistence & crash safety | Atomic temp-file + fsync + rename; corrupt-file rejection |
| Observability basics | `/metrics` counters per flag/reason, `/healthz`, reason-coded results |
| Auditability | Append-only audit log with before/after snapshots, persisted |
| Testing & benchmarking | Property-style tests (stickiness, monotonicity, distribution), `BenchmarkEvaluate` with 0 allocs |

## Limitations (honest list)

- **Single-node.** State lives in one process's memory plus a JSON file.
  Two instances would diverge. A multi-node version needs shared storage
  (e.g. Postgres) or a config-distribution layer; evaluation itself is
  already stateless, so only flag *management* needs coordination.
- **No authentication or authorization.** `X-Actor` is a self-declared
  label for the audit log, not a verified identity. Do not expose this
  beyond a trusted network as-is.
- **No SDKs / streaming updates.** Clients call `/evaluate` per check;
  there is no client library, polling cache, or SSE push like LaunchDarkly.
- **Boolean + one variant string.** No multivariate weights, prerequisites
  between flags, scheduling, or percentage-of-attributes bucketing
  (bucketing is by subject ID only).
- **FNV-1a is not cryptographic.** Buckets are predictable if you know the
  flag key and subject ID. Fine for rollouts; wrong tool for anything
  adversarial.
- **Metrics are process-local** and reset on restart, by design.

## License

MIT — see [LICENSE](LICENSE).
