# Goal 0044 — Reconcile Historical Run Stops and Retire Legacy Replay

Status: completed in [#489](https://github.com/wxxb789/symmetry/pull/489)
Cycle Budget: 8-12h (justified: copying without switching replay cannot prove preserved authority, and dropping the old stores before switching breaks recovery; review covers both sides of the atomic schema change; max 24h full cycle)

**Prerequisite:** [0039 (M4)](0039-immutable-run-stops.md) accepted and the
[D0 freeze](../README.md#execution-lifecycle-queue) lifted. Follow the
[release seam design](../../design/architecture-refactor-v2.md#5-protocol-simplification--formal-verification-00320034)
and [structured evidence policy](../../adr/0004-structured-gate-evidence.md). Both prerequisites
are on main ([#472](https://github.com/wxxb789/symmetry/pull/472),
[#481](https://github.com/wxxb789/symmetry/pull/481)); this goal can land independently of `0048b`.

## Outcome

Retire legacy Control stop storage and replay after reconciling the complete, authenticated
history that M4 deliberately left untouched. [D8 (2026-12-25)](../../adr/0005-control-daemon-execution-lifecycle.md)
stores complete authenticated evidence as an append-only `run_stops_legacy` set keyed by
`(run_id, launch_id, receipt_id, source)`, with the original proof. Exact authenticated replay
matches any member; never select a winner, reconstruct missing authority, or infer evidence from
daemon journals. Current stop facts and barriers retain their behavior until D1/D4 cutover.
Historical release replay does not replace a first release while that Run still owns or fences
the claim. A settled handoff (including a superseded handoff with an accepted proof) can support
release replay, but a switch-stop ACK requires its own exact recorded full body or digest.
The [0049c](0049c-derived-pause-and-drain.md) cutover records `legacy_retired` for pre-cutover
writers without *any* retained evidence, separately from this set. It is not replay evidence
and must not satisfy a legacy physical stop guard.

The migration and both replay paths form one independently mergeable cut: a copy-only release
leaves the old authority in place, and removing it separately creates a recovery gap. No daemon,
wire, lease/expiry, deployment, or derived pause/drain changes. `launch_id` and `receipt_id`
remain on the existing wire until `0049b`.

## Done when

1. `cd control && mix test test/run_stops_backfill_test.exs` exits `0` on PostgreSQL 18. The
   test upgrades the M4 schema with retained claim envelopes and accepted switch handoffs,
   including multiple launches of one Run, colliding receipts, and a repeated release projection.
   It reads back the exact provenance set and original proofs: one row per source identity,
   no evidence for missing, overwritten, or bare-only proofs. Existing `run_stops` facts are
   unchanged; migration does not create stop facts for the colliding launch or settle a writer.
2. The same test exercises the production release and switch-stop receipt paths after upgrade.
   Each exact authenticated receipt replays, including the release projection of a switch stop;
   altered proof, fence, switch body or owning instance is rejected. Claim, handoff and stop
   facts are unchanged across all replays/rejections, including under a live successor.
   An old receipt for a Run that still owns the claim cannot release it; the exact current
   receipt still performs the first release even when the historical launch collides.
3. PostgreSQL catalog assertions verify the upgraded schema has neither
   `worktree_claims.last_stop_proof` nor `agent_switch_handoffs.stop_receipt_sha256`.
   `git grep -n -e last_stop_proof -e stop_receipt_sha256 -e verified_handoff_release -e clear_pausing_tasks -- control/lib`
   exits `1` (no matches).
4. **Must fail:** against the same upgrade/replay fixture, omitting one eligible source fails the
   set equality assertion, and accepting a nonmatching retained variant fails the typed replay
   rejection assertion. Run each isolated mutant and record the failed assertion separately
   from migration, compilation, and fixture setup failures.
5. `bun run .harness/check.ts --group control --json` exits `0` on the final head, including the
   existing successor-release replay and launch-bound pause regressions. Exercise the migration
   only on PostgreSQL 18 test databases. Stop on missing input, conflicting historical authority
   not covered by D0–D9/e5080, or 24 hours active; report external wait separately.
