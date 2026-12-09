# Goal 0011 — v2 Clean-Break Cutover, Debt Deletion, Contracts & Zero-Secret Entra Auth

Status: **archived 2026-12-09** — implemented, gated, and merged with the Goal 0011 pull request;
independent review returned `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2).

## Context & Purpose

Symmetry is transitioning from its single-operator v1 design (which carried exact-binary SHA-256 promotion gates, dual-UID Linux containment, a server-side VCS mutation broker, and static bearer tokens) to **Symmetry v2**: a lean, team-native collaboration and orchestration platform governed by the normative [Symmetry v2 Core Design](../../design/README.md) (specifically [`simplification-audit.md`](../../design/simplification-audit.md) and [`architecture-and-auth.md`](../../design/architecture-and-auth.md)).

This first goal establishes the clean v2 foundation so all subsequent goals build on a drastically smaller, faster-to-iterate codebase with real team identity and zero-secret Microsoft Entra ID authentication.

**Prerequisite:** None.

## Scope & Material Constraints

1. **Retire v1 Deadweight & Adopt Mature Packages** (per [`simplification-audit.md`](../../design/simplification-audit.md)):
   - Remove the superseded v1 machinery listed in the audit: the dual-UID Linux containment stack (`daemon/native/linux-gate/`, `daemon/internal/clonebootstrap/`, Linux dual-UID containment scripts/helpers), exact executable SHA-256 promotion gates (`executable_digest.go`), hardcoded `--no-skills`/`--no-extensions` flag stripping, the single-operator `Goals` approval/settlement engine, the server-side `ProviderAccess` VCS mutation broker and raw `:httpc` wrapper, the 43-file JSON local state store, and the generated 45k-line v1 `schema_bundle.json` / Effect AST codegen.
   - Replace hand-rolled plumbing with the specified mature packages: Elixir `req`, `joken` + `joken_jwks`, `cloak_ecto` (ordered key ring), `Phoenix.Presence`; Go `modernc.org/sqlite` (single local WAL state DB at `$XDG_STATE_HOME/symmetry/v2/state.db`).
   - Update root `AGENTS.md` and `docs/goals/README.md` cutover directives to match the v2 normative design (retiring v1 binary-pinning directives).
2. **Canonical Draft 7 Wire Contracts (`contracts/v2/`)**:
   - Establish clean JSON Schema Draft 7 wire contracts for v2 auth, instance enrollment, workroom/run commands, and archive/relay envelopes, embedded inside the Go module tree and validated with strict raw-JSON wire scanning (rejecting duplicate keys, invalid UTF-8, and bare integers outside IEEE-754 safe range) across Elixir (`ex_json_schema`), Go (`santhosh-tekuri/jsonschema`), and TypeScript (`valibot` / generated types), backed by shared positive/negative fixture corpora.
   - Retire `/api/v1/*` with `410 protocol_retired` while preserving v2's bounded late-terminal settlement parity (`lease_expires_at + 8 minutes` new terminal grace, exact stored `(run_id, transition_id)` + body idempotency, and post-restart `instance_token`-authenticated stop/effect replay).
3. **v2 PostgreSQL 18 Baseline Schema & Zero-Secret Microsoft Entra ID Authentication** (per [`architecture-and-auth.md`](../../design/architecture-and-auth.md)):
   - Author the squashed PostgreSQL 18 baseline migration for v2 core tables (`users`, `instances`, `team_credentials`, `projects`, `tasks`, `workrooms`, `worktree_claims`, `room_events`, `execution_requests`, `runs`, `leases`, `run_commands`, `gdd_stage_intents`, `agent_switch_handoffs`, `harness_bundle_revisions`, `collected_sessions`, `collected_turns`, `memory_notes`, `memory_revisions`, `memory_revision_inputs`, `memory_citations`, `dream_batch_claims`, `dream_claim_attempts`, `dream_attempt_inputs`, `webhook_deliveries`) with every constraint, unique index, and PG18 `IMMUTABLE` generated `search_tsv` column verified against a live PostgreSQL 18 instance.
   - Implement **zero-secret Entra ID authentication**:
     - Web SPA OAuth 2.0 Authorization Code + PKCE backed by a server-issued, browser-bound PostgreSQL login transaction (`state` + signed `nonce` consumed atomically), JWKS verification (`iss`, `aud`, `exp`, `nbf`, `tid`, optional `ENTRA_REQUIRED_GROUP_ID` with fail-closed group overage, rejecting delegated `scp` tokens while permitting valid ID token `roles` claims), issuing `__Host-sym_sess` (`HttpOnly`, `Secure`, `SameSite=Lax`) cookies.
     - Daemon CLI Device Code Flow (`symmetryd enroll`) redeeming **only** a delegated v2 API access token with exact API client-ID GUID `aud`, `azp`, `exp`, `nbf`, and delegated `scp` containing `Instance.Enroll` (strictly rejecting browser ID tokens, Graph tokens, and app-only tokens).
     - All four credential classes (`user_session`, `instance_token`, `run_token`, `recall_mcp_token`) enforcing expiry, `users.disabled_at IS NULL`, parent-credential revocation, and bounded group revalidation at use time.
     - Opt-in loopback dev/test login compiled strictly under `MIX_ENV in [:dev, :test]`.
   - Keep the existing `frontend/` buildable or cleanly stubbed with the v2 auth shell entrypoint until Goal 0015 replaces `frontend/` on Solid 2.0 (do not break Phoenix release packaging).

### Out of Scope
- Do not build multi-agent room orchestration, `call-ccc` switching, session collection, Dreaming, or the Solid 2.0 UI in this goal (those are Goals 0012–0017).
- Do not add RBAC or mobile support.

## Done when

The run is complete when the repository builds standalone and the agent demonstrates all of the following with real command outputs and test evidence:

1. **Footprint Reduction & Clean Build**: Deleted v1 deadweight modules are gone; Elixir (`mix compile --warnings-as-errors`, `mix test`), Go (`go test -race ./...`), and contract checks (`pnpm contracts:check`) all pass with zero errors. Report exact before/after file and LOC counts across `control/`, `daemon/`, `contracts/`, and `scripts/`.
2. **Live PostgreSQL 18 Baseline Migration Verification**: Fresh `mix ecto.reset` against PostgreSQL 18 succeeds cleanly (explicitly proving `collected_turns.search_tsv` `GENERATED ALWAYS AS ... STORED` and all partial GIN / foreign-key constraints apply without PG18 immutability errors).
3. **Draft 7 Wire Contract Parity**: Shared positive and negative wire fixtures (including duplicate keys, invalid UTF-8, unsafe 64-bit integer overflow, unknown fields, and version mismatch) pass identically in Elixir, Go, and TypeScript validators.
4. **Zero-Secret Auth & Credential Separation Verified**:
   - Automated integration tests using locally signed RS256 JWKS test keys prove:
     - Web PKCE login succeeds only with a matching server-bound `state` + signed `nonce`, fails on replay or mismatched nonce, accepts valid Entra ID tokens carrying `roles`, rejects delegated `scp` access tokens, and fails closed on unresolved group overage.
     - Daemon enrollment succeeds only with a delegated v2 API access token carrying exact GUID `aud` and `Instance.Enroll` `scp`, and rejects browser ID tokens, Graph tokens, expired tokens, and app-only tokens.
     - Disabling a user or revoking an `instance_token` immediately rejects subsequent HTTP, WebSocket, and MCP requests.
     - `/api/v1/*` returns `410 protocol_retired`; late-terminal replay honors the 8-minute grace, exact body idempotency, and post-restart `instance_token` recovery.
     - Dev/test auth bypass routes are absent when compiled with `MIX_ENV=prod`.
5. **Single-Writer SQLite Daemon State**: `symmetryd` initializes `$XDG_STATE_HOME/symmetry/v2/state.db` in WAL mode, persists enrollment + local recovery state across restarts, and passes `go test -race`.

**Stop-and-report conditions:** Stop immediately at start if PostgreSQL 18 or required toolchains (Elixir/OTP, Go, Node/pnpm) are missing from the environment. Otherwise choose reversible defaults, document them, and end with a concise report pairing every Done-when item with its exact command output and evidence.
