# Goal 0038 (M3) — One Lease Predicate and Production Run Fence Semantics

Status: provisional — refine before activation

**Prerequisite:** [M2](0037-checker-trace-conformance.md) accepted. Align the model to production (D2), not production to the current model. Carry the exact expiry-boundary choice from M2; changing the production expiry contract or adding automatic crash re-admission is out of scope without an explicit amendment.

## Done when

- One `Execution.Fence` lease predicate and its SQL counterpart enforce the same boundary at all callers; `WriterLock` composes `Execution.Fence`. `git grep -n 'defp verify_authority!' -- control/lib` exits `1`. `git grep -nE 'after\?\(.*lease\.expires_at|l\.expires_at\s*[<>]=?' -- control/lib` matches only the two shared predicate definitions, if any.
- The model represents memory-only run tokens, lease expiry and OS process-tree stop on restart; `runtime_epoch` is an identity field, not a simulated instance epoch. No automatic lease-expiry re-admission: `git grep -n 'currentEpoch' -- specs/quint/run_fence.qnt` and `git grep -n 'crash_requeue' -- specs/quint control/test` both exit `1`.
- Must-fail: production-seam tests reject stale progress past the agreed expiry boundary and reject use of a superseded identity, without rewriting `leases.runtime_epoch`, `runs.state`, or `execution_requests.state`. The exact-boundary agreement test and Run Fence replay pass. Both `--group formal --json` and `--group control --json` exit `0`.
