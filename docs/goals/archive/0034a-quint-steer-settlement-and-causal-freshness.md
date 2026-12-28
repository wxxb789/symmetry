# Goal 0034a — Collaboration Ledger I: Steer Settlement & Causal Freshness

Status: completed in [#473](https://github.com/wxxb789/symmetry/pull/473)

**Prerequisite:** `0033b` accepted. This goal does not depend on superseded `0033c` or the migration of the formal gate.

Verify the production Control seams with ExUnit and StreamData on PostgreSQL 18, reusing the existing property suite. Under [the revised formal scope](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034), do not add a Quint spec, trace replay, or second ledger implementation.

## Done when

- Tests drive `Workrooms.Command`, `Workrooms.Steering`, `Workrooms.Messages` and `Workrooms.Admission`. A post yields exactly one steer or runnable `wake` per target; `applied`, `not_applied_proven`, and `unknown` settle without double execution. Conversion is exactly once on proven non-application; `unknown` is held, not reissued. Late `applied` replay never reopens a settled turn.
- Tests assert `observed_room_seq` advances contiguously, only on the turn seed or a verified in-turn receipt, not on dispatch or after turn settlement. Published reply sequence `S` requires `observed_room_seq == S - 1`; a stale reply yields a sequenced held draft, at most two `:readonly` reconciliations, then `held_for_human`.
- Exact scoped `client_command_id`/canonical-digest replay changes nothing; a different digest returns the closed error code `idempotency_conflict`.
- Must-fail: a stale reply cannot publish and a receipt that skips a sequence cannot advance the watermark. Assert the actual outcomes and unchanged persisted state, not error messages. `bun run .harness/check.ts --group control --json` exits `0` and the exact-head Control job succeeds.
