# Goal 0044 — Reconcile Historical Run Stops and Retire Legacy Replay

Status: provisional — revalidate before activation
Cycle Budget: 8-12h (justified: migration, exact replay, and removal of old proof stores must land together; max 24h full cycle)

**Prerequisite:** [0039 (M4)](0039-immutable-run-stops.md) accepted and the
[D0 freeze](README.md#execution-lifecycle-queue) lifted. Follow the
[release seam design](../design/architecture-refactor-v2.md#5-protocol-simplification--formal-verification-00320034)
and [structured evidence policy](../adr/0004-structured-gate-evidence.md).

## Outcome

Retire legacy Control stop storage and replay after reconciling the complete, authenticated
history that M4 deliberately left untouched. [D8 (2026-12-25)](../adr/0005-control-daemon-execution-lifecycle.md)
stores complete authenticated evidence as an append-only `run_stops_legacy` set keyed by
`(run_id, launch_id, receipt_id, source)`, with the original proof. Exact authenticated replay
matches any member; never select a winner, reconstruct missing authority, or infer evidence from
daemon journals. Current stop facts and barriers retain their behavior until D1/D4 cutover.
The [0049c](0049c-derived-pause-and-drain.md) cutover records `legacy_retired` for pre-cutover
writers without *any* retained evidence, separately from this set. It is not replay evidence
and must not satisfy a legacy physical stop guard.

## Done when (provisional)

- A PostgreSQL 18 upgrade from M4 retains both sides of a pre-upgrade authenticated switch/claim/release
  collision, deduplicates exact duplicates, and inserts no evidence for missing or bare-only proofs.
  An executable replay matrix exercises each original receipt and a wrong-proof or wrong-fence control,
  reading the complete evidence set and verifying no live claim or handoff mutates on replay.
- The upgraded schema has neither `worktree_claims.last_stop_proof` nor
  `agent_switch_handoffs.stop_receipt_sha256`. `git grep -n -e last_stop_proof -e
  stop_receipt_sha256 -e verified_handoff_release -e clear_pausing_tasks -- control/lib`
  exits `1`; exact release and switch receipt replays no longer consult the legacy fallback chain.
- Must fail: the collision upgrade/replay test exits nonzero when a mutant drops one of two
  authenticated proofs or uses a conflicting proof to authorize a successful replay. The
  result distinguishes a rejected replay from a migration or fixture setup failure.
- `bun run .harness/check.ts --group control --json` exits `0` on the final head, including
  the existing successor-release replay and launch-bound pause regressions. Exercise migrations
  on local PostgreSQL 18 only. No daemon, wire, deployment, or unrelated release work. Revalidate
  the retained historical authority before activation. Stop on a missing input, conflicting premise,
  or 24 hours active; report external wait separately.
