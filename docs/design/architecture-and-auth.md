# Architecture, Domain Model & Zero-Secret Authentication

Status: **normative v2 target specification**; companion to [README.md](README.md).

---

## 1. System Topology & Authority Boundaries

```
┌────────────────────────────────────────────────────────────────────────────┐
│                   Central Control Plane (Self-Hosted)                      │
│  Elixir / Phoenix 1.8 + Bandit + Ecto + Oban 2.24 + PostgreSQL 18          │
│  • Serves built Solid 2.0 SPA (/portal/*) + REST + Phoenix Channels (WS)   │
│  • Issues browser login transactions; verifies Entra JWTs via JokenJwks    │
│  • Owns Tasks, ExecutionRequests, Workrooms, Physical Worktree Locks,      │
│    Archive FTS, Dreaming batch claims, and raw-verified Webhooks           │
└──────────────────▲──────────────────────────────────────▲──────────────────┘
                   │ WSS (/socket, instance/run auth)     │ HTTPS + Cookie /
                   │ + HTTPS (/api/v2/*)                  │ PKCE OAuth 2.0
┌──────────────────┴──────────────────┐  ┌────────────────┴──────────────────┐
│  Go Daemon (symmetryd)              │  │   Team Member Browser (Solid 2)   │
│  • Member interactive OR enrolled   │  │   • Contiguous-seq WS Workrooms   │
│    dedicated Automation Instance    │  │   • Sanitized untrusted rendering │
│  • Single-writer SQLite WAL         │  │   • In-place relay & CAS driver   │
│  • Supervises CLIs + WaitStopped    │  │   • Plan/Diff inspector, Recall,  │
│  • Pre-emission secret scrubber     │  │     Dreaming & Harness curation   │
│  • Native git + gh + az w/ readback │  └───────────────────────────────────┘
└─────────────────────────────────────┘
```

### Strict Ownership Split

| Tier | Owns | Never Owns |
| --- | --- | --- |
| **PostgreSQL 18** | All durable state, monotonic `room_seq` event log, `lock_version`, `execution_requests` + `runs` + `leases` fences, `(instance_id, worktree_id)` writer locks, browser login nonces, encrypted team secrets, FTS archive, and Dreaming batch claims. | Unscrubbed secret payloads, process-local ETS auth state, or transient pre-commit token chunks. |
| **Elixir Control (`SymmetryControl`)** | Auth/JWKS claim policy, credential revocation checks, epoch-bounded room wakeups, GDD stage/intent state machines, Oban jobs, `Phoenix.Presence` (advisory only), Recall MCP, and raw-body webhook verification. | Coding-agent loops, server-side VCS mutation brokers, or personal developer OAuth tokens. |
| **Go Daemon (`symmetryd`)** | Process-tree supervision (`WaitTurn` vs. `WaitStopped`), canonical worktree resolution, local `ccc` CLI invocation, single-writer SQLite WAL outbox/cursors, safe managed-root harness sync, pre-emission scrubbing, and native `git`/`gh`/`az` execution with readback. | Cross-instance scheduling authority, silent fallback across trust/credential modes, or unauthenticated shell endpoints. |
| **Solid 2.0 SPA (`frontend/`)** | Fine-grained reactive projection of server snapshots + contiguous `room_seq` deltas, idempotent `client_msg_id` submission, strict HTML sanitization, and off-thread Shiki token rendering. | Business authority, raw bearer tokens in Web Storage, or unsanitized `innerHTML`. |

### Module Contexts (`control/lib/symmetry_control/`)
1. `Accounts`: `Team`, `User`, `LoginTransaction`, `UserSession`, `Instance`, `RecallToken`, `EntraVerifier`.
2. `Projects`: `Project`, `Repository`, `AutomationTrigger`, `WebhookDelivery`, `Webhooks`.
3. `Tasks`: `Task`, `TaskContractRevision`, `TaskPlanItem`, `TaskArtifact`, `GddStageIntent`.
4. `Workrooms`: `Workroom`, `RoomEvent`, `Thread`, `ThreadSubscription`, `WorktreeClaim`, `HeldDraft`, `ApprovalRequest`, `AgentSwitchHandoff`.
5. `Orchestration`: `Runtime`, `ExecutionRequest`, `Run`, `Lease`, `RunCommand` (supervisory commands + receipts).
6. `Archive`: `CollectedSession`, `SessionIncarnation`, `CollectedTurn`, `RunSessionSegment`, `SearchBackend`, Recall MCP handlers.
7. `Memory`: `DreamBatchClaim`, `MemoryNote`, `MemoryRevision`, `MemoryCitation`, Dreaming Oban workers.
8. `Harnesses`: `HarnessBundleRevision`, `TeamCredential` (`Cloak`), `BundleProposal`.

---

## 2. Core Relational Domain Model & Identifier Glossary (PostgreSQL 18)

