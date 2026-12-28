# Goal 0034b — Collaboration Ledger II: Epoch Budgets & Termination Bound

Status: completed in [#476](https://github.com/wxxb789/symmetry/pull/476)

**Prerequisite:** `0034a` accepted. Use its production test seam; no new Quint spec or formal trace replay under [D1](../../design/architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).

## Done when

- ExUnit and StreamData on PostgreSQL 18 exercise human and zero-hop automation epochs, multi-target `wake` XOR `steer` dispositions, explicit-only Thread targeting, and overlapping epochs against the production workroom and admission APIs. An unmentioned Thread post wakes nobody; the initial addressed target in a main room can run with a zero hop budget.
- Persisted outcomes preserve I2: old-epoch replies never spend a newer epoch's credits; credit is never negative; `logical_turns(E) <= (|T_0| + max_agent_hops) * (1 + max_reconcile_attempts)` and `physical_runs(E) <= logical_turns(E) * max_physical_attempts`, with both attempt limits at `2`.
- Must-fail: attempts to schedule an extra agent hop after exhaustion or to debit a new epoch from an old-epoch reply create no extra runnable request and leave the disallowed debit unapplied. Assert request counts and persisted credit, not diagnostic strings. `bun run .harness/check.ts --group control --json` exits `0`; the exact-head Control job succeeds.
