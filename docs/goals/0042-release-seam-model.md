# Goal 0042 (M7) — Bounded Release-Seam Model

Status: completed in [#475](https://github.com/wxxb789/symmetry/pull/475); any replacement is a separate goal.
Cycle Budget: 8-16h (justified: checker evidence and the release/ACK failure boundary must land together; max 24h full cycle)

**Prerequisite:** [M3](0038-run-fence-production-semantics.md), [M4](0039-immutable-run-stops.md), and [M6](0041-structural-drain-and-outbox-sequence.md) accepted.
**Core Design:** [D1](../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034) and [D3](../adr/0004-structured-gate-evidence.md).

## Purpose and bounds

This model checks the then-shipped Control release/ACK seam for one enrolled daemon, one physical worktree, and two launches
of the same run. Full authenticated `(run_id, launch_id, fence, proof)` identities are abstracted as
distinct launch keys. Include an authorized switch stop and direct release delivery; do not model
switch staging, conversion, or completion. Model an exact local journal, Control claim and immutable
stop fact, the launch-scoped pause barrier, and request-correlated ACKs. A Control stop clears the
matching Control claim in the commit; the daemon can retain its stopped local claim until it records
the exact ACK. The physical pause barrier applies to its specific launch, not to terminal settlement,
the separate unbound pause guard, or general permission to resume GDD.

Allow one request slot per eligible launch and route and one ACK slot per launch, arbitrary selection
among populated slots, retry while an ACK is outstanding, one dropped request, one dropped ACK, and
one restart per side. Restart may lose volatile messages but preserves durable rows. Assume weak
fairness of each send and Control delivery slot, and of each launch's local ACK settlement. The
liveness input is a ready-to-release journal under stable authorization and available local storage.
There is no liveness claim for incomplete evidence, permanent local cleanup/credential failure,
or unlimited transport loss. Direct release recovery uses the `worktree_releases` journal; the
sequenced outbox orders switch receipt recovery, not direct release retries.

**Known production divergences (2026-12-25):**

1. `grant` precedes `start` and the model waits for a free local lock. The daemon can instead
   abandon a Control-admitted Run when its local lock is busy (G-ORD).
2. `markReady` cannot fail and is absent from `fairDelivery`; both liveness claims begin at
   `stopped` or `ready`. They do not prove evidence becomes ready after stop (G-E2E).
3. Two launches of one Run were reachable through the operator CLI and SQL-bound Control paths,
   not portal admission. D1 removes the multi-launch domain.

Retain this model and its negative controls as-is. It is not the reference for [0040](0040-one-wire-stop-proof.md).
The [replacement queue](README.md#execution-lifecycle-queue) follows the new lifecycle and wire.

**Non-goals:** new production state or wire behavior, historical collision reconciliation, the full
Agent Switch/Writer Lock state machine, the Run Fence checker model, and the collaboration ledger.

## Done when

- `specs/quint/release_seam.qnt` models the bounded domain above. TLC passes baseline safety:
  physical writers exclude one another; an accepted stop cannot retain or reacquire its Control
  claim; local ACK settlement cannot clear a different launch; exact release replay (including after
  a successor) responds as replay without changing the durable Control state. Executable scenarios
  reach pause before and after release, wrong-launch barrier retention, and lost-ACK restart/replay.
- TLC passes the weak-fairness properties: an accepted stop eventually clears its associated claims
  and physical pause barrier; a ready journal eventually reaches exact local acknowledgement.
- Must-fail: an `MC_` override restoring the pre-#448 rejection of direct replay after a verified
  switch stop exits `12` on the exact-replay invariant. An override dropping launch-bound barrier
  derivation exits `13` on accepted-stop liveness, not on parsing or deadlock. Require TLC-native,
  nonempty JSON traces on both controls. No model-maintained failure counter or set:
  `git grep -n 'violations' -- specs/quint/release_seam.qnt` exits `1`.
- Judging artifact: `bun run .harness/check.ts --group formal --json` exits `0` on the exact head,
  with positive safety and temporal search stats and both labeled negative controls. Use
  `SYMMETRY_TLC_TRACE_OUTPUT` to retain the checker traces outside the source tree. The existing
  Run Fence, release-time workflow, and executable integration boundaries remain unchanged.
- Stop if a reachable counterexample contradicts shipped behavior or a required native artifact is
  unavailable; do not add production transitions to make the model pass. Report active time and
  external wait separately and replan at 24 hours active. This model and its gate can merge alone.

## Property inputs from PR #444

- **I1, physical exclusion:** at most one live writer per physical worktree; read-only runs cannot claim it; normal reply, held reply, lease expiry and elapsed grace do not release the writer or clear a stop marker without verified same-owner evidence. Pause must remain bound to the original run. Reservations exclude new writers.
- **I4, stop-before-seed:** target B cannot start before durable `WaitStopped` proof for source A. Disconnect/timeout cannot free a switch-blocked claim, stale-generation receipts cannot advance a handoff, and at most one switch is active per worktree.

Source: [pinned Goal 0033c, PR #444](https://github.com/wxxb789/symmetry/blob/337a1e2c5a24149ecd4e4b5acf89976008c10a02/docs/goals/0033c-quint-writer-lock-and-agent-switch.md). Use the clauses crossing the release seam to inform the model; production integration and property tests still own the complete statements.