All primary keys use PG 18 `uuidv7()`. Mutable roots carry `lock_version bigint NOT NULL DEFAULT 1`.

### Separation of Collaborative `Task` vs. `ExecutionRequest` (Resolves Concurrent Runs)
In v1, `(task_id, generation)` and a partial unique index allowed only one active run per task, preventing a `:readonly` reviewer from running alongside an active `:writer`. In v2:
- A **`Task`** (or taskless ad-hoc **`Workroom`** promoted transactionally via `PromoteWorkroomToTask`) owns **many** independent **`execution_requests`** (`kind IN ('chat_turn', 'readonly_review', 'reconcile_draft', 'gdd_stage', 'gate_check', 'external_effect')`).
- Each `execution_request` has at most one non-ended Run. Preserve `current_generation <= max_physical_attempts` (default `2`) and the unique `(execution_request_id, generation)` attempt index as storage constraints. **Owner amendment D3/D6 (2026-12-25):** no automatic requeue; failure, expiry, or forfeiture ends the request in `held_for_human`. Generation is removed from the mutating wire fence, not storage. See [ADR-0005](../adr/0005-control-daemon-execution-lifecycle.md).
- Concurrent `:readonly` review requests and one `:writer` request execute simultaneously under separate Run Fences. The existing six-field wire fence persists until D1 stage 2; the new fence checks the Run, daemon-minted `claim_id`, lease credential, and owning instance without `generation` or `runtime_epoch`. Only `execution_requests` bound to the active `GddStageIntent` (`kind IN ('gdd_stage', 'gate_check', 'external_effect')`) can advance a GDD pipeline stage; an ad-hoc chat reviewer finishing never settles the Task or GDD stage.

### Core Schema Summary

