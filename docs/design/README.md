# Symmetry v2 Core Design

Status: **normative v2 target design** (superseding [v1-archive/](v1-archive/README.md); items below are required implementation contracts, not claims of already-shipped runtime features).

Symmetry v2 is a **team-native engineering control plane and collaborative workspace**. It pairs a central self-hosted **Elixir / Phoenix + Ecto + Oban + PostgreSQL 18** server with a lightweight per-member **Go Daemon** installed on each engineer's machine or dedicated automation runner.

Symmetry's daemon is **not** a coding agent. It supervises, synchronizes, and collects telemetry from existing coding-agent CLIs already installed on member instances (**Claude Code, Codex, GitHub Copilot CLI, OMP, Pi, OmO, OpenCode, DSH, Antigravity**), turning isolated local CLI sessions into a shared, relayable, searchable, self-improving team system.

---

## 1. Executive Vision & Core Differentiators

v1 proved fenced execution (`runtime_id + runtime_epoch + run_id + generation + claim_id + lease_token`) and transactional settlement in PostgreSQL, while accumulating **593,877 physical lines across 1,449 files** under the five repository roots (`534,976` lines across the four non-script roots; `279,507` non-test/non-fixture lines overall, or `250,030` excluding `scripts/`). Much of that footprint enforces single-operator constraints eliminated in v2: exact executable SHA-256 promotion gates, OmO forced flag stripping, a custom dual-UID Linux containment stack (`175` daemon files / `115,290` lines), a custom VCS mutation broker, and an Effect-TS + React frontend driven by coarse whole-view invalidation refetches.

Symmetry v2 targets a **forecast** ~74% total footprint reduction (`593,877 → ~157,000` physical lines; generated bundle removal is tracked separately from hand-authored complexity) around six product pillars:

1. **In-Place Human Relay (`Human A → Human B`)**: Engineer B joins the exact same web **Task Workroom** and steers or takes the driver seat in place while the dirty worktree stays untouched on Instance A. Physical snapshot relay stages an immutable candidate commit first, runs secret/size/exclusion checks directly against the staged candidate's immutable blobs, and binds preview/consent to that exact scanned `candidate_oid`, file list, destination, and expiry.
2. **Same-Worktree Mid-Task Agent Switching (`Agent A → Agent B`)**: Switch coding CLIs in the **same physical worktree** (`(instance_id, worktree_id)` keyed on the per-worktree `--git-dir` **host filesystem identity**, rejecting attachment if filesystem identity cannot be established). Physical writer claims persist across all turn outcomes until same-owner `WaitStopped` proof or verified continuation by that exact owner, followed by local `ccc continue` CLI seeding using switch-private staging / explicit `switch_id` installation markers where evidenced or Constructed Context fallback, plus an honest multi-stage **Fidelity Report**.
3. **Rigorous Multi-Agent & Multi-Human Workrooms**: Scoped rooms and follower-only threads with server-derived attribution envelopes, `@mention` wakeups, epoch-bounded `max_agent_hops`, `NO_REPLY` silence semantics, physical `(instance_id, worktree_id)` single-writer locks, contiguous `observed_room_seq` Held-Draft freshness guards, and structured side-panel state (Contract, Plan, Diff, Artifacts).
4. **Execution Continuum**: Tasks transition cleanly across **Interactive Co-working** (default), **GDD Autonomous Pipeline** (`Implement → Simplify → Cross-Agent Review → Gates → PR` with immutable Git commit OID subject binding, live remote branch/PR head ref verification, and safe **Pause / Take Over**), and **Trigger Automation** (GitHub / Azure DevOps webhooks & Oban cron executed only in an externally isolated profile over exported evidence packets with `mode_generation`-fenced narrow-credential posting).
5. **Centralized Team Session Archive, Recall & Dreaming**: Zero intra-team privacy walls. Daemons scrub secrets **before** every durable/live projection, ingest immutable session events into PostgreSQL 18 native FTS (`tsvector` + GIN), expose bounded provenance recall MCP tools (`symmetry_recall`, `symmetry_get_turn`, `symmetry_get_room_turns`, `symmetry_sketch`, `symmetry_scan`), and run **Team Dreaming** (`Orient → Gather → Consolidate → Prune`) producing attributed, project-scoped memory proposals.
6. **Unified Team Harness Sync & Calm 60/120Hz Solid 2.0 UI**: Single-source immutable Git bundle revisions syncing Skills, Rules, MCPs, and Profiles safely into native CLI configs without backing up unmanaged user secrets, paired with a **Solid 2.0** frontend streaming fine-grained Phoenix Channel deltas.

