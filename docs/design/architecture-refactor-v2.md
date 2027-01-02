# Symmetry v2 Architecture Deepening & Protocol Seam Design

Status: **normative v2 architecture evolution specification** (companion to [README.md](README.md), [architecture-and-auth.md](architecture-and-auth.md), [daemon-harness-and-automation.md](daemon-harness-and-automation.md), [GLOSSARY.md](../../GLOSSARY.md), and ADRs [`0001`](../adr/0001-typespec-protocol-seam.md)–[`0003`](../adr/0003-typescript-only-bun-pnpm-tooling.md)).

---

## 1. Strategic Objective

Symmetry v2 proved its core product pillars across Goals `0011`–`0023`, but accumulated structural friction across three seams:

1. **Leaky Server ↔ Daemon seam**: 47 isolated JSON Schema files describe payloads without routes, channel operations, headers, auth classes, or errors; 23 Elixir controller `decode_map` sites bypass schemas; ~18 Go responses decode leniently; 11 Elixir error mappers and 5 Go retry classifiers have drifted apart (`403 credential_expired` vs actual `401`, `stale_room_seq` split between HTTP and Channel); and no protocol version handshake exists.
2. **Shallow / duplicated domain modules on both sides**:
   - **Elixir (`control/`)**: 3 divergent **Run Fence** verifiers, 22 raw `worktree_claims` query sites plus a test-only `Workrooms.Claims.acquire` bypass, 12 hand-rolled idempotent **Room Command** copies, a 790-LOC cross-context `Workrooms.Support` grab-bag, missing Ecto schemas on core tables (4 UUID helper copies), and a test-only `Gdd.settle_intent` path separate from production `Runs.record_effect_receipt`.
   - **Go (`daemon/`)**: 11.9k LOC in `package main`, 3 separate HTTP clients, 2 copy-pasted Phoenix V2 WebSocket clients, 4 divergent process-launch paths with conflicting env/bundle/credential policies, missing `harness.Adapter` (10 files / 14 switches per CLI), a leaky 20-field collector `Provider` checkpoint interface, and multi-process state coordination (`state.db` + `collector.db` + AES-GCM `scrub_custody` + 4 lock implementations + 7 lock namespaces).
3. **Mixed JS/TS & Node/Bun tooling**: 8 residual `.js`/`.mjs` scripts and configs remain alongside the strict TypeScript + Bun `.harness/`.

**End-state target**:
- **Zero cross-tier knowledge**: `control/` (Elixir) and `daemon/` (Go) evolve independently knowing **only** the versioned **Protocol Contract** in `contracts/spec/*.tsp` (plus generated artifacts).
- **Deep modules with high locality and leverage**: every core invariant (**Run Fence**, **Writer Lock**, **Room Command**, **Supervised Run**, **Harness Adapter**, **Record Decoder**, **Resident Daemon**) lives in exactly one deep module whose external interface is also its sole test surface.
- **Zero JavaScript, zero `npm`**: 100% strict TypeScript executed via Bun and `pnpm`.
- **Clean-break rapid development**: no backward-compatibility shims or multi-version projections; clean cutovers with strict fail-closed protocol version checks.

---

## 2. Architecture Target Across Four Pillars

### Pillar A — TypeSpec Protocol Seam & Unified Error Catalog (`contracts/`)