| Table | PK & Key FKs | Key Columns & Hard Constraints |
| --- | --- | --- |
| `teams` | `id uuid PK` | `slug`, `name`, `allowed_tenant_ids text[]`, `required_group_id text NULL` |
| `login_transactions` | `id uuid PK` | `state_hash bytea UNIQUE`, `nonce_hash bytea`, `browser_binding_hash bytea`, `return_to text`, `expires_at`, `consumed_at` |
| `users` | `id uuid PK`, `team_id FK` | `entra_tid`, `entra_oid`, `email`, `display_name`, `disabled_at`, `group_verified_at timestamptz`, `UNIQUE(entra_tid, entra_oid)` |
| `user_sessions` | `id uuid PK`, `user_id FK` | `token_sha256 bytea UNIQUE`, `expires_at`, `revoked_at`, `last_verified_at` |
| `instances` | `id uuid PK`, `owner_user_id FK NOT NULL` | `instance_kind ('member'\|'automation')`, `hostname`, `os`, `arch`, `machine_fingerprint`, `token_sha256 bytea UNIQUE`, `token_expires_at`, `revoked_at`, `group_verified_at timestamptz`, `status` |
| `recall_tokens` | `id uuid PK`, `user_id FK NOT NULL`, `parent_instance_id nullable FK`, `parent_session_id nullable FK` | `token_sha256 bytea UNIQUE`, `project_scope_id nullable FK`, `expires_at`, `revoked_at`, `CHECK (num_nonnulls(parent_instance_id, parent_session_id) = 1)` |
| `worktrees` | `id uuid PK`, `instance_id FK`, `repository_id nullable FK` | `git_dir_fs_id text NOT NULL` (host filesystem identity: POSIX `(st_dev, st_ino)`; Windows `GetFileInformationByHandle` `(dwVolumeSerialNumber, nFileIndexHigh, nFileIndexLow)`), `toplevel_fs_id text NOT NULL`, `git_common_dir_fs_id text NOT NULL`, `display_path text`, `UNIQUE(instance_id, git_dir_fs_id)`, `UNIQUE(instance_id, toplevel_fs_id)` (attachment rejected if host filesystem identity cannot be established) |
| `worktree_claims` | `instance_id, worktree_id PK` | `owner_run_id nullable FK`, `active_switch_id nullable uuid`, `fenced_until_stop_of_run_id nullable FK`, `lock_version`; `owner_fence jsonb NULL` until D1 stage 2. Indexes the writer Run's occupancy until its [immutable stop fact](collaboration-and-context.md#32-physical-worktree-identity--mutual-exclusion-instance_id-worktree_id). |
| `tasks` | `id uuid PK`, `project_id FK`, `repository_id nullable FK` | `number bigint`, `title`, `state`, `execution_mode ('interactive'\|'gdd'\|'trigger')`, `mode_generation bigint DEFAULT 1`, `driver_user_id nullable FK`, `driver_revision bigint DEFAULT 1`, `host_instance_id nullable FK`, `worktree_id nullable FK`, `current_contract_rev int DEFAULT 1`, `lock_version` |
| `workrooms` | `id uuid PK`, `project_id FK`, `task_id UNIQUE nullable FK` | `room_seq bigint DEFAULT 0`, `redaction_version bigint DEFAULT 0`, `epoch_id bigint DEFAULT 0`, `epoch_kind ('human'\|'automation')`, `agent_hops_remaining int DEFAULT 3`, `max_agent_hops int DEFAULT 3`, `default_agent_profile text`, `lock_version` |
| `room_events` | `workroom_id, seq PK` | `id uuid UNIQUE`, `kind ('message'\|'held_draft'\|'redaction_applied'\|'thread_summary'\|'plan_updated'\|'contract_updated'\|'driver_changed'\|'relay_state'\|'switch_receipt'\|'approval_state'\|'system_notice')`, `thread_id nullable FK`, `client_msg_id text NULL`, `author_kind`, `author_user_id nullable FK`, `author_agent_profile text NULL`, `source_run_id nullable FK`, `source_turn_id text NULL`, `archive_turn_id nullable FK`, `archive_session_id nullable FK`, `archive_incarnation_seq int NULL`, `archive_turn_seq int NULL`, `is_quarantined boolean DEFAULT false`, `payload jsonb`, `UNIQUE(workroom_id, author_user_id, client_msg_id)` |
| `execution_requests` | `id uuid PK`, `workroom_id FK`, `task_id nullable FK`, `root_request_id nullable FK` | `kind`, `disposition ('wake'\|'steer'\|'steer_unknown'\|'stage')`, `access_mode ('writer'\|'readonly')`, `target_agent_profile`, `cause_event_seq bigint`, `epoch_id bigint`, `reconcile_attempt int DEFAULT 0`, `current_generation bigint DEFAULT 1 CHECK (current_generation <= 2)`, `state`, `UNIQUE(workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt)` |
| `runs` | `id uuid PK`, `execution_request_id FK`, `instance_id FK` | `generation bigint`, `access_mode`, `bundle_revision_id nullable FK`, `harness_session_id text NULL`, `subject_commit_oid text NULL`, `started_room_seq bigint`, `observed_room_seq bigint`, `workspace_display jsonb`, `state`, `UNIQUE(execution_request_id, generation)`; stage 2 adds the unique daemon-minted `claim_id` per incarnation |
| `leases` | `run_id PK FK` | `lease_token_sha256 bytea`, `expires_at timestamptz`; until stage 2, also `claim_id uuid` and `runtime_epoch bigint` |
| `run_commands` | `id uuid PK`, `run_id FK` | `command_seq bigint`, `kind ('steer'\|'abort'\|'approve_tool')`, `covered_room_seq bigint NULL`, `payload jsonb`, `state ('pending'\|'dispatched'\|'applied'\|'rejected'\|'expired')`, `applied_in_turn_id text NULL`, `UNIQUE(run_id, command_seq)` |
| `gdd_stage_intents` | `id uuid PK`, `task_id FK` | `mode_generation bigint`, `stage`, `subject_commit_oid text`, `contract_rev int`, `check_policy_sha256 bytea`, `bundle_revision_id FK`, `action_key text UNIQUE`, `state ('pending'\|'dispatch_admitted'\|'running'\|'succeeded'\|'already_issued'\|'potentially_issued'\|'aborted_before_send'\|'failed'\|'unknown_needs_readback'\|'superseded')`, `remote_receipt jsonb` |

