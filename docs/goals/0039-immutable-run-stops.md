# Goal 0039 (M4) — Immutable Run Stops and Derived Pause Barrier

Status: provisional — refine before activation

**Prerequisite:** [M3](0038-run-fence-production-semantics.md) accepted. Establish the exact migration/backfill input population from the existing drain and attestation gate before activation. Control-only; no wire bump.

## Done when

- The first accepted stop proof inserts one immutable `run_stops` fact per run for direct release, stop proof, or switch completion. Later requests compare the canonical digest of `(run_id, fence, stop_proof)`; exact replay returns `replayed: true` across paths, different proof returns `idempotency_conflict`, and neither mutates the stop fact. The pause barrier refers to one run and is open only if that run has no stop fact. Backfill from legacy proofs and settled handoffs after attested drain with no pending releases.
- `git grep -nE 'last_stop_proof|stop_receipt_sha256|verified_handoff_release|clear_pausing_tasks' -- control/lib` exits `1`. Existing cross-path switch and takeover order tests in `workrooms_switches_test.exs` and `gdd_takeover_test.exs` pass. Exact old-owner replay still succeeds after a successor acquires and releases. StreamData exercises `drop_ack`, `replay_release`, and `release_before_pause` and asserts I1–I4 over 1,000 runs.
- Must-fail: change any bound fence/proof identity on an old release after successor acquisition and prove the structured conflict without mutating the claim, pause target, or stop fact. `bun run .harness/check.ts --group control --json` exits `0`.

## Inputs from PR #444

Use [the pinned claim test cases](https://github.com/wxxb789/symmetry/blob/337a1e2c5a24149ecd4e4b5acf89976008c10a02/control/test/workrooms_claims_test.exs) as inputs where they depend on a durable stop fact: bind replay to the original complete fence/proof even after the mutable claim no longer carries it, and cover pre-migration bare proofs without inventing missing identity. Do not copy the proposed replacement envelope or its rule that exact legacy replay must always fail; the backfill and the new digest contract determine the outcome. See [M7](0042-release-seam-model.md) for the I1/I4 statements.

- **Replay after a successor releases:** Exercise the original fence after both direct releases and when the original stop came through switch completion. The immutable fact, not whichever claim or handoff record happened to survive, decides the outcome.
- **Pre-upgrade bare receipt:** Preserve the fail-closed case with no authenticated source for the missing fence. Separately exercise a bare receipt with matching authoritative handoff evidence so a supported backfill can reconcile it without inventing identity.