1. **Single Authoritative Source (`contracts/spec/*.tsp`)** ([ADR-0001](../adr/0001-typespec-protocol-seam.md)):
   - Authored in TypeSpec using `@typespec/compiler`, `@typespec/http`, `@typespec/openapi3`, and `@typespec/json-schema` (plus a thin, deterministic TypeScript emitter on Bun).
   - Models shared primitives once: `Uuid`, `Sha256Hex`, `GitOid`, `RunFence` (mandatory 6-tuple fields), `RoomEvent`, `RunCommand`, `ProtocolError<Code, Retry>`, `HarnessKind` (canonical `claude_code`, `codex`, `copilot`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity` — retiring `claude` alias).
   - *Amendment (ADR-0006)*: the shared fence primitive is `RunFenceFields` (`claim_id` only; the full fence is in the [execution protocol](../../contracts/protocol.md)). There is no `RunCommand` or `ProtocolError` model: the spec carries `StopProof`, the `RunCommandFramePayload` channel frame, and `WireError` with `ErrorCode` and `RetryDisposition`.
   - Declares **every** HTTP operation (`/api/v2/*`, `/portal/api/*`, `/mcp/symmetry`, `/healthz*`) and **every** realtime channel topic/event (`workroom:*`, `fleet:*`, `session:*`) with: method/path or topic/event/direction, `credential_classes`, `idempotency` rule, `body_limit`, request/response/reply models, and closed error union.
   - Removes dead route `POST /api/v2/runs/:run_id/events`; classifies non-daemon routes explicitly by `producer` (`daemon`, `browser`, `mcp`, `webhook`) so zero orphan operations exist.
   - Declares `protocol_version` (a semantic version such as `"2.3.0"`) carried on `GET /api/v2/auth/config`, `POST /api/v2/instances/enroll`, `POST /api/v2/instances/:id/heartbeat`, and WS `phx_join`, plus the `X-Symmetry-Protocol-Version` header. Mismatches fail closed with an explicit upgrade error.

2. **Deterministic Compiled Artifacts (`contracts/generated/` + synced targets)**:
   - `openapi.json` (OpenAPI 3.1): standard lintable/browsable API description aligned 1:1 with JSON Schema Draft 2020-12.
   - `schemas/*.schema.json` (native **JSON Schema Draft 2020-12**, `"$schema": "https://json-schema.org/draft/2020-12/schema"`, synced byte-identically to `daemon/internal/contracts/schemas/`): enforced across Elixir **`jsv`** (with `formats: true`; verifying Unicode code-point counting against existing `combining-mark-*` / `astral-unicode-limit` fixtures before removing `rewrite_codepoint_lengths`), Go **`santhosh-tekuri/jsonschema/v6`** (with `AssertFormat()`), and TypeScript **`Ajv2020`** + `ajv-formats` (in Bun contract/parity checks only). Fixed tuples use `prefixItems` + `items: false`, `Uuid`/`Sha256Hex`/`GitOid` carry explicit `pattern` regexes, and the emitter post-pass injects top-level closure (`unevaluatedProperties: false` for composed `allOf`/`oneOf`/`anyOf`, `additionalProperties: false` for flat objects) verified by automated unexpected-property negative tests.
   - `protocol-manifest.json`: machine-readable catalog of every HTTP + Channel operation, transport profile (`socket_path`, `serializer: "phoenix-v2-json"`, `auth: "subprotocol"`), credential class, and body cap.
   - `errors.json`: closed **Error Catalog** mapping every wire error code to `{ http_status, retry: "never" | "after_refresh" | "backoff" | "reconcile", context_schema? }`.
   - Thin generated bindings: Go wire structs & operation/error constants (`daemon/internal/contracts/gen/`), compile-time zero-`eval` TypeScript types, error enum, and static browser validators (`contracts/ts/generated/` consumed directly by `frontend/` — **never** bundling `ajv` runtime into the browser SPA so strict CSP without `unsafe-eval` holds), and Elixir manifest data loaded at compile/boot.
   - **Compile-Time-First Rule & Non-Overlapping Artifact Boundary**:
     - All code/schema compilation runs at build/compile time (`pnpm contracts:generate`, Elixir compile-time `JSV.build!/2` + `WireErrors` tables, Go `//go:embed` + singleton init, `openapi-typescript` static `.d.ts`, compile-time static `valibot` validators). `Ajv2020` + `ajv-formats` is **strictly a build/CI cross-runtime parity oracle under Bun**, never a production runtime dependency.
     - **OpenAPI 3.1 (`openapi.json`)** owns HTTP transport topology (methods, paths, params, headers, status codes), static HTTP type generation (`openapi-typescript`, Go `types`-only structs), Elixir `Phoenix.Router` 1:1 conformance checks, API breaking-change diffing, and docs. Never parse `openapi.json` on hot runtime paths or force Phoenix Channels into OpenAPI.
     - **JSON Schema Draft 2020-12 (`schemas/*.schema.json`)** owns all runtime payload validation (`jsv`, `jsonschema/v6`, and its compile-time generated `valibot` SPA validators), Phoenix Channel bidirectional frames & 5-tuple framing (`prefixItems` + `protocol-manifest.json`), non-HTTP boundaries (local IPC, MCP, SQLite JSON, webhooks, evidence), and three-runtime fixture parity.
   - **View-Ready Portal Projections & Stateless SPA Contract**: Portal HTTP endpoints declare view-ready response DTOs (`Portal*View`) in TypeSpec so Elixir computes `allowed_actions` (`can_takeover`, `can_switch_agent`, `can_cancel`, `disabled_reason`), server-derived badges/counters, `state_version`/`redaction_version`, and `context.field_errors` once server-side — keeping the Solid 2.0 SPA a thin, discardable projection layer (URL params + server snapshots + minimal transient UI signals; zero client-side business state machine or duplicate domain validation; REST invalidation via `@solidjs/router` `query`/`revalidate` + `ETag`, realtime gap recovery via snapshot drop-and-refetch).

3. **One Wire Error Envelope Across HTTP & Channels**:
   - Unified shape: `{"error": "<catalog_code>", "retry": "<disposition>", "detail"?: "...", "context"?: {...}}`.
   - Channel `{:error, ...}` replies use the exact same envelope (`stale_room_seq` carries `context.current_room_seq`, never `"stale_room_seq:N"` string concatenation).
   - Elixir compiles a single `SymmetryControlWeb.Protocol` + `WireErrors` module driven by the manifest and catalog:
     - Zero `ContractRequest.decode_map/1` escape hatches; every daemon/portal/channel payload validates against its compiled schema.
     - Uncatalogued error atoms fail tests and never leak `Atom.to_string/1` or `inspect/1` onto the wire.
     - Conformance tests verify `Phoenix.Router.routes/1` + Channel `dispatch/3` clauses ⇔ `protocol-manifest.json` (1:1 parity) and validate responses in `:test`.
   - Go exposes one `daemon/internal/control` port interface + `ContractFakeControl` test adapter backed by the embedded manifest and Draft 2020-12 validator, replacing ~55 ad-hoc `httptest.NewServer` fakes.
   - **Strict closed-schema lockstep evolution**: all exported request and response schemas are strictly closed (`unevaluatedProperties: false` / `additionalProperties: false`) and validated in lockstep across all three runtimes in `:test` and contract checks; protocol evolution happens within one PR guarded by `protocol_version` handshake mismatch rejection rather than lenient runtime fallbacks.

4. **Zero JS / Zero `npm` Tooling** ([ADR-0003](../adr/0003-typescript-only-bun-pnpm-tooling.md)):
   - Migrate all 8 remaining `.js`/`.mjs` files (`contracts/scripts/*`, `frontend/scripts/*`, `frontend/eslint.config.js`, `scripts/render-seo-assets.mjs`) to strict `.ts`.
   - Run all contract compilation, generation, parity checks, and tests via `bun` / `pnpm` (`package.json`, `.harness/checks/contracts.ts`, `.harness/checks/hygiene.ts`), running `eslint.config.ts` via `bunx --bun eslint` (or with explicit `jiti`).
   - Add a standing `hygiene.no-js-no-npm` gate rejecting tracked `.js`/`.mjs`/`.cjs` files (`git ls-files`) and `npm`/`npx` CLI invocations across scripts/workflows while permitting `npm:` package-alias specifiers in `package.json` dependency maps.

---

### Pillar B — Elixir Control Plane Deepening (`control/`)

1. **Core Execution Ecto Schemas & `Tasks` Context**:
   - Define standard Ecto schemas for `tasks`, `workrooms`, `runs`, `execution_requests`, `leases`, and `worktree_claims` (matching `accounts/` and `archive/`), deleting the 4 duplicated UUID cast/dump helpers.
   - Consolidate all **Task** creation (`portal/workspace.ex`, `workrooms/messages.ex`, `pr_review/human_fallback.ex`) into `SymmetryControl.Tasks.create!/2` with explicit `:origin` (`:portal | :promotion | :trigger`), unified numbering, defaults, room creation, and initial event emission.
   - Consolidate GDD **Stage Intent** settlement into one production function `Gdd.Intents.record_receipt/3` (`Runs` delegates to it; break the `Gdd ↔ Intents ↔ Runs` call cycle and delete the test-only `Gdd.settle_intent` path). Keep `pr_review_requests` and `gdd_stage_intents` distinct (no premature merging).

2. **`Execution.Fence` (Single 6-Tuple Verifier)**:
   - *Amendment (architecture deepening)*: `SymmetryControl.Execution.Fence` is the **Run Fence**, the single owner of run lock order, locked column lists and fence verification. Callers enter it through a **Lock Profile** (`lock_live!`, `lock_holder!`, `lock_terminal!`, `lock_expiry!`, `lock_instance!`, `lock_stop_run!`, ...): each locks exactly the rows one kind of Run operation needs, in the one canonical order (`task → room → run → execution_request → lease`), verifies them and returns the locked chain. There is no locking-mode or window option.
   - Returns a closed catalog error set (`:ownership_lost`, `:lease_expired`, `:terminal_grace_expired`, `:unauthorized`).
   - Replaces `Support.authorize_fence!`, inline `Runs` fence helpers, and `WorkroomChannel`'s inline `FOR SHARE` lock / `credential_owns_run` queries.

3. **`Worktrees.Occupancy` (Single Owner of the Writer Lock)**:
   - *Amendment (architecture deepening)*: `SymmetryControl.Worktrees.Occupancy` owns the physical writer hold on one (Instance, Worktree): the **Writer Lock** claim plus the append-only **Stop Facts** that release it.
   - A `WaitStopped` **Stop Proof** satisfies the barrier only for its own Run; a run-only target without a physical claim remains fail-closed.

4. **`Workrooms.Command` Pipeline & Dissolving `Workrooms.Support`**:
   - Higher-order `Workrooms.Command.run/7` encapsulating credential-class check, canonical lock, request digest, idempotency receipt lookup/conflict/exact replay, body execution, receipt persistence, and post-commit PubSub broadcast via `Workrooms.Notify` (eliminating domain → `SymmetryControlWeb.Endpoint` dependency).
   - Replaces ~12 hand-rolled mutation ceremonies and 16 manual `EventLog.broadcast` call sites.
   - Deletes the shallow ~50-delegate `Workrooms` facade and `Portal` pass-through facade; dissolves the 790-LOC `Workrooms.Support` grab-bag into cohesive owning modules.

---

### Pillar C — Go Daemon Deepening (`daemon/`)

1. **Consolidated Transport & Phoenix Session (`internal/control` + `internal/phx`)**:
   - Collapse 3 HTTP clients (`control/client.go`, `collector/http_uploader.go`, `cmd/symmetryd/mcp_proxy.go`) and 3 validator instances into one deep `internal/control` module using the generated contract bindings, selecting credential class by operation, enforcing pre-emission scrubbing at the seam, and surfacing one `ProtocolError` with `Disposition()`.
   - Extract `internal/phx` (`Session.Join`, `Channel.Push`, `Channel.Frames`) encapsulating Phoenix V2 5-element framing, `vsn=2.0.0`, `base64url.bearer.phx.` auth subprotocol, heartbeat, ref correlation, reconnect backoff, and optional instance-token topic multiplexing. Shrink `FleetClient` to ~30 lines and remove `sym_inst_` prefix checks from business code.
   - Expose typed realtime frame senders (`run:chunk`, `run:turn_started`, `run:diff_update`) and `PUT /runs/:id/steer/:cid/unapplied` on `internal/phx` + `internal/control` verified against `ContractFakeControl` (wiring live subprocess streaming directly inside `internal/supervise.Run` in Goal `0028` without double-wiring legacy launch paths). *(Goal `0032` retires the daemon `run:turn_started` and `run:diff_update` senders; see §5.1.)*

2. **Durability Phase 1 (Unified Lock + SQLite Hygiene + Delete Fake Seams)**:
   - Replace 4 duplicate OS lock implementations with one `internal/oslock` (`Acquire(namespace, key, Blocking|NonBlocking)`).
   - Delete pass-through single-adapter wrappers (`gdd/journal.go`, redundant `SetCursor` abuse for non-collector flags).
   - Preserve `PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON;` and add `_txlock=immediate` on `state.db` and `collector.db` (never downgrade `synchronous=FULL` to `NORMAL`, so acknowledged launch intents, outbox effects, and stop receipts survive OS crash or power loss); defer the physical `collector.db → state.db` table absorption to Goal `0030` (resident single-owner `symmetryd serve`) so multi-process subcommands during `0027`–`0029` never trigger cross-process `SQLITE_BUSY` write storms.
   - *Amendment (ADR-0006)*: there is no `collector.db` and no absorption or import step; the `collector_*` tables are part of the one `state.db` schema.

3. **Unified `harness.Adapter` Registry (`internal/harness/<kind>`)**:
   - Implement the design-specified `harness.Adapter` interface with one package per existing CLI (`claude_code`, `codex`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`) registered in a single table—collapsing 10 files / 14 switches as a pure behavior-preserving refactor.
   - Each adapter owns: `Describe` (kind, binary and the `Capabilities` shared between heartbeat and turn runtime), `Probe`, `ValidateReadOnly`, `Invocation`, `ParseStreamEvent`, `BindNativeConfig` (for `harnesssync`), and `Spec.CccName` (for `agentswitch`); its transcript decoder for `collector` lives in the same package.
   - *Amendment (architecture deepening)*: adapters have no `Start`/`Session` surface and never start a process. `registry.Plan` turns a caller command into the launch that `internal/supervise` runs (see [daemon harness §1.2](daemon-harness-and-automation.md#12-go-harnessadapter-contract--honest-capability-semantics)).

4. **Single Supervised-Run Lifecycle (`internal/supervise`)**:
   - Replace 4 divergent `proc.StartTree` / `WaitStopped` launch paths (`launch.go`, `workroom.go`, `gdd_executors.go`, switch resume) and 3 conflicting env builders with `internal/supervise.Run(ctx, Plan) (Outcome, error)`.
   - Enforces one invariant chain for every run: writer claim → unified child env policy (VCS-token stripping, frozen bundle projection, single credential source) → streaming pre-emission scrubber → live `run:turn_started`/`run:chunk` emission → OS `WaitStopped` **Stop Proof** → durable stop receipt → evidence capture → release & replay.
   - *Amendment (architecture deepening)*: `internal/execution` owns the **Supervised Run** chain for a Run (writer claim, lease renewal, durable Stop Proof receipt before Writer Lock release, NoLaunchStop for a Run that never started, evidence capture, exactly one terminal, replay) and wraps `supervise.Run`, which owns only the process tree and its Stop Proof. Stops written by the GDD writer carry Diff evidence ([ADR-0005](../adr/0005-control-daemon-execution-lifecycle.md)).
   - Drains ~8k+ LOC out of `cmd/symmetryd/` so `package main` is strictly CLI flag parsing and composition.

5. **Collector Decoder / Checkpoint Split (`internal/collector`)**:
   - Narrow the default provider seam to a pure record-scoped **`RecordDecoder`** (`Decode(record, state) -> (drafts, nextState, err)`), moving all ~20 engine checkpoint fields (`SourceOffsetEnd`, `SourcePrefixSHA256`, `SourceTailSHA256`, `SourceRecordDigest`, `OversizedRecordOffsetEnd`, split-record watermarks) strictly inside the collector engine.
   - Support two clean internal collector mechanisms for non-trivial sources:
     - **Deferred-emission queue (`Defer/Flush`)** owned by the engine so `codex` (deferred fallback reconstruction) and later `copilot` (delayed/zero-turn `events.jsonl` materialization) express deferred semantics declaratively without hand-stamping engine offsets or continuations.
     - **`SnapshotSource`** internal seam for table-snapshot sources (`opencode_sqlite`).
   - Make `collector.Scrubber` return `(result, error)` (never silently turning scrub failure into empty text): transient scrub-engine errors halt and retry without advancing the watermark, while deterministic single-record scrub failures emit a plaintext-free `archive-quarantine-request` receipt and advance the watermark so one poisoned record can never deadlock a session. Pass `poll_budget` explicitly rather than via `context.Value`.
   - Move each CLI's decoder into its owning `internal/harness/<kind>` adapter.

6. **Resident Single-Owner Daemon & 0600 Local IPC ([ADR-0002](../adr/0002-resident-daemon-local-ipc.md))**:
   - `symmetryd serve` becomes the sole resident owner of unified `state.db` (absorbing `collector.db` here with WAL + `synchronous=FULL` + `busy_timeout=5000` + `_txlock=immediate` + single-writer `MaxOpenConns=1` / multi-reader pool topology), active **Supervised Runs**, `internal/phx` sessions, collector ticks, and the in-memory scrub registry.
   - *Amendment (ADR-0006)*: nothing is absorbed or imported from `collector.db`; `state.db` is created with the collector tables.
   - Expose an owner-only local IPC endpoint (`0600` Unix domain socket in a `0700` dir / Windows Named Pipe with `FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS` and explicit current-user SID SDDL denying `Everyone` and `Authenticated Users`, verified in `--group daemon-windows`) using a compact internal RPC contract.
   - Runtime subcommands (`workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) delegate to the resident daemon and fail closed with an actionable diagnostic if `serve` is offline; offline commands (`enroll`, `probe`, `recover`, `status`, `version`) work locally. Interactive hosts run `symmetryd serve` via OS user service supervision; isolated `instance_kind = 'automation'` containers never mount host IPC and run their own container-local `symmetryd serve` entrypoint.
   - Delete `scrub_custody.go`, `scrub_custody_lock_*`, cross-process lock namespaces (`relay-import-locks`, `worktree-evidence-locks`, `switch-exec-locks`, `command-exec-locks`, `merge-apply-locks`), PID probes, and `workroom.Relay`'s 5 optional store interfaces.

7. **First-Class GitHub Copilot CLI (`copilot`) Adapter & Decoder (Dedicated Feature Goal `0031`)**:
   - Added cleanly as a single self-contained package (`daemon/internal/harness/copilot`) once the `harness.Adapter`, `internal/supervise`, `RecordDecoder` (`Defer/Flush`), and resident `serve` seams are locked in—validating the new plugin seam with zero core daemon edits outside registry registration.
   - Covers `copilot` probe (with minimum supported CLI feature check and graceful degradation), headless/ACP execution (`copilot --acp` (ACP over stdio) / `copilot -p --output-format=json`), `~/.copilot/mcp-config.json` config projection, `~/.copilot/session-state/<session-id>/events.jsonl` transcript collection, and recorded golden stdio/JSONL fixtures under `testdata/`.

---

## 3. Execution Roadmap & Goal Dependency Graph (`0024`–`0031`)

To keep every goal crisp, independently verifiable within ~12 hours, behavior-preserving where refactoring, and ideal for autonomous GDD execution in fresh sessions, the roadmap decomposes into **8 clean-boundary goals**:

```text
0024 (TypeSpec Protocol Seam + Draft 2020-12 + Zero-JS/Bun + Lockstep Cutover)
  ├──► 0025 (Elixir Protocol Adapter + Core Ecto Schemas + Tasks + GDD Receipt)
  │      └──► 0026 (Elixir Execution.Fence + Worktrees.Occupancy + Workrooms.Command)
  └──► 0027 (Go Protocol/HTTP Consolidation + internal/phx + Unified Lock)
         └──► 0028 (Go harness.Adapter Registry + internal/supervise Refactor)
                └──► 0029 (Go Collector RecordDecoder Split + Defer/Flush Engine)
                       └──► 0030 (Resident symmetryd serve + collector.db Absorption + 0600 Local IPC)
                              └──► 0031 (GitHub Copilot CLI First-Class Adapter & Transcript Collector)
```

*(Note: Goal `0024` aligns all three runtimes in lockstep on canonical `claude_code`, `protocol_version`, mandatory `runtime_epoch`, and closed Draft 2020-12 schemas so main stays 100% green at every step. After `0024` lands, the Elixir track `0025 → 0026` and the Go track `0027 → 0028 → 0029 → 0030 → 0031` are completely decoupled across the TypeSpec protocol seam and can execute independently or in parallel.)*

---

## 4. Standing Invariants Across Every Goal

- **PostgreSQL 18 strictly preserved**; no PGlite; all hand-written source files `<= 1,000 LOC`.
- **Zero `.js`/`.mjs`/`.cjs` files and zero `npm` invocations** once `0024` lands.
- **No backward-compatibility shims or dead aliases**: clean cutover in each goal, removing obsolete wrappers, non-production test helpers, and orphaned routes/files.
- **Interface is the test surface**: every deepened module is verified through its external seam (and contract fixtures where crossing the wire); non-production test bypasses are deleted, not preserved.
- **Gate parity**: `bun run .harness/check.ts` (all applicable groups) passes green on every goal commit before merge.

---

## 5. Protocol Simplification & Formal Verification (`0032`–`0034`)

This section applies the [Enduring Design Principles](README.md#enduring-design-principles) to the Control ⇄ daemon protocol that `0024`–`0031` produced. The scope is the protocol layer only: Control and the daemon are the stateful peers; the browser is a thin projection consumer (Principle 3).

### 5.1 Simplification target (Goal `0032`)

Accidental duplication and unnecessary locks observed on `main` after PR #426 (`17bb96db`):

| Concern | Current shape | Target |
| --- | --- | --- |
| Steer settlement | Three spellings of one transition: WS `run:command_ack` (`outcome: applied \| rejected \| unknown`), the HTTP `PUT /api/v2/runs/:run_id/steer/:command_id/unapplied` schema `SteerUnappliedRequest.status` (`held \| rejected \| superseded \| aborted`), and `Workrooms.Steering.resolve_unapplied/4`, which accepts only `not_applied_proven \| receipt_unknown` (so schema and controller disagree). | Steer outcomes settle only on the idempotent HTTP steer endpoints with one closed vocabulary `applied \| not_applied_proven \| unknown` (`unknown` holds the tracker as `steer_unknown`; see [collaboration-and-context.md §7](collaboration-and-context.md#7-formal-state-table--required-property-suite)). `run:command_ack` remains the channel's delivery acknowledgement for every command kind and the settlement of `abort` and `approve_tool`, but never settles a steer. |
| Turn start | HTTP `StartTurn` with `dispatch_only: true` (pre-launch seed authorization), HTTP `StartTurn` activation, then a daemon WS `run:turn_started` that Control re-broadcasts. | One server-authoritative `StartTurn` transition; Control broadcasts `run:turn_started` after its commit. The `dispatch_only` redaction guarantee (a quarantine racing launch never lets that turn publish) is preserved. |
| Diff projection | Inbound WS `run:diff_update` beside HTTP `PUT /api/v2/tasks/:task_id/diff`; outbound `room:diff_updated` beside the `diff` inside `room:state_updated`. | HTTP in; the diff is part of the room projection, increments `state_version`, and reaches clients through `room:state_updated` only. |
| Browser commands with HTTP twins | WS `take_driver`, `pause_takeover`, `switch_agent`, `redact_event` beside `POST /api/v2/tasks/:task_id/{driver,pause-takeover,switch}` and `POST /api/v2/workrooms/:workroom_id/events/:seq/redact`; WS `room:get_switch` polling beside the room projection. | HTTP only; switch progress arrives in the room projection. Channel-only commands (`post_message`, `approve_tool`, `update_plan_item`) stay on the channel with one typed reply each. |
| Read-path ordering | `Workrooms.Query.ordered_projection_read/3` takes `pg_advisory_lock` / `pg_advisory_xact_lock` and allocates `projection_version` by `nextval('workroom_projection_seq')` at read time; the lock exists only to order reads. | A per-room `state_version` incremented inside every transaction that changes the room projection; reads are plain `REPEATABLE READ` snapshots with no advisory lock and no sequence allocation. |
| Preview forwarding | `Workrooms.ChunkTracker` (singleton GenServer + node-local ETS producer lease) plus a `Fence.verify_stream!/3` `FOR KEY SHARE` transaction per chunk. | Previews keyed `(run_id, turn_id, runtime_epoch, chunk_seq)`, authorized once per active turn and held as bounded per-socket channel state; no node-global serializer and no per-chunk row lock or transaction in the preview path (the socket transport keeps its per-frame credential revalidation). Previews stay tentative and end at the finalizing `room:event` or `run:turn_ended`. |
| Browser ordering | Client clocks `projectionVersion`, `planSeq`, `approvalsSeq`, `diffVersion`, a `pendingOutOfOrder` buffer with a 250 ms gap timer, and `room:get_switch` readback. | One watermark triple `(room_seq, state_version, redaction_version)`; any gap, reset, or redaction change replaces the view from an authoritative server snapshot. |
| Untyped carriers | `RoomEvent.payload`, `RunCommand.payload`, `RunCommandFramePayload.payload`, `ApprovalRequest.payload`, and `RoomStateUpdated` submodels are `unknown`; channel replies share the untagged 11-way `WorkroomOkReply`; live-frame models in `models/legacy/` duplicate `models/hotpath.tsp`; the `RunFence` primitive still names `runtime_id` while `Execution.Fence` verifies `instance_id`. | Kind-discriminated payload models, one reply model per channel event, one model per frame shape, and a `RunFence` primitive matching the 6-tuple in §5.2 until D1 stage 2. [D6 (2026-12-25)](../adr/0005-control-daemon-execution-lifecycle.md) removes `generation` and `runtime_epoch` from the mutating wire at that cutover. |

*Amendment (architecture deepening)*: the Untyped carriers row records the pre-`0032` shape. `RunCommand.payload` and `models/legacy/` no longer exist.

Retained deliberately (Principle 2): the **Run Fence** row-lock chain for run mutations, the **Writer Lock**, CAS driver transfer, and stateful Phoenix Channel sessions for joins, post-commit notifications, command pulls, and previews.

### 5.2 Formal verification scope (Goals `0033`–`0034`)

Owner decision e4947 limits Quint/TLC to two bounded Control ⇄ daemon models:

- **Run Fence:** the pre-cutover 6-tuple (`run_id, generation, claim_id, runtime_epoch, lease_token, instance_id`), lease expiry and terminal grace, exact terminal replay, credential revocation, and production restart and crash semantics. `0033a`–`0033b` established the gate and conformance replay; M2–M3 replace simulated database mutations with production behavior. [D6 (2026-12-25)](../adr/0005-control-daemon-execution-lifecycle.md) supersedes that identity at D1 stage 2 without weakening authorization or terminal recovery.
- **Release seam:** a Control writer claim and immutable stop fact, daemon journal, release and acknowledgement loss/duplication/reordering, pause on either side of release, and restart on either side. M7 covers safety and weak-fairness liveness at that seam. It supersedes `0033c`'s larger run-authority model; it does not model full Writer Lock and Agent Switch behavior.

The CAS collaboration ledger and Snapshot Relay (`0034a`–`0034e`) are verified with executable property and integration tests against production seams, not additional Quint specs or trace replays. The browser remains outside the formal models (Principle 3). StreamData and the other [required property suites](collaboration-and-context.md#required-invariants-checked-via-streamdata--fast-check-stateful-generators--integration-tests) are per-PR gates; TLC checks a bounded configuration, not an unbounded proof.

Toolchain and CI boundary: use `bun run .harness/check.ts --group formal` with pinned Quint installed through pnpm/Bun and Temurin JDK 25. M1 moves TLC verdicts to its direct exit status and its JSON artifacts ([ADR-0004](../adr/0004-structured-gate-evidence.md)); M2 moves conformance onto those checker traces. Keep `.github/workflows/formal.yml` outside per-PR `ci.yml`, callable manually and by `release.yml`. No shipping artifact or runtime path depends on Quint or the JVM.

### 5.3 Roadmap

`0032` simplified the protocol paths; `0033a`–`0033b` added Run Fence verification and conformance.
The [goals index](../goals/README.md#archived-collaboration-and-migration-goals) records the migration order and the separately scoped executable collaboration tests.
