# Goal 0035a — Legacy-Fleet Compatibility Bridge I: Durable Selective Control Drain & Authoritative Affected-Fleet Inventory

Status: completed in [#446](https://github.com/wxxb789/symmetry/pull/446); bridge retired by
[0043](0043-retire-cutover-bridge.md) ([#497](https://github.com/wxxb789/symmetry/pull/497)).
Sizing: cohesive

Shipped in [PR #446](https://github.com/wxxb789/symmetry/pull/446). This is a historical bridge contract; the #444 receipt-format cutover it anticipated is superseded.

## Context & Purpose

Goal `0033c` (draft PR `#444`, frozen at `4c1f521f826182fd1c37d63316d984157e4d7db2`) hardens `SymmetryControl.Worktrees.WriterLock` so Control persists an authenticated `{run_id, fence, stop_proof}` envelope in `worktree_claims.last_stop_proof` instead of a bare `stop_proof`. That closes wildcard replay after `owner_fence` is cleared, and rejects replay against pre-upgrade bare rows fail-closed (`:worktree_claim_not_owned` / HTTP `409 worktree_claim_conflict`), because PostgreSQL contains no trusted persisted evidence capable of authenticating an unacknowledged bare release after the fact.

To upgrade an existing legacy daemon fleet safely without weakening post-upgrade receipt validation, Control first needs a **compatibility bridge** (`0035a` → `0035b`) that preserves the legacy bare `last_stop_proof` release format and authenticated in-flight settlement while adding the missing Control-side drain and inventory authority (`0035a`) and daemon-side read-only attestation, cutover gate, full multi-daemon rehearsal, and runbooks (`0035b`).

This first goal (`0035a`) delivers the Control-side authority half on `main`: durable, PostgreSQL-backed selective drain ("freeze new work and fleet identity mutations while allowing authenticated in-flight settlement and release to finish") plus an authoritative, unpaginated, multi-team affected-fleet inventory bound to the active drain epoch. It is independently mergeable, keeps the legacy release-receipt format intact so existing daemons remain compatible, and provides the exact Control contract Goal `0035b` builds upon.

Governing documents:
- [Symmetry v2 Core Design](../../design/README.md) ([Enduring Design Principles](../../design/README.md#enduring-design-principles) and [§6 Clean-Break Maintenance Cutover Fence](../../design/README.md#6-clean-break-maintenance-cutover-fence-v1--v2))
- [Collaboration & Context](../../design/collaboration-and-context.md) (§3.2 physical worktree locking, §6.2 Agent Switch)
- [Quality Gates](../../design/quality.md), [Domain Glossary](../../../GLOSSARY.md), [ADR-0001](../../adr/0001-typespec-protocol-seam.md), [ADR-0003](../../adr/0003-typescript-only-bun-pnpm-tooling.md)

**Prerequisite:** Goal `0033b` accepted (current `main`). No dependency on `0033c` / PR `#444` (which remains frozen in Draft while `0035a` and `0035b` land on `main`).

## Intended Advance

1. **Durable, PostgreSQL-persisted selective Control drain:** An explicit operator-controlled drain epoch persisted in PostgreSQL (surviving Control restarts and applying across replicas). While active, every supported entry point that creates new legacy runs, admits execution requests, acquires writer claims, initiates agent switches, or mutates instance enrollment/re-enrollment fails closed with a catalogued closed error code from `contracts/generated/errors.json`, while authenticated in-flight settlement and recovery endpoints continue to succeed on the legacy receipt format.
2. **Complete, authoritative affected-fleet inventory:** An unpaginated, multi-team, machine-readable inventory bound to the active drain epoch covering every unrevoked instance across all teams plus any revoked instance still referenced by `worktrees`, `worktree_claims`, active `runs` (`claimed`/`running`/`stopping`), active `agent_switch_handoffs`, or `tasks.pausing_until_stop_of_run_id`, together with explicit Control-side residual blockers (active owners, stop fences, active switches, active runs, and pausing tasks) and a drain state revision/token that changes if drain is exited, re-entered, or Control-side state mutates.
3. **Protocol & schema parity:** Any new or updated HTTP/wire endpoints, request/response schemas, and closed error codes are authored in `contracts/spec/*.tsp`, compiled cleanly to Draft 2020-12 JSON Schema / OpenAPI 3.1 / `protocol-manifest.json` / `errors.json`, and validated across Elixir `jsv`, Go `jsonschema/v6`, and Bun/TS `Ajv2020`.
4. **Legacy receipt preservation:** `WriterLock.release!/3` continues to accept and persist the existing pre-envelope `last_stop_proof` behavior on this bridge commit; no format change or bare-row fallback is introduced here.

## Material Scope, Constraints & Assumptions

- **Authority & fail-closed enforcement:** Drain enforcement must live inside Control's authoritative transactional/domain boundary (not merely an HTTP/proxy middleware) so direct calls to `Workrooms.Admission.admit_next/3`, `Worktrees.WriterLock.acquire!/4`, `Workrooms.Switches` switch initiation, and `Accounts.enroll_instance/2` / `re_enroll_instance/3` are blocked atomically under PostgreSQL transaction serialization alongside their HTTP routes.
- **No weakening of existing invariants:** Instance revocation (`Fence.verify_instance_active!/1`), 6-tuple Run Fence checks, Writer Lock ownership checks, and terminal grace/idempotency rules remain fully enforced during drain.
- **No invented observability:** Inventory must query PostgreSQL directly without relying on advisory Phoenix Presence, `/portal/api/fleet` (team-scoped, unrevoked-only, capped at 200), or heartbeat claims.
- **Out of scope for `0035a`:** Daemon-side read-only SQLite attestation, the host-level cutover readiness CLI/gate, the multi-daemon legacy → bridge → `#444` candidate upgrade rehearsal, and operator runbook cutover rewrites belong to Goal `0035b`. No production access, real deployment, tags, release publishing, or changes to PR `#444` or `0034a`–`0034e`.
- **Standalone mergeability & hygiene:** All hand-written files remain `<= 1,000` LOC; zero `.js`/`.mjs`/`.cjs` files and zero `npm`/`npx` CLI calls; existing Quint specs and `formal.yml` pass unchanged; no UI changes required.

## Done when

The run is complete when all of the following are demonstrated on the exact final commit in a local/CI test environment (real PostgreSQL 18 + Elixir 1.20/OTP 29 + Go + Bun/pnpm; zero production access), with exact commands, tool versions, commit SHA, and observed pass/fail outputs recorded in the final report:

1. **Durable selective Control drain persists across restart and blocks every new-work / identity-mutation entry point.**
   - Entering drain persists a unique durable `drain_id` / monotonic epoch in PostgreSQL 18; restarting the Control OTP application/repo against the same PostgreSQL 18 database observes the **same** active drain epoch still enforced.
   - While drain is active, **every** entry point below fails closed with a documented closed error code from `contracts/generated/errors.json` and creates **zero** new `runs`, `leases`, `worktree_claims` owners, `agent_switch_handoffs`, or `instances` rows/rotations:
     - `POST /api/v2/workrooms/:workroom_id/admit` (both `:writer` and `:readonly` requests),
     - `POST /api/v2/instances/:instance_id/worktree-claims`,
     - `POST /api/v2/tasks/:task_id/switch`,
     - `POST /api/v2/instances/enroll` and `POST /api/v2/instances/:instance_id/re-enroll`,
     - Direct domain calls to `Workrooms.Admission.admit_next/3`, `Worktrees.WriterLock.acquire!/4`, switch initiation, and enrollment/re-enrollment.
   - While the **same** drain epoch is active, authenticated in-flight settlement and recovery still succeed on the legacy receipt format:
     - `POST /api/v2/instances/:instance_id/worktree-claims/release` (clears claim and pausing barrier, returns `200`, preserves legacy `last_stop_proof` behavior),
     - `PUT /api/v2/receipts/stop-proof/:switch_id` and `PUT /api/v2/receipts/switch-completion/:switch_id`,
     - `PUT /api/v2/runs/:run_id/terminal/:transition_id` (within existing grace/idempotency rules),
     - `PUT /api/v2/receipts/effects/:action_key`.
   - Exiting/clearing drain restores normal admission, writer claim acquisition, switch initiation, and enrollment cleanly, and any subsequent drain entry produces a strictly distinct new `drain_id` / epoch (invalidating observations bound to the previous epoch).
2. **Must-fail negative controls on drain authority hold.**
   - Unauthenticated requests and non-operator credentials (`instance_token`, `run_token`, `recall_mcp_token`) attempting to enter, inspect cutover inventory, or exit drain are rejected (`401`/`403`) with drain state unchanged.
   - A direct HTTP request with a valid `instance_token` (bypassing `symmetryd serve` local IPC) is still rejected on `admit` and `worktree-claims` while drain is active.
   - A revoked instance remains rejected on `worktree-claims/release` even while drain is active.
   - Concurrent race control: an admission/claim serialized against drain activation cannot both commit an active claim and observe drain as cleanly drained (transactional ordering verified under PostgreSQL 18 concurrency test).
3. **Complete, authoritative affected-fleet inventory is unpaginated, multi-team, and fail-closed.**
   - Seeded PostgreSQL 18 test with `> 200` instances across `>= 2` teams proves every unrevoked instance appears in the inventory (never capped at 200 and never filtered to one team).
   - Seeded revoked instances referenced by any of `worktrees`, `worktree_claims`, active `runs` (`claimed`/`running`/`stopping`), active `agent_switch_handoffs`, or `tasks.pausing_until_stop_of_run_id` appear in the inventory with their exact `instance_id` and reference/blocker reasons.
   - Inventory explicitly enumerates every Control-side residual blocker (`worktree_claims.owner_run_id`, `fenced_until_stop_of_run_id`, `active_switch_id`, active `runs`, and `tasks.pausing_until_stop_of_run_id`) and reports `control_drained == false` whenever any residual exists and `control_drained == true` only when all are zero.
   - Must-fail control: requesting a cutover inventory when no drain epoch is active fails closed with a catalogued error code; adding a 201st instance or a residual blocker immediately flips the inventory output so an earlier snapshot cannot pass as current.
4. **Protocol contracts and cross-runtime parity pass.**
   - `bun run .harness/check.ts --group contracts` exits `0` with zero drift across TypeSpec, OpenAPI 3.1, Draft 2020-12 JSON Schema, `protocol-manifest.json`, `errors.json`, Elixir `jsv`, Go `jsonschema/v6`, and Bun/TS `Ajv2020`.
5. **All repository quality gates and formal gate pass on the exact final commit.**
   - `bun run .harness/check.ts --group hygiene`, `--group contracts`, `--group control`, `--group daemon`, `--group frontend`, `--group release`, and (when Docker is available) `--group containers` each exit `0`.
   - Remote CI (`ci.yml`, all 8 jobs) and remote `formal.yml` pass on the exact PR head SHA; every hand-written source file stays `<= 1,000` LOC.
6. **Escalation and exact-commit report.**
   - Stop and report at once if PostgreSQL 18, Elixir, Go, Bun, or pnpm is unavailable, or if a clause conflicts with a fixed design invariant.
   - End with an exact-commit receipt pairing Clauses 1–5 with exact commands, commit SHA, toolchain versions, test counts, negative-control outcomes, and any disclosed residual limits deferred to Goal `0035b`.
