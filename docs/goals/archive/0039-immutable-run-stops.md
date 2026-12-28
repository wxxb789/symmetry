# Goal 0039 (M4) — Immutable Run Stops and Derived Pause Barrier

Status: completed in [#472](https://github.com/wxxb789/symmetry/pull/472)

**Prerequisite:** [M3](0038-run-fence-production-semantics.md) accepted. Control-only; no wire changes, daemon changes, or deployment. Ship the migration and backfill as code; exercise them only on local PostgreSQL 18.

## Contract

- **Physical stops (e5022):** The first accepted stop proof for `(run_id, launch_id)` records an immutable `run_stops` fact in the transaction settling the claim. Direct release, switch stop proof, and switch completion use the same canonical digest of `(run_id, launch_id, fence, stop_proof)`: normalize the existing proof variants without discarding any fence identity. Exact stop replay returns `replayed: true` at the Control stop seam; a changed proof for the same incarnation returns `idempotency_conflict` without mutation. Existing wire envelopes and independent switch completion effects retain their meanings.
- **Pause (e5022, e5027):** A physical pause target captures the live claim's `(run_id, launch_id)` under lock. Its barrier is satisfied only by that exact stop fact. Neither a prior launch's stop, a replacement launch's stop, nor terminal settlement satisfies it. Stop-before-pause recognizes an already verified stop. M4 did not change admission, terminal settlement, or the existing fail-closed guard for a writer with no persisted physical claim. Terminal settlement is not stop evidence.
- **History (e5017, e5033):** After the existing drain and attestation gate reports no Control residuals or outstanding daemon releases, backfill only unambiguous authenticated evidence retained by Control: complete claim release envelopes and settled switch handoffs with a complete `from_fence` and matching stop proof, joined to the authoritative run and worktree. Insert one fact if all eligible sources for a key agree on the worktree and canonical tuple. If they disagree, insert none, leave both sources unchanged, and preserve their pre-upgrade replay behavior. A bare receipt supplies no missing fence or launch identity; the independent handoff is the source of any fact. An overwritten historical proof with no retained authoritative evidence stays a structured, non-mutating rejection. No daemon-journal recovery. Keep legacy columns and replay fallback for now; reconciliation and removal belong to [0044](0044-reconcile-historical-run-stops.md).

## Known defects retained by M4 (2026-12-25)

- A second launch under the same live Run can claim and release with a new `launch_id` (P-A/P-G).
  This is operator-CLI/SQL-bound behavior, not a guarantee; [0047c](0047c-one-launch-per-run.md) removes it.
- The old unbound pause guard leaves resume permanently blocked even after terminal settlement
  (P-B). The test in `gdd_takeover_test.exs` pins this defect, not desired semantics. [0047a](0047a-reject-unbound-writers.md)
  flips and renames it to prove `binding_required` prevents a new wedge, while existing unbound
  pauses still fail closed. [0047b](0047b-explicit-worktree-binding.md) adds explicit Bind. D4
  replaces the old guard.
- The lost-ACK/successor-launch control drives Control directly: normal daemon acquire refuses B
  until A's ACK clears the local lock (G-B3). Switch-import lock deletion was not probed. The test
  is not evidence of a normal daemon path. See the [probe inventory](../../evidence/symmetry-protocol-analysis-2026-12-25.md#appendix-a-probes-all-executed-all-pass-on-the-evidence-revision).

## Done when (historical)

- PostgreSQL 18 backfills one fact for each unambiguous key, deduplicates agreeing evidence, and leaves conflicting, bare-only, and overwritten evidence out of `run_stops`. New releases and switch stops use the immutable fact, never overwrite retained legacy proof fields, and do not clear a run-wide pause marker. Existing cross-path switch and takeover order tests pass. StreamData exercises `drop_ack`, `replay_release`, and `release_before_pause` and asserts I1–I4 over 1,000 runs.
- Historical regression pin (P-B): the unbound pause retained the target run without a `run_stops`
  fact or launch-bound barrier, so resume remained blocked after terminal settlement.
- Must-fail controls on PostgreSQL 18: produce a legacy collision through an authenticated switch stop and completion followed by a claim and release with the same `(run_id, launch_id)` and a different receipt; show migration succeeds after drain, neither retained proof changes, no fact wins the key, and both exact replays return the same results as before. Drop A's ACK, then release successor launch B under the same run and require A to return `replayed: true`. Pause with B as the physical owner and require A's stop not to open B's barrier. Demonstrate that an overwritten proof still rejects and that a changed proof or bound fence conflicts without mutating the claim, pause target, or immutable fact. Run isolated negative controls that reject the old collision-tripwire, dropped immutable replay, and run-only barrier behaviors.
- `bun run .harness/check.ts --group control --json` exits `0` on the final head. Judge by PostgreSQL-backed ExUnit assertions, scoped mutant exits, and [structured gate evidence](../../adr/0004-structured-gate-evidence.md).

## Inputs from PR #444

Use [the pinned claim test cases](https://github.com/wxxb789/symmetry/blob/337a1e2c5a24149ecd4e4b5acf89976008c10a02/control/test/workrooms_claims_test.exs) as inputs where they depend on a durable stop fact: bind replay to the original complete fence/proof even after the mutable claim no longer carries it, and cover pre-migration bare proofs without inventing missing identity. Do not copy the proposed replacement envelope or its rule that exact legacy replay must always fail; the backfill and the new digest contract determine the outcome. See [M7](0042-release-seam-model.md) for the I1/I4 statements.

- **Replay after a successor releases:** Exercise the original fence after both direct releases and when the original stop came through switch completion. The immutable fact, not whichever claim or handoff record happened to survive, decides the outcome.
- **Pre-upgrade bare receipt:** Preserve the fail-closed case with no authenticated source for the missing fence. Separately exercise a bare receipt with matching authoritative handoff evidence so a supported backfill can reconcile it without inventing identity.
