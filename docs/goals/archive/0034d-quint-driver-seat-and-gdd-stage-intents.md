# Goal 0034d — Collaboration Ledger IV: Driver Seat & GDD Stage Intents

Status: completed in [#478](https://github.com/wxxb789/symmetry/pull/478)

**Prerequisite:** `0034c` accepted. Verify `Workrooms.Driver` and `Gdd.Intents` on PostgreSQL 18 with executable tests; no new Quint spec or formal trace replay under [D1](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).

The writer cases use a Task bound by SQL, not a product Bind flow. The stop/pause case uses three
launches of one Run to exercise Control. That is not a product contract; [0047c](0047c-one-launch-per-run.md)
rewrites the case as two Runs with one launch each. Driver CAS and Stage Intent coverage are unchanged.

## Done when

- Tests show Take Driver requires the current `(driver_user_id, driver_revision)`, Pause & Take Over requires the current `driver_revision` and `mode_generation`, every successful driver change advances the revision, and mere viewing/presence never changes ownership.
- Admission binds the stored `(mode_generation, contract_rev, check_policy_sha256, bundle_revision_id, subject_commit_oid)` and `action_key`. Takeover before admission can supersede stale work; takeover after admission cannot cancel the admitted intent. Crash/retry and exact same-run reconciliation produce at most one externally observed effect per intent. Simulate the effect provider with a counting fixture, not a second ledger.
- Must-fail: stale driver commands leave the revision unchanged; stale-generation admission and other-run re-admission cannot issue an external effect. Assert durable records and effect counts, not console text. `bun run .harness/check.ts --group control --json` exits `0`; the exact-head Control job succeeds.
