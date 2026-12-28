# Goal 0026 — Elixir Execution.Fence, WriterLock & Workrooms.Command Deepening

Status: archived; completed in [#418](https://github.com/wxxb789/symmetry/pull/418).

## Context & Purpose

Elixir's core authority and collaboration invariants are currently duplicated across callers and have visibly diverged:
- The 6-tuple **Run Fence** has three verifiers with conflicting rules (`Runs` enforces `runtime_epoch` and re-verifies `lease_token` inside the locked transaction; `Workrooms.Support.authorize_fence!` treats `runtime_epoch` as optional and skips in-tx token re-verification; `WorkroomChannel` issues its own inline `FOR SHARE` lock and ownership query).
- The physical **Writer Lock** (`worktree_claims`) is queried directly across ~22 sites in 10 modules, and tests call a divergent `Workrooms.Claims.acquire/release` path that skips `access_mode == "writer"` enforcement.
- About 12 idempotent **Room Commands** hand-roll the same lock → digest → receipt → store → post-commit broadcast sequence with hand-constructed replay payloads, while `Workrooms.Support` (790 LOC) acts as a cross-context grab-bag bypassed around the shallow ~50-delegate `Workrooms` facade.

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Domain Glossary](../../GLOSSARY.md)

**Prerequisite:** Goal `0025` accepted. (Independent of Go Goals `0027`–`0031`, since Goal `0024` aligns mandatory `runtime_epoch` across both tiers.)

## Intended Advance

1. **Single 6-Tuple `Execution.Fence` (Mutate vs. Stream Modes):** `SymmetryControl.Execution.Fence` becomes the sole run-fence verifier across `Runs`, `Workrooms`, `Worktrees`, and `WorkroomChannel`, exposing two explicit lock modes so realtime streaming never contends on five-table exclusive locks:
   - `lock_and_verify!/4` (`mode: :mutate`): canonical five-table `FOR UPDATE` lock order (`task → room → run → execution_request → lease`), mandatory `runtime_epoch`, in-transaction `lease_token_sha256` verification, and `:live | :terminal_grace` windows;
   - `verify_stream!/3` (`mode: :stream_verify`): lightweight `FOR KEY SHARE` verification over `run` + `lease` for high-frequency realtime frames (`run:chunk`, `run:diff_update`), pulling all raw Ecto locks/queries out of `WorkroomChannel`.
2. **Single `Worktrees.WriterLock`:** One module owns every read and mutation of `worktree_claims`, relay-reservation exclusion, stop-proof release, and `pausing_until_stop_of_run_id` clearing; the test-only `Workrooms.Claims.acquire/release` bypass is deleted and all fixtures/tests cross the production seam.
3. **Deep `Workrooms.Command` Pipeline & Clean Module Boundaries:** One higher-order `Workrooms.Command.run/7` owns credential checks, canonical locking, idempotency receipts with exact stored replay, and post-commit PubSub notification via `Workrooms.Notify` (breaking domain → Web `Endpoint` coupling). The pass-through `Workrooms` and `Portal` facades are deleted and `Workrooms.Support` is dissolved into owning domain modules.

## Material Scope, Constraints & Assumptions

- Preserve exact PostgreSQL row-lock ordering to prevent deadlocks under concurrent run settlement, switch handoff, relay reservation, and redaction.
- Enforcing mandatory `runtime_epoch` on all run endpoints requires no backward-compatibility mode (clean break per `architecture-refactor-v2.md` §1); coordinate test fixtures accordingly.
- Keep `mix compile --warnings-as-errors` clean and all source files `<= 1,000 LOC`.

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, verify against Goal `0025`'s landed Ecto schemas and `SymmetryControlWeb.Protocol` error mapping, and confirm:
- all daemon/E2E tests carry `runtime_epoch` from Goal `0024`'s lockstep cutover so `--group containers` stays green without waiting on `0027`;
- high-frequency `WorkroomChannel` streaming frames use `verify_stream!/3` (`FOR KEY SHARE`) rather than five-table `FOR UPDATE`.

Expected completion evidence when activated:
- Single verifier proof: grep/tests confirm zero bypasses of `Execution.Fence` and zero direct `worktree_claims` writes outside `Worktrees.WriterLock`;
- Property and concurrency tests (`workrooms_invariants_property_test.exs`, `workrooms_claims_test.exs`, `workroom_channel_test.exs`, `runs` tests) verify full 6-tuple enforcement, post-auth token revocation under lock, and exact idempotent command replay;
- `Workrooms.Claims.acquire/release`, shallow `Workrooms`/`Portal` pass-through facades, and `Workrooms.Support` grab-bag are removed;
- `bun run .harness/check.ts --group control`, `--group contracts`, and `--group hygiene` pass green.
