# Goal 0044 — Reconcile Historical Run Stops and Retire Legacy Replay

Status: provisional — refine before activation

**Prerequisite:** [0039 (M4)](0039-immutable-run-stops.md) accepted. Follow the
[release seam design](../design/architecture-refactor-v2.md#5-protocol-simplification--formal-verification-00320034)
and [structured evidence policy](../adr/0004-structured-gate-evidence.md).

## Outcome

Retire legacy Control stop storage and replay after reconciling the complete, authenticated
history that M4 deliberately left untouched. The old wire could retain a switch stop and
a direct release with the same `(run_id, launch_id)` but different receipts. Neither source
is a winner merely because it is newer, comes from a particular path, or appeared first in
the migration. Refine this goal after the owner decides how callers distinguish, replay,
or explicitly retire those historical receipts without weakening the authority boundary.
Do not infer evidence from daemon journals. New per-launch stop facts and pause barriers,
including the separate fail-closed guard for unbound writers, must retain their behavior.

## Done when (provisional)

- A PostgreSQL 18 upgrade from M4 handles a pre-upgrade authenticated switch/claim/release
  collision, a duplicate of the same evidence, and missing historical evidence. An executable
  replay matrix checks the approved outcome for each retained receipt against the exact
  pre-upgrade inputs. The upgrade accounts for both colliding proofs; it does not silently
  pick a winner or discard evidence.
- The upgraded schema has neither `worktree_claims.last_stop_proof` nor
  `agent_switch_handoffs.stop_receipt_sha256`. `git grep -n -e last_stop_proof -e
  stop_receipt_sha256 -e verified_handoff_release -e clear_pausing_tasks -- control/lib`
  exits `1`; exact release and switch receipt replays no longer consult the legacy fallback chain.
- Must fail: the collision upgrade/replay test exits nonzero when a mutant drops one of two
  authenticated proofs or uses a conflicting proof to authorize a successful replay. The
  result distinguishes a rejected replay from a migration or fixture setup failure.
- `bun run .harness/check.ts --group control --json` exits `0` on the final head, including
  the existing successor-release replay and launch-bound pause regressions. Exercise migrations
  on local PostgreSQL 18 only. No daemon, wire, deployment, or unrelated release work.
