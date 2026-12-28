# Goal 0037 (M2) — Run Fence Conformance on Checker Traces

Status: completed in [#470](https://github.com/wxxb789/symmetry/pull/470)

**Prerequisite:** [M1](0036-structured-formal-gate.md) accepted. Keep the shared [formal scope](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).

**Handoff:** TLC 1.8.0 from Apalache 0.62.4 (Quint 0.35.0) writes `counterexample.state` as `[index, state]` pairs and `counterexample.action` as `[source, action, destination]` triples. The formal gate checks the full JSON against the checked-in traces. The JVM-free Control job reads these files directly. Equality is live for run progress, matching its existing production boundary (`now <= expires_at`); M3 applies that choice consistently. Restart and automatic re-admission are outside the M2 replay domain.

## Done when

- ExUnit replays TLC `-dumpTrace json` traces through the real Control seams on PostgreSQL 18, exercises both `r1` and `r2`, preserves the existing required closed error-code coverage, and derives expected results from model state. Keep `lastStep` for nondeterministic replay inputs; retire ITF traces and `lastCode` witness instrumentation only after replay no longer depends on them.
- Test time is injectable. The replay does not rewrite lease or run/request rows to simulate time, restart or crash; `git grep -n 'Repo.update_all(from(l in "leases"' -- control/test/run_fence_conformance_test.exs` exits `1`. Use production-reachable scenarios; do not simulate the unreconciled M3 behavior with row updates. A test at exactly `expires_at` exercises the boundary chosen for M3; settle that choice before activating M2, without making M3's implementation a prerequisite.
- Must-fail: a checker trace altered to carry a wrong action or an impossible expected outcome is rejected by replay with a failing ExUnit verdict. `bun run .harness/check.ts --group control --json` exits `0` on valid traces, and the exact-head Control CI job stays JVM-free.