### Authoritative Identifier & Enum Glossary
- **Room Timeline Lookup vs. Immutable Archive Turn Identity**: `workroom_id + seq` identifies a durable `room_events` record (`symmetry_get_room_turns(workroom_id, from_seq, to_seq)`). Every archived CLI turn has an immutable UUID **`turn_id`** (`collected_turns.id`) **and** immutable composite key **`(session_id, incarnation_seq, turn_seq)`**—never `(session_id, turn_seq)` alone. Durable citations, room event links (`archive_turn_id`, `archive_session_id`, `archive_incarnation_seq`, `archive_turn_seq`), quarantine requests, and `symmetry_get_turn` always bind `turn_id` or explicit `(session_id, incarnation_seq, turn_seq)` so log compaction/rewrites never alter historical links; defaulting to `current_incarnation_seq` is permitted only for live interactive browsing.
- **Instance Attribution (Zero Ownerless Uploads)**: Every enrolled instance (`member` or `automation`) is enrolled via delegated `Instance.Enroll` by an authenticated team user (`instances.owner_user_id NOT NULL`). Archive ingest derives `instance_id`, `user_id = instances.owner_user_id`, and `origin_kind = ('human' | 'automation')` (from `instance_kind`) server-side—never inventing a synthetic human or accepting null/client-supplied owners.
- **Canonical Capabilities Enum Spellings**: `steer_mode` is strictly `"native_mid_turn" | "next_turn" | "unsupported"` across Go, Elixir, JSON Schema, and TypeScript (retiring mixed `guidance:native_steer` aliases; only adapters with proven turn-bound application receipts report `"native_mid_turn"`).
- **Canonical Harness Kind Spellings**: `harness_kind` uses canonical names (`claude_code`, `codex`, `copilot`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`) uniformly across wire contracts, archive ingest, heartbeats, and UI (retiring the legacy `claude` alias).
- **TypeSpec Protocol Seam & Native JSON Schema Draft 2020-12 Contract**: `contracts/spec/*.tsp` is the single authoritative **Protocol Contract** ([ADR-0001](../adr/0001-typespec-protocol-seam.md), [`architecture-refactor-v2.md`](architecture-refactor-v2.md)), natively emitting **OpenAPI 3.1**, strictly closed **JSON Schema Draft 2020-12** (`"$schema": "https://json-schema.org/draft/2020-12/schema"`, format assertions enabled, `prefixItems` for fixed tuples), `protocol-manifest.json` (HTTP + Phoenix Channel operations), and the closed `errors.json` catalog (`{error, retry, detail?, context?}`). Schemas are validated natively by Elixir **`jsv`** (`formats: true`), Go **`santhosh-tekuri/jsonschema/v6`** (`AssertFormat()`), and Bun/TS **`Ajv2020`** + `ajv-formats` (browser SPA uses compile-time zero-`eval` generated validators, never bundling `ajv`) with **shared positive and negative dialect/semantic fixtures** executed in all three runtimes **after** raw-wire scanning (UTF-8, duplicate-key rejection, and bare integer bounds `<= 9_007_199_254_740_991` `MAX_SAFE_INTEGER`, failing `400 malformed_wire_json`).

### Canonical Wire Envelope Fixtures (`contracts/fixtures/`, compiled from `contracts/spec/*.tsp`)
```jsonc
// 1. Room Event & Client Command Receipt (`room-event.schema.json`)
{ "workroom_id": "0193ad10-...", "seq": 180, "id": "0193ad11-...", "kind": "message",
  "client_msg_id": "0193ad0f-...", "author_kind": "agent", "author_agent_profile": "codex",
  "source_run_id": "0193ad09-...", "source_turn_id": "turn_42", "archive_turn_id": "0193ad0e-...",
  "archive_session_id": "0193ad05-...", "archive_incarnation_seq": 1, "archive_turn_seq": 14,
  "payload": { "body": "Added group-overage fail-closed check." }, "occurred_at": "2026-12-09T14:06:02Z" }

// 2. Archive Turn & Citation (`archive-turn.schema.json`)
{ "turn_id": "0193ad0e-...", "session_id": "0193ad05-...", "incarnation_seq": 1, "turn_seq": 14, "native_entry_id": "msg_9a",
  "is_imported_seed": false, "role": "assistant", "files_touched": ["control/lib/symmetry_control/accounts/entra_verifier.ex"],
  "content_text": "Verified _claim_names.groups rejection.", "truncated": false }

// 3. Switch & GDD Stage Receipts (`receipts.schema.json`)
{ "switch_id": "0193ad20-...", "worktree_id": "0193ac01-...", "from_run_id": "0193ad09-...",
  "stop_proof": { "wait_stopped": true, "os_mechanism": "windows_job_object" },
  "fidelity": { "converted": true, "installed": true, "loaded": true, "resumed": null,
                "seeded_target_session_id": "0193ad22-...", "losses": ["encrypted_thinking_stripped", "role_flattened"] } }
```

---

## 3. Zero-Secret Microsoft Entra ID Authentication & Credential Classes

Owner constraint: **Zero client secret stored on Control, daemon, or browser.** Web login and device enrollment use **strictly separated token types, audiences, and scopes** so a browser ID token can never mint a 90-day daemon token (and vice versa).

### 3.1 Entra App Registration (Single Public Client, Two Distinct Flows)
- **App Registration**: Public Client (`client_id`, zero `client_secret`), configured with **fixed tenant authority** `https://login.microsoftonline.com/<tid>/v2.0` (or explicit per-tenant OpenID metadata/issuer pinning; if multiple `ENTRA_ALLOWED_TENANT_IDS` are configured, `EntraVerifier` validates that the signing key's issuer template matches the token's `tid` per Microsoft's multi-tenant JWKS signing-key issuer rule).
- **Exposed v2 API Scope (for Daemon Enrollment Only)**: Expose `api://<client_id>/Instance.Enroll` (`accessTokenAcceptedVersion: 2` in Entra app manifest) and authorize `client_id` for delegated user consent.
- **Group Policy**: Single optional `ENTRA_REQUIRED_GROUP_ID`. If set, missing `groups` or an Entra group-overage indicator (`_claim_names.groups` / `hasgroups`) **fails closed** (`403 group_claim_unresolved`—operators configure Entra "Groups assigned to the application" so tokens stay below overage without Graph secrets).

### 3.2 Browser Sign-In (Server-Bound Login Transaction + PKCE → `HttpOnly` Cookie)
1. **Server Login Transaction (`POST /portal/api/auth/login/start`)**: Before redirecting, the browser requests a short-lived login challenge. Phoenix validates relative allowlisted `return_to` (rejecting `//`, schemes, and external hosts), generates random `state` + `nonce` + browser-binding cookie (`__Host-sym_login`, `HttpOnly; Secure; SameSite=Lax; Max-Age=300`), and inserts `login_transactions(state_hash, nonce_hash, browser_binding_hash, expires_at)`. Browser stores only PKCE `code_verifier` in `sessionStorage`.
2. **Entra PKCE Redemption**: Browser redirects to `/oauth2/v2.0/authorize` (`scope=openid profile email`, `state`, `nonce`, `code_challenge_method=S256`), exchanges `code + code_verifier` via CORS at `/oauth2/v2.0/token`, immediately clears `sessionStorage`, and posts `{state, id_token}` to `POST /portal/api/auth/session` with `__Host-sym_login`.
3. **Atomic Verification & Consumption**: `EntraVerifier` (`joken` + `joken_jwks` built-in supervised HTTP strategy—no duplicate custom `Req` poller; bounded stale-cache grace on transient JWKS outage) verifies `RS256` signature, `ver == "2.0"`, `aud == client_id`, `tid` allowlist, `iss` exact tenant match, `exp`/`nbf`/`iat` (with bounded clock skew `<= 60s`), required `ENTRA_REQUIRED_GROUP_ID`, server-bound signed **`nonce`**, and **rejects delegated access or app-only tokens (`scp` present or `idtyp == "app"`)** with `401 access_token_rejected_on_browser_login`—while **permitting valid Entra ID tokens that carry assigned app `roles` claims**. In **one PostgreSQL transaction**, Control atomically consumes `login_transactions` (`consumed_at IS NULL AND expires_at > now()`, matching `state_hash`, `nonce_hash`, and `browser_binding_hash`), upserts `users` (`group_verified_at = now()`), and inserts `user_sessions`.
4. **Cookie, CSRF & Origin Hardening**: Issues `__Host-sym_sess` (`HttpOnly; Secure; SameSite=Lax; Max-Age=604800`). Every cookie-authenticated `POST`/`PUT`/`PATCH`/`DELETE` requires a valid CSRF token and exact `Origin` match against the configured `SYMMETRY_PUBLIC_ORIGIN`.

### 3.3 Daemon Device Enrollment (Delegated v2 API Access Token Only)
1. `symmetryd enroll` fetches pinned HTTPS `authority_url` and `client_id` from `GET /api/v2/auth/config` (refusing non-HTTPS outside loopback dev and never following credential-bearing redirects).
2. `symmetryd` runs OAuth 2.0 Device Authorization Grant requesting **`scope = "api://<client_id>/Instance.Enroll"`** (never bare `openid`).
3. `POST /api/v2/instances/enroll` submits the resulting **v2 delegated access token**:
   - Phoenix verifies `RS256` JWKS signature, `iss` exact tenant v2 issuer (`https://login.microsoftonline.com/<tid>/v2.0`), `exp`, `nbf`, `iat` (`<= 60s` clock skew), `ver == "2.0"`, **exact v2 API client-ID GUID `aud == client_id`** (never accepting an `api://` URI fallback), **`azp == client_id`**, delegated **`scp` token list containing `"Instance.Enroll"`**, `tid` allowlist, user `oid`/`sub` (`users.disabled_at IS NULL`), and `ENTRA_REQUIRED_GROUP_ID`.
   - **Hard Rejection**: Browser ID tokens (no `scp: Instance.Enroll`), Microsoft Graph tokens, and app-only tokens (`idtyp == "app"` or missing user `oid`/`scp`) are rejected with `401 invalid_enrollment_token_class`.
4. Enrollment mints an `instance_token` (`sym_inst_...`, stored hashed in `instances.token_sha256` with `owner_user_id`, `token_expires_at = now() + 90 days`, `group_verified_at = now()`, and `revoked_at NULL`). Enrolled automation runners (`symmetryd enroll --automation`) bind `instance_kind = 'automation'` under the enrolling operator's `owner_user_id`.

### 3.4 Four Explicit Credential Classes & Continuous Revocation Enforcement

**Universal Use-Time Enforcement Rule (HTTP, `/mcp/symmetry`, Channel `join`, and Active WebSockets)**: Every authenticated request and socket heartbeat/command joins the credential row to its owning `users` row (and scoped parent credential where derived) to enforce:
1. Credential `revoked_at IS NULL AND expires_at > now()`,
2. Owning `users.disabled_at IS NULL` (disabling a user immediately invalidates all of their `user_sessions`, `instances`, and `recall_tokens`, broadcasting `disconnect` to open browser and daemon sockets; revoking a single browser `user_session` invalidates only that session and `recall_tokens` derived from `parent_session_id`, leaving sibling browser sessions and `instances` intact),
3. Scoped parent validity (`recall_tokens` checks `parent_instance.revoked_at IS NULL AND parent_instance.token_expires_at > now()` or `parent_session.revoked_at IS NULL AND parent_session.expires_at > now()`), and
4. **Bounded Entra Group Revalidation**: When `ENTRA_REQUIRED_GROUP_ID` is configured, credentials carry `group_verified_at` (`<= 24h` TTL); once `now() > group_verified_at + 24h`, Control requires fresh Entra token presentation (silent PKCE refresh on web; cached/refreshed Entra token check on daemon) before admitting new privileged commands or run claims.

| Credential Class | Holder & Lifetime | Allowed Operations | Revocation & Use-Time Enforcement |
| --- | --- | --- | --- |
| **1. `user_session` Cookie** (`+ 5m WS token`) | Browser (`7d` sliding, max `30d`) | Portal UI reads/writes, room posts, relay/driver CAS, harness approval, instance revocation. | Enforces `user_sessions.revoked_at IS NULL AND expires_at > now() AND users.disabled_at IS NULL` + `24h` group TTL; revoking one session disconnects only that session's sockets. |
| **2. `instance_token`** | `symmetryd` OS keychain (`90d` rotatable) | Runtime registration, run claim polling, restart recovery of persisted terminal/stop/effect receipts, archive upload **attributed to `(instance_id, owner_user_id, origin_kind)`**, bundle pull. | Enforces `instances.revoked_at IS NULL AND token_expires_at > now() AND owner.disabled_at IS NULL` + `24h` group TTL on every HTTP/WS/heartbeat call; **never** written into `.mcp.json` or exposed to external PR review runners. |
| **3. `run_token` (`lease_token`)** | `symmetryd` in-memory per admitted Run (`lease TTL`) | Fenced per-run renewal, delta push, and run-scoped `/mcp/symmetry` calls while owner/instance remain active. | Memory-only; non-terminal calls after `lease_expires_at` fail `409 lease_expired`. **Bounded Late-Terminal & Restart Recovery**: a new unsuperseded, fenced terminal transition is accepted up to **`lease_expires_at + 8 minutes`** (`409 terminal_grace_expired` after; `409 ownership_lost` if superseded); **exact stored `(run_id, transition_id)` + canonical JSON body** replay stays idempotent (`409 idempotency_conflict` on mismatch). On restart, the current **`instance_token`** matching the Run's owning instance authenticates persisted SQLite terminal/stop/effect recovery receipts. Grace expiry neither reauthorizes work nor releases occupancy. At stage 2, verified `NoLaunchStop` uses the same stop recovery authority as `WaitStopped`; settlement does not require a live lease or reopen the Run. |
| **4. `recall_mcp_token`** | Local synced MCP helper (`symmetry mcp-proxy`, `<= 12h` short-lived) | Read-only `/mcp/symmetry` recall (`symmetry_recall`, `symmetry_sketch`, `symmetry_scan`, `symmetry_get_turn`, `symmetry_get_room_turns`) for member CLI sessions. | Enforces `recall_tokens.revoked_at IS NULL AND expires_at > now() AND owner.disabled_at IS NULL` **and** active `parent_instance_id` / `parent_session_id` on every MCP call; local IPC socket is restricted (`0600` / Windows owner DACL) to member instances only (never mounted into isolated external PR runners). |

**Loopback-Only Opt-In Dev Bypass**: Compiled **only** when `Mix.env() in [:dev, :test]`, and additionally inert even in `:dev` unless `SYMMETRY_DEV_AUTH_BYPASS=1` **and** peer IP is loopback (`127.0.0.1` / `::1`). `:prod` releases fail boot if `SYMMETRY_DEV_AUTH_BYPASS` is set.

---

## 4. Credential Custody, Pre-Emission Scrubbing & Leak Remediation

1. **Strict Single-Source Child Environment**: Each `AgentProfile` selects `credential_source: {:team_credential, id} | :instance_local`. For `team_credential`, Control verifies a live instance + valid run fence before decrypting via **`Cloak`** (configured with an ordered key ring `[primary, ...retired_decrypt_only]` + `mix cloak.migrate.ecto` re-encryption task; backups retain retired keys until backup TTL expires). Decrypted values stay solely in Go memory, never enter logs/SQLite/claim telemetry, and populate a child `Env` stripped of conflicting local provider keys. Automation instances (`instance_kind = 'automation'`) forbid `:instance_local` personal OAuth.
2. **Zero Unmanaged Config Backups**: Harness Sync **never** copies whole user `settings.json`, `config.toml`, or `.mcp.json` files into SQLite (see `daemon-harness-and-automation.md` §2.2). Only secret references (`team_credential_id`) and previous **managed non-secret** key values are stored.
3. **Pre-Emission Scrubbing Bounds & Fail-Closed Overflow/Restart Handling**:
   - Structured JSON/tool fields are scrubbed **as complete parsed values** (never split raw across streaming chunks); oversized structured fields (`> 16 KB`) or unparseable/unresolved fields are omitted wholesale (`[OMITTED:UNRESOLVED_OR_OVERSIZED_FIELD]`).
   - Streaming prose deltas hold an uncommitted candidate token buffer up to **`4 KB`** (not an optimistic fixed `256 B` overlap assumed to bound arbitrary credentials). If a candidate token/URI/PEM block exceeds `4 KB` without a safe delimiter, or if `symmetryd` restarts/flushes mid-stream before the candidate resolves, the unresolved span is **withheld and replaced with `[REDACTED:UNRESOLVED_STREAM_SPAN]`** rather than emitted raw.
   - **Explicit Detection Limits**: Heuristic regexes and active `team_credential` value matching cannot guarantee detection of novel/custom opaque secrets or natural-language passwords; scrubbing is defense-in-depth paired with quarantine and mandatory secret rotation.
4. **Explicit Host Limitation**: A supervised third-party CLI (`claude`, `codex`, etc.) writes its own native transcript under the developer's home directory before `symmetryd` reads it; Symmetry guarantees pre-upload/pre-stream scrubbing into Symmetry stores, **not** prevention of local disk writes by the user's own CLI.
5. **Immutable-Turn Quarantine, Dependent Redaction & Key Rotation**: Operators invoke `POST /api/v2/archive/quarantine` targeting an exact **`turn_id`** (`collected_turns.id`), an explicit **`(session_id, incarnation_seq, turn_seq)`**, or **`all_incarnations: true` for `(session_id, turn_seq)`** (or pattern match). In one PostgreSQL transaction, Control:
   - Locks targeted `collected_turns` and parent `collected_sessions` in deterministic ascending UUID order with **`SELECT ... FOR UPDATE`** (strictly conflicting with Dream commit's `FOR SHARE` lock under PG18 Table 13.3 so no concurrent Dream commit can read pre-quarantine state and publish afterward), sets `collected_turns.is_quarantined = true`, replaces `content_text = ''` (`[QUARANTINED:SECURITY]` metadata only), `structured_payload = NULL`, `files_touched = '{}'`, `files_touched_text = ''`, and `tool_name = NULL`—allowing PostgreSQL to **automatically regenerate `search_tsv` as empty** (never issuing a direct `UPDATE` on the `GENERATED ALWAYS` `search_tsv` column) while partial GIN predicates (`WHERE NOT is_quarantined`) and **every archive/MCP/Dreaming read path** (`FTS`, `symmetry_recall`, `symmetry_sketch`, `symmetry_scan`, `symmetry_get_turn`, `symmetry_get_room_turns`, and Dreaming `Orient`/`Gather`) hard-exclude quarantined content.
   - **Preserves Contiguous Room Replay via Sequence Tombstones + `redaction_applied` Events**: For any affected `room_events` row at `seq = Q`, Control sets `is_quarantined = true` and physically clears `payload = '{}'::jsonb`, increments `workrooms.redaction_version += 1`, and appends a new sequenced `room_events` row (`kind = 'redaction_applied'`, `payload = { target_event_id, target_seq: Q, redaction_version }`). Replay over `after_seq < seq <= cut_seq` **never omits `seq = Q`** (which would stall the client `room_seq` watermark); instead it projects a content-free **sequence tombstone** (`{ seq: Q, kind: "quarantined_tombstone", redacted_event_id }`) while already-connected clients evict the cached payload on `redaction_applied` (or trigger an authoritative snapshot reset on `redaction_version` mismatch).
   - **Physically Redacts ALL Input-Derived Memory Revisions (Cited or Uncited)**: Joins `memory_revision_inputs(revision_id, turn_id)` (persisted from `dream_attempt_inputs`) **and** `memory_citations` to invalidate and physically redact **every** `memory_revisions` row whose model-input set consumed the quarantined `turn_id`—even when that `turn_id` was not cited—explicitly overwriting **`memory_revisions.title = '[REDACTED:QUARANTINED]'`**, **`summary_line = '[REDACTED:QUARANTINED]'`**, **`body_markdown = ''`**, and **`memory_citations.excerpt = '[REDACTED:QUARANTINED]'`** (`is_quarantined = true`, `memory_notes.state = 'archived'` or rolled back to the last uncontaminated revision).
   - Flags any matched `team_credentials` row `rotation_required = true` (revoking active runtime leases using it) and emits an operator rotation alert. **Required CI gate** exercises synthetic canary tokens split across streaming chunks, `> 4 KB` overflow spans, daemon restarts, structured JSON fields, and end-to-end quarantine + FTS/citation/revision redaction.

---

## 5. Native `git`/`gh`/`az`, External-Effect Idempotency & Webhook Security

1. **Durable External-Effect Intents, Subject Head Verification & Safe `unknown` Disposition**:
   - **Credential Isolation vs. Shared Personal OS Accounts**: Managed exclusive deterministic publication (`gdd_stage_intents` binding `(task_id, mode_generation, contract_rev, check_policy_sha256, bundle_revision_id, subject_commit_oid, action_key)`) holds **only** when the publication credential lives outside ordinary GDD CLI turns' reachable credential stores (e.g., a dedicated runner profile / Control-held `team_credential` never stored in the child UID's native Git credential helper, `~/.config/gh`, or `SSH_AUTH_SOCK`). When running on a developer's shared personal OS account where coding turns inherit native `gh`, Git credential helpers, or SSH agents, Symmetry **does NOT claim exclusive deterministic publication**—it surfaces `[Shared host VCS credentials reachable by CLI]` in the UI and requires **explicit human confirmation** before executing `open_pr` / remote push.
   - **Exact Live PR Source-Ref Subject Verification**: After pushing `<subject_commit_oid>:refs/heads/<branch>` and creating/updating or discovering a PR, `daemon/internal/vcs` verifies the live remote head OID: on GitHub via PR `headRefOid` + source repository branch ref check; on Azure DevOps remember that `PR.repository.id` is the **target** repository—resolve `sourceRefName`'s **live `objectId` in `PR.forkSource.repository.id` when `forkSource` is present** (or explicitly reject fork PRs for managed GDD publication; for same-repo PRs resolve in `PR.repository.id`) via the Azure DevOps Git Refs API (`az devops invoke --org ... --api-version 7.1 --area git --resource refs --route-parameters project=<project> repositoryId=<source_repo_id> --query-parameters filter=heads/<branch>`—**never** relying on `lastMergeSourceCommit.commitId`, which only reflects the last merge evaluation and can be missing or stale). If the ref is missing or `live_source_ref_oid != subject_commit_oid`, the stage **invalidates (`failed: remote_head_mismatch`)**; the identical check runs on resume after human takeover.
   - **All-State PR Idempotency & Conservative Crash Readback**: Recovery **never** retries PR creation merely because no *open* PR exists for `(head_branch, base_branch)` (an already-created PR may have been closed, merged, or abandoned before recovery). `daemon/internal/vcs` reconciles the embedded `<!-- symmetry-action-key: <action_key> -->` marker across **all** PR states (`open`, `closed`, `merged`, `abandoned`); absent a matching marker, definitive pre-send transport failure, or a durable provider-enforced request idempotency key for that exact action, recovery **retains `unknown_needs_readback`** rather than issuing a duplicate create.
2. **Commit-Bound Review Submission & Explicit Azure DevOps Invocation**:
   - Readiness probes verify `az account show`, the `azure-devops` CLI extension, and `az repos show --org <org_url> -p <project> -r <repo>`.
   - Before submitting an automated review, the deterministic poster re-fetches PR metadata (`base_oid`, `head_oid`, `is_draft`, `state == open`, trigger policy) and **binds the submission to the exact reviewed commit/iteration**: GitHub `gh api repos/{owner}/{repo}/pulls/{number}/reviews -f commit_id=<reviewed_head_oid> ...` (not commit-unbound `gh pr review`), and Azure DevOps `az devops invoke --org https://dev.azure.com/<org> --area git --resource pullRequestThreads --api-version 7.1 --route-parameters project=<project> repositoryId=<repo_id> pullRequestId=<pr_id> --http-method POST --in-file <payload.json>` (binding `pullRequestThreadContext.iterationContext` to the reviewed iteration and recording the returned `head_oid`/iteration + thread `id`). If the PR head advanced since review started, the poster either drops the stale run or posts an explicitly labeled `[Historical review for superseded commit <short_oid>]` comment per policy.
3. **Webhook Verification & Delivery vs. Semantic Dedup**:
   - **GitHub**: Bounded raw-body reader (`<= 1 MB`) caches raw bytes in `conn.assigns.raw_body` before JSON parsing; verifies `X-Hub-Signature-256` HMAC-SHA256 using `Plug.Crypto.secure_compare/2` against the repo's Cloak-decrypted secret, validating `repository.full_name` and `X-GitHub-Event`.
   - **Azure DevOps**: Uses actual supported ADO Service Hook **HTTPS Basic Authentication** (`Authorization: Basic ...` verified in constant time against a per-subscription high-entropy secret hash bound to `subscription_id` + organization + repository ID, over TLS).
   - **Two-Layer Deduplication**: Provider delivery identity keys on **`webhook_deliveries(provider, subscription_id, delivery_id UNIQUE)`** (for GitHub, `subscription_id = X-GitHub-Hook-ID` + `X-GitHub-Delivery`; for Azure DevOps, authenticated Service Hook `subscriptionId` + subscription-scoped `notificationId`) inserted in the **same PG transaction** as `Oban.insert/2`. Separately, semantic review work keys on `(repository_id, pr_number, head_oid, base_oid, is_draft, trigger_policy_rev)` and ignores self-authored `<!-- symmetry-action-key: ... -->` markers.
