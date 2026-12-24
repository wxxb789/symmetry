# Goal 0042 (M7) — Bounded Release-Seam Model

Status: provisional — refine before activation

**Prerequisite:** [M3](0038-run-fence-production-semantics.md), [M4](0039-immutable-run-stops.md), and [M6](0041-structural-drain-and-outbox-sequence.md) accepted. Bind finite bounds and fairness on the reachable delivery and retry actions before activation. Under [D1](../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034) this is a seam model, not the full Agent Switch/Writer Lock state machine or collaboration ledger.

## Done when

- `specs/quint/release_seam.qnt` models claim/stop fact, daemon journal, release and ACK drop/duplication/reordering, pause before or after release, and either side restarting. State invariants say a stopped run holds no claim, and replay changes no durable state. Under weak fairness, an accepted stop eventually clears every associated claim/barrier and a journaled release is eventually acknowledged. TLC exits `0` on the baseline, using [D3](../adr/0004-structured-gate-evidence.md) artifacts; `git grep -n 'violations' -- specs/quint/release_seam.qnt` exits `1`.
- Must-fail: an `MC_` override restoring pre-#448 replay exits `12`; an override dropping barrier derivation exits `13` on a temporal property. Collect TLC's own JSON counterexamples and exact exit statuses. `bun run .harness/check.ts --group formal --json` exits `0` with both controls detected.

## Property inputs from PR #444

- **I1, physical exclusion:** at most one live writer per physical worktree; read-only runs cannot claim it; normal reply, held reply, lease expiry and elapsed grace do not release the writer or clear a stop marker without verified same-owner evidence. Pause must remain bound to the original run. Reservations exclude new writers.
- **I4, stop-before-seed:** target B cannot start before durable `WaitStopped` proof for source A. Disconnect/timeout cannot free a switch-blocked claim, stale-generation receipts cannot advance a handoff, and at most one switch is active per worktree.

Source: [pinned Goal 0033c, PR #444](https://github.com/wxxb789/symmetry/blob/337a1e2c5a24149ecd4e4b5acf89976008c10a02/docs/goals/0033c-quint-writer-lock-and-agent-switch.md). Use the clauses crossing the release seam to inform the model; production integration and property tests still own the complete statements.