---

## 2. Fixed Architectural Decisions (Owner-Locked)

Material deviations require an explicit evidence-backed design amendment approved by the owner.

| Area | Fixed v2 Decision | Superseded v1 Choice |
| --- | --- | --- |
| **Topology** | Central Elixir/Phoenix + Ecto + Oban + PostgreSQL 18 server; per-member or dedicated-automation Go Daemon (`symmetryd`). Single release binary serves built static SPA. | Single-operator server + machine-token daemon. |
| **Trust & Auth** | Single-team trust model; **no RBAC**, **no mobile app**. **Zero-secret Microsoft Entra ID**: browser-bound server login transaction + SPA Auth Code + PKCE (`id_token` → `HttpOnly` cookie); Daemon Device Code Flow redeeming a **delegated v2 API access token** (`scp` includes `Instance.Enroll`, never interchangeable with browser ID tokens). Loopback opt-in dev bypass compiled only in `:dev`/`:test`. | Shared static `operator_token` / `enrollment_token` strings. |
| **Trust Domains** | Member interactive instances vs. **externally isolated automation profile** (`instance_kind = 'automation'`: separate OS/container principal with zero access to daemon files/IPC, personal `$HOME`, shared Git object stores, or posting credentials; exported diff/evidence packet + separate deterministic poster). | Undifferentiated machine pool or root-installed dual-UID `c-gate`. |
| **Daemon Role** | Single resident owner (`symmetryd serve`, [ADR-0002](../adr/0002-resident-daemon-local-ipc.md)) acting as supervisor, event transceiver, harness syncer, and session collector over installed CLIs (`claude_code`, `codex`, `copilot`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`) behind one `harness.Adapter` registry. Never an LLM agent runtime itself. | Native adapters gated on exact CLI binary hashes + `generic` stub + multi-process lock/custody coordination. |
| **Harness Probing** | **Kill SHA-256 binary-digest pinning.** Retain bounded probe deadlines, clean env setup, argument integrity, and `WaitTurn`/`WaitStopped` lifecycle barriers; project an honest runtime **Capability Matrix** where `--help`/semver is discovery, not proof of sandbox or seed fidelity. | `HashExecutableFile` SHA-256 promotion gates (`executable_digest.go`). |
| **Skills & Extensions** | **Kill forced `--no-skills` / `--no-extensions` stripping.** Project approved immutable team Harness Bundles into Symmetry-owned directories/includes/per-run config paths (never unattended overwrites of mixed user files); require explicit human approval for executable Skill scripts / stdio MCP definitions. | OmO hardcoded `--no-skills --no-extensions` (`omo/profile.go`) and restricted tool lists. |
| **Process Isolation** | Standard OS process-tree lifecycle (`WaitStopped` via Windows Job Objects; Linux process groups + optional unprivileged `systemd-run --user` scope). **Retire dual-UID `linux-gate` / `clonebootstrap` C/Go stack.** | Root-installed dual-UID `A/B` `c-gate` + `git_clone_v2` quarantine. |
| **VCS & Subject Binding** | Native **`git`, `gh`, and `az` (`az repos pr` + `az devops invoke` Refs/Threads APIs)** in deterministic stage steps with all-state `action_key` reconciliation and live PR source-ref `objectId` / `headRefOid` readback (requiring human confirmation before publishing whenever an interactive shared OS account shares native Git/`gh`/SSH credentials with agent turns). Interactive turns use cheap `git status`/`diff` display state (`GIT_OPTIONAL_LOCKS=0`); GDD review/gate/publish stages freeze an **immutable Git commit OID** verified in a clean disposable checkout without v1's custom `subject.go` Goal `tree_digest` blob-rehash ceremony. | Custom `ProviderAccess` broker + custom `subject.go` Goal `tree_digest` blob-rehash ceremony. |
| **Credentials & Scrubbing** | Four explicit credential classes (`user_session`, `instance_token`, `run_token`, `recall_mcp_token`) with continuous use-time parent/user/group checks. Pre-emission scrubber runs **before** every WS delta, outbox write, archive upload, and MCP reply, withholding unresolved chunks on overflow/restart; immutable `turn_id` quarantine emits content-free room tombstones + `redaction_applied` events, tracks exact Dream model-input `turn_id`s to physically redact all derived revisions (`title`, `summary_line`, `body_markdown`, `excerpt`), and triggers rotation. | Manual env wiring + partial provider token broker. |
| **State & Fences** | PostgreSQL authority, optimistic `lock_version`, separate collaborative `Task` vs. independently retryable `ExecutionRequest` (`execution_requests` + `runs` + `leases` 6-tuple fence), and physical `(instance_id, worktree_id)` writer lock. | Single active run per `Goal`/`Task` blocking concurrent read-only reviewers. |
| **Session Archive & Search** | Immutable source-incarnation turn ingestion with hard decompressed/per-field/token caps; PostgreSQL 18 `tsvector` (`IMMUTABLE` scalar columns) + `GIN(files_touched)` + Funes Recall MCP. Reserve `pg_trgm` / `pgvector` seams without Phase 1 embeddings. | `run_events` only for Symmetry runs; no ad-hoc CLI collection or recall MCP. |
| **Team Memory** | Oban **Team Dreaming** (`Orient → Gather → Consolidate → Prune`) freezing exact eligible uncommitted `turn_id`s (`dream_attempt_inputs`) + per-attempt spend reservations before model dispatch (leaving late-committed lower turns eligible), fenced `(claim_owner, claim_attempt_id)` CAS commit rechecking all input `turn_id`s against quarantine, `>= 1` validated citation per revision, and attributed project-scoped proposals. | Static `context_snapshots` with no cross-session consolidation. |
| **Frontend Stack** | **Drop React 19 & Effect-TS completely.** Rewrite on `solid-js@2.0.5`, `@solidjs/web@2.0.5`, `@solidjs/router@2.0.1`, `@solidjs/vite-plugin@3.0.1`, **Vite 8**, pinned `@ui-sdk/core` + `@ui-sdk/solid` behind `src/primitives/`, custom `@tanstack/virtual-core` adapter, Worker Shiki, strict untrusted-HTML sanitization, and two-step headless portal + StyleX/Tailwind 4 gate. | React 19 + TanStack Query + Effect 3.22 + Radix + `portal:invalidations` full refetch. |
| **Wire Contracts & Protocol Seam** | **TypeSpec (`contracts/spec/*.tsp`)** is the single authoritative protocol source ([ADR-0001](../adr/0001-typespec-protocol-seam.md)), natively compiling to **OpenAPI 3.1**, closed **JSON Schema Draft 2020-12** (`"$schema": "https://json-schema.org/draft/2020-12/schema"`, copied into `daemon/internal/contracts/schemas/` for `//go:embed`, format assertions enabled), `protocol-manifest.json` (HTTP + Phoenix Channels), and the closed `errors.json` catalog. Enforced with strict raw-JSON wire scanning (rejecting duplicate keys, invalid UTF-8, and bare integers outside IEEE-754 safe range) and shared positive/negative fixtures across Elixir **`jsv`**, Go **`santhosh-tekuri/jsonschema/v6`**, and Bun/TS **`Ajv2020`** (browser SPA uses compile-time zero-`eval` generated validators, never bundling `ajv`). | 45.4k-line v1 `schema_bundle.json`, Effect AST codegen, and hand-authored Draft 7 files (`ex_json_schema` / `jsonschema/v5`). |
| **JS/TS Tooling** | All non-Elixir/non-Go scripts, configs, emitters, harness checks, and tests use **strict TypeScript** executed via **Bun / pnpm** with **zero `.js`/`.mjs`/`.cjs` files** and **zero `npm` CLI invocations** ([ADR-0003](../adr/0003-typescript-only-bun-pnpm-tooling.md)). | Mixed `.mjs`/`.js` scripts and Node CLI invocations. |

---

## 3. Explicit Non-Goals (v2)

- **No multi-tenant / intra-team RBAC**: Every authenticated team member in the configured Entra ID tenant (and optional `ENTRA_REQUIRED_GROUP_ID`) has equal team access. Trust separation is between **authenticated team members** and **untrusted external inputs** (fork PRs, repo-supplied hooks, unsanitized Markdown), enforced via dedicated automation instances and rendering boundaries—not human role hierarchies.
- **No IDE lock-out illusion**: Physical `(instance_id, worktree_id)` locking coordinates Symmetry-managed `:writer` runs; it does not claim kernel-level file locking against the developer editing their own checkout in VS Code or Neovim.
- **No mobile native app or Symmetry-hosted coding loop**: Symmetry never implements its own `bash`/`edit` agent loop in Elixir or Go.
- **No Phase 1 vector / embedding pipelines** and **no `solid-bits.dev`** (Commons Clause + WebGL noise).

---

## 4. Design Document Map

| Document | Scope & Required Contract Contents |
| --- | --- |
| [`simplification-audit.md`](simplification-audit.md) | Verified 1,449-file / 593,877-line codebase census, exact disjoint deletion file sets, package custody/durability obligations, and forecast footprint reduction. |
| [`architecture-and-auth.md`](architecture-and-auth.md) | Topology, PG 18 relational schema & authoritative ID glossary, browser-bound PKCE vs. delegated API Device Code auth, four credential classes & revocation, pre-emission scrubbing, external-effect idempotency, and webhook verification. |
| [`collaboration-and-context.md`](collaboration-and-context.md) | Workrooms, Threads, attribution envelopes, epoch-bounded `max_agent_hops`, physical `(instance_id, worktree_id)` writer lock, durable `WaitStopped` switch handoff, local `ccc` CLI JSON contract, contiguous `observed_room_seq` Held-Drafts, consented worktree relay, and CAS driver transfer. |
| [`sessions-memory-dreaming.md`](sessions-memory-dreaming.md) | Pre-emission scrubber & quarantine/rotation procedure, immutable source-incarnation turn identity, decompressed/field/token caps, PG 18 `IMMUTABLE` FTS DDL, Funes MCP (`symmetry_get_turn` vs. `symmetry_get_room_turns`), and PG-claimed Team Dreaming proposals. |
| [`daemon-harness-and-automation.md`](daemon-harness-and-automation.md) | Retained probe/stop barriers without SHA-256 pinning, single-source Harness Bundle sync & symlink/executable guards, enrolled Automation Instance isolation for external PRs, GDD OID subject binding, Pause/Takeover reconciliation, and `az devops invoke` PR threads. |
| [`frontend-solid2-ui-dx.md`](frontend-solid2-ui-dx.md) | Solid 2.0 store & contiguous watermark Channel reducer, client command idempotency, untrusted Markdown/snippet sanitization, byte-bounded history/worker caches, two-step `@ui-sdk/solid` + StyleX/Tailwind 4 spike, and production frame-work vs. display-refresh gates. |
| [`visual-system-stitch.md`](visual-system-stitch.md) | Owner-approved Google Stitch visual design system (**Obsidian Liquid Glass** Dark & **Warm Alabaster Silk Glass** Light): exact color/surface/bevel/shadow/motion/typography tokens and 3 flagship screen blueprints (Workroom, Sessions & Dreaming Memory, Instances & Harness). |
| [`architecture-refactor-v2.md`](architecture-refactor-v2.md) | Architecture deepening & TypeSpec protocol seam roadmap (`0024`–`0030`): TypeSpec single-source protocol seam, unified Error Catalog, Elixir domain deepening (`Tasks`, `Execution.Fence`, `WriterLock`, `Workrooms.Command`), Go deepening (`internal/phx`, `harness.Adapter` + Copilot CLI, `internal/supervise`, `RecordDecoder` split, resident `serve` + 0600 local IPC), and zero-JS/zero-`npm` TypeScript + Bun/pnpm tooling. |
| [`v1-archive/`](v1-archive/README.md) | Superseded v1 design documents retained strictly for historical provenance. |

---

## 5. Execution Model Routing Policy

| Workstream / Goal Class | Primary Authoring / Execution Model | Independent Review / Gate Model |
| --- | --- | --- |
| **Architecture, Cross-Cutting Contracts & Statecharts** | `ghc/gemini-4-carbon` or `ghc/gpt-6.2-sol:xhigh` | Adversarial cross-family review (`GPT-6.2-Astra` / `m365/claude-opus-5.5`) |
| **Solid 2.0 Frontend UI / UX / Design System / DX** (`frontend/`) | `m365/claude-opus-5.5` or `ghc/gemini-4-neon` | `ghc/gpt-6.2-sol:high` + production frame-work benchmark, `@solidjs/diagnostics` dev suite, Vitest Browser, Storybook a11y |
| **Elixir Control Plane, Go Daemon, Collector, Protocol & Migrations** (`control/`, `daemon/`, `contracts/`) | **DeepSeek V4.1 Flash** (`opencode-go/deepseek-v4.1-flash:high` / `:max` via `gdd-route-omp`) | `ghc/gpt-6.2-sol:high` or `m365/claude-opus-5.5` at authority, auth, fence, and recovery milestones |

Every GDD stage binds executable verification (`mix test`, `go test -race ./...`, `pnpm --filter @symmetry/frontend test:browser`, `oxlint`, `tsc --noEmit`) against an immutable Git commit OID in a clean checkout before advancing.

---

## 6. Clean-Break Maintenance Cutover Fence (v1 → v2)

Symmetry v2 executes as **one explicit pre-production maintenance cutover**, preventing split-brain v1 daemons, lost terminal outbox effects, or stale contributor instructions:

1. **Pre-Cutover Freeze & Drain**:
   - Disable new v1 goal/run admissions on Control; wait for active v1 runs and `ProviderAccess` intents to settle or quarantine unresolved terminal outbox items with an exported JSON audit snapshot.
   - Stop all v1 `symmetryd` daemons (`v1` tokens and `/api/v1/*` routes are rejected with `410 protocol_retired` on v2 Control).
2. **Fresh Identified Storage & Re-Enrollment**:
   - Start v2 Control against a fresh PostgreSQL 18 database initialized from the clean v2 baseline migrations (retaining the read-only v1 DB backup until post-cutover sign-off provides a clean rollback path before any irreversible cleanup).
   - Start v2 `symmetryd` using a new versioned local state path (`$XDG_STATE_HOME/symmetry/v2/state.db`) and complete zero-secret Entra Device Code enrollment (`Instance.Enroll`).
3. **Late-Terminal Settlement Parity**:
   - Preserve v1's bounded terminal settlement and restart-recovery discipline (`docs/protocol-v1.md:588-625`): non-terminal mutations on an expired lease fail closed (`409 lease_expired`), a **new** unsuperseded terminal transition `(run_id, generation, claim_id, transition_id)` is accepted only within **`lease_expires_at + 8 minutes`** (`409 terminal_grace_expired` thereafter, or `409 ownership_lost` if superseded), **exact stored `(run_id, transition_id)` + canonical JSON body** replay remains idempotent even after the 8-minute grace window (`409 idempotency_conflict` on body mismatch), and after a daemon restart `symmetryd` authenticates with its durable **`instance_token`** (never an ephemeral memory-only `run_token`) to replay persisted terminal/stop/effect receipts from SQLite. Elapsed grace **never** reauthorizes new work and **never** clears local process/worktree stop markers without actual `WaitStopped` proof.
4. **Repository Directive Cutover (Executed in Cutover Goal)**:
   - Update root `AGENTS.md` and `docs/goals/README.md` simultaneously with the code cutover to retire v1 protocol/binary-digest instructions and publish the v2 quality-gate entrypoint (`docs/design/quality.md` or inline normative section). Until that cutover Goal merges, root `AGENTS.md` remains binding on the v1 tree.
