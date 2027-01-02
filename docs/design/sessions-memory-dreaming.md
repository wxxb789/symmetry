# Centralized Session Archive, Recall MCP & Team Dreaming

Status: **normative v2 target specification**; companion to [README.md](README.md) and [architecture-and-auth.md](architecture-and-auth.md).
Synthesizes **AgentsView** (incremental local session discovery), **HuggingFace Funes** (hierarchical bounded recall with provenance), and **Claude Code Auto-Dream** (generalized to PG-claimed, project-scoped **Team Dreaming** proposals).

---

## 1. Team-Shared Archive Scope, Pre-Emission Scrubbing & Hard Payload Caps

Owner decision: **All authenticated team members share team projects with zero intra-team privacy walls**, while strictly isolating personal non-team directories, credentials, and unbounded payloads.

### 1.1 Discovery-Time Root Verification (Preventing Multi-Root / Moved-CWD Leakage)
- When `symmetryd` discovers an ad-hoc local session, it resolves the session's recorded initial working directory (`cwd`) at **discovery time** via `filepath.EvalSymlinks` + `git rev-parse --show-toplevel` + `git config --get remote.origin.url` (`GIT_OPTIONAL_LOCKS=0`), binding the session to a registered `repositories` row.
- **Ambiguous / Opaque Tool-Output Exclusion (`P1-9`)**: Sessions started in `$HOME`, `/`, multi-repo parent directories, or unregistered remotes are **excluded**. Within an allowed ad-hoc session, **session `cwd` alone never proves an arbitrary shell or MCP tool output came from inside the bound repo**:
  - Structured file-read/edit/search tools whose resolved target path lies strictly inside the bound `worktree_toplevel` (and does not match `.env*`, `*credentials*`, `*.pem`, `~/.ssh/*`, `~/.aws/*`, `~/.claude/*`, `~/.codex/*`) retain scrubbed bounded bodies.
  - **Opaque shell commands (`bash`, `sh`, `pwsh`) and external MCP tool calls** whose target paths/data sources cannot be statically verified inside `worktree_toplevel` have their raw stdout/stderr/result bodies **omitted by default** (`[OMITTED:UNVERIFIED_AD_HOC_TOOL_SCOPE]`, retaining only scrubbed tool name, exit code, and verified in-repo `files_touched`), whereas Symmetry-managed runs in dedicated task worktrees apply the standard pre-emission scrubber and byte caps.

### 1.2 Pre-Emission Scrubber, Limitations & Quarantine
1. **Scrub Before Every Projection (Fail-Closed on Overflow/Restart, `P0-3`)**: `daemon/internal/scrubber/` runs **before** bytes enter live WS `run:token_delta`/`run:tool_delta` frames, local SQLite outbox batches, switch fidelity excerpts, or `POST /api/v2/archive/ingest` (`architecture-and-auth.md` §4.3):
   - Structured JSON/tool fields are scrubbed as **complete parsed values**; oversized (`> 16 KB`) or unparseable fields are omitted (`[OMITTED:UNRESOLVED_OR_OVERSIZED_FIELD]`).
   - Streaming prose chunks buffer uncommitted candidate token/URI/PEM spans up to **`4 KB`** (never claiming a fixed `256 B` window catches arbitrarily long secrets); if an unresolved candidate overflows `4 KB` or `symmetryd` restarts/flushes mid-span, the span is **withheld (`[REDACTED:UNRESOLVED_STREAM_SPAN]`)** rather than emitted raw.
2. **Layered Detection & Explicit Detection Limits**: Combines exact active/recent `team_credential` value matching, structural key-name omission (`*secret*`, `*token*`, `*password*`, `Authorization`, `Cookie`, `x-api-key`), and high-precision token/key regexes (`sk-ant-`, `sk-proj-`, `gh[pousr]_`, `github_pat_`, `glpat-`, `xox[baprs]-`, `AKIA...`, Azure SAS `sig=`, JWTs, PEM private keys, URI userinfo). **Explicit limit**: heuristic scrubbing cannot detect arbitrary custom/unformatted secrets or natural-language credentials (`scrubbed_secret_count` is operational telemetry, never proof of zero false negatives).
3. **Local CLI Persistence Limitation & Full-Read-Path Quarantine**: Third-party CLIs write their own native session files on the host user's disk before `symmetryd` reads them. If a secret ever slips into Symmetry, `POST /api/v2/archive/quarantine` keys on exact immutable **`turn_id`** (`collected_turns.id`), explicit **`(session_id, incarnation_seq, turn_seq)`**, or **`all_incarnations: true` for `(session_id, turn_seq)`**: it sets `is_quarantined = true`, clears `content_text = ''`, `files_touched = '{}'`, `files_touched_text = ''`, `tool_name = NULL`, and `structured_payload = NULL` (so PostgreSQL **automatically regenerates `search_tsv` as empty** without ever `UPDATE`-ing the `GENERATED ALWAYS` column), excludes quarantined turns across **every** archive/MCP/Dreaming read path, emits content-free room tombstones + `redaction_applied` events, **invalidates and physically redacts ALL derived `memory_revisions` (`title`, `summary_line`, `body_markdown`) and `memory_citations.excerpt` that consumed the `turn_id`—even if uncited—via `memory_revision_inputs`** (`architecture-and-auth.md` §4.5), and triggers mandatory credential rotation.

### 1.3 Hard Decompressed, Per-Field & Retention Bounds (`P1-12`)
A `512 KB` gzipped request can otherwise decompress into tens of megabytes of JSONB/WAL bloat:
- **Ingest Request Caps (Enforced Before Decompression/Allocation)**: `io.LimitReader` / Bandit body reader caps compressed request size at **`512 KB`**, decompressed UTF-8 payload at **`<= 2 MB`**, max **`100` turns per batch**, `content_text <= 32 KB` per turn, `structured_payload <= 16 KB` per turn, `files_touched <= 128` paths (`path_search_text <= 4 KB`). Oversized tool outputs keep a scrubbed `4 KB` head/tail excerpt plus `{omitted_bytes, scrubbed_sha256, truncated: true}`.
- **Retention (Payload Expiry vs. Lineage Preservation)**: Raw turn payloads (`content_text`, `structured_payload`, `files_touched`, `files_touched_text`, `tool_name`) expire per configurable team policy (default `365 days`). Turns referenced by any `dream_attempt_inputs`, `memory_revision_inputs`, or `memory_citations` row (`ON DELETE RESTRICT`) undergo **payload expiry in place** (`content_text = ''`, `structured_payload = NULL`, `files_touched = '{}'`, `files_touched_text = ''`, `tool_name = NULL`, `payload_expired_at = now()`, clearing both the GIN path array and PostgreSQL's generated `search_tsv`) while keeping the tiny content-free identity row so quarantine lineage and citation integrity stay intact; unreferenced expired turns may be hard-deleted.

---

## 2. Incremental Collector & Immutable Turn Identity (`daemon/internal/collector/`)

### 2.1 Watcher + Authoritative Rescan
`fsnotify` is **non-recursive** and misses directory moves/atomic renames on several filesystems; `symmetryd` therefore treats a bounded **30-second directory/stat rescan** as authoritative, using per-directory `fsnotify` watches purely as low-latency hints, backed by one single-writer SQLite WAL database (`checkpoint(TRUNCATE)` on idle/shutdown + graceful disk-full backoff).

### 2.2 Source Incarnations, Immutable Turn Revisions & Ancestry (`P1-10`)
Native CLI logs are **not** strictly append-only: JSONL files can have an unterminated trailing line mid-write, get compacted/truncated/rewritten at the same path, or branch/fork, and OpenCode updates SQLite rows in place. Furthermore, one native session can span multiple resumed Symmetry `runs`, and a `ccc`-seeded target session copies Agent A's history into Agent B's file.

1. **Complete-Record Cursor & Atomic Local Batch**:
   - JSONL parsers advance `committed_byte_offset` **only** past newline-terminated valid records (holding partial trailing bytes for the next read).
   - If file size shrinks below `committed_byte_offset` or the header/prefix digest changes (rotation/compaction/truncation), the collector opens a new **`session_incarnation`** (`incarnation_seq += 1`) rather than overwriting prior archived turns in place.
   - OpenCode SQLite (`?mode=ro`) scans `(updated_at, row_id, content_sha256)` with a bounded overlap window so in-place row updates and timestamp ties emit a new immutable turn revision rather than being skipped or silently mutating cited text.
   - Parsed cursor advancement and the scrubbed outbound batch commit in **one local SQLite transaction**; Control ACKs durable `batch_id`, and lost ACKs replay idempotently.
2. **Immutable Turn Identity (Never Destructive Upsert)**:
   - Every turn has an immutable UUID **`turn_id`** (`collected_turns.id`) **and** immutable composite key **`(session_id, incarnation_seq, turn_seq)`** plus `native_entry_id` and `content_sha256`.
   - Re-submitting the **same** `(session_id, incarnation_seq, turn_seq)` with identical `content_sha256` returns the existing `turn_id` idempotently (`200 OK`); if `content_sha256` differs (CLI rewrote/forked history), Control opens a bumped `incarnation_seq` with fresh `turn_id`s so durable references (`room_events`, `memory_citations`, `symmetry_get_turn`) **never** resolve to rewritten text.
3. **Run Segments & Imported Switch Ancestry (Zero Double-Counting)**:
   - Instead of a single `collected_sessions.run_id`, `run_session_segments(run_id, session_id, incarnation_seq, from_turn_seq, to_turn_seq)` links multiple resumed Symmetry runs to exact turn slices of one native session.
   - When `ccc continue` seeds Target Session `B` from Source Session `A` at **`(seeded_from_session_id = A, seeded_from_incarnation_seq = I, seeded_up_to_turn_seq = K)`**, `collected_sessions` records all three ancestry fields and flags imported prefix turns `is_imported_seed = true` so token/cost rollups and Team Dreaming **never double-count** seeded turns as independent evidence.
4. **Instance-Authenticated Ingest & Explicit Service Attribution**: Every enrolled instance (`member` or `automation`) has `instances.owner_user_id NOT NULL` (`architecture-and-auth.md` §2, §3.3). `POST /api/v2/archive/ingest` authenticates via `instance_token` and derives `(instance_id, user_id = instances.owner_user_id, origin_kind = 'human' | 'automation')` server-side—never trusting client-supplied user IDs, never inventing fake human rows, and not requiring an active 6-tuple run lease when uploading offline member sessions.

---

## 3. PostgreSQL 18 Archive Schema (`IMMUTABLE` FTS) & Search Seams

### 3.1 PostgreSQL 18 Baseline DDL (Resolves `P1-11` `array_to_string` Volatility)
PostgreSQL 18 marks `array_to_string(anyarray, text)` as `STABLE` (`provolatile = 's'`), which fails `GENERATED ALWAYS AS (...) STORED` (`IMMUTABLE` required). In v2, the ingest pipeline normalizes `files_touched` into a bounded scalar column `files_touched_text text NOT NULL DEFAULT ''` (`<= 4 KB`, `/` and `.` split alongside full tokens) and keeps `GENERATED ALWAYS AS` strictly over `IMMUTABLE` built-in scalar expressions (`to_tsvector(regconfig, text)`, `setweight`, `coalesce`, `left`):

```sql
CREATE TABLE collected_sessions (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  instance_id uuid NOT NULL REFERENCES instances(id),
  user_id uuid NOT NULL REFERENCES users(id),
  origin_kind text NOT NULL CHECK (origin_kind IN ('human', 'automation')),
  project_id uuid NOT NULL REFERENCES projects(id),
  repository_id uuid REFERENCES repositories(id),
  task_id uuid REFERENCES tasks(id),
  harness_kind text NOT NULL,
  harness_version text,
  native_session_id text NOT NULL,
  current_incarnation_seq integer NOT NULL DEFAULT 1,
  seeded_from_session_id uuid REFERENCES collected_sessions(id),
  seeded_from_incarnation_seq integer,
  seeded_up_to_turn_seq integer,
  origin text NOT NULL CHECK (origin IN ('symmetry_run', 'local_adhoc')),
  git_branch text,
  head_oid text,
  title text,
  summary_sketch jsonb,
  turn_count integer NOT NULL DEFAULT 0,
  max_committed_turn_seq integer NOT NULL DEFAULT 0,
  total_input_tokens bigint NOT NULL DEFAULT 0,
  total_output_tokens bigint NOT NULL DEFAULT 0,
  cost_microusd bigint NOT NULL DEFAULT 0,
  is_quarantined boolean NOT NULL DEFAULT false,
  outcome text CHECK (outcome IN ('active', 'succeeded', 'failed', 'aborted', 'unknown')),
  started_at timestamptz NOT NULL,
  last_activity_at timestamptz NOT NULL,
  UNIQUE (instance_id, harness_kind, native_session_id)
);

CREATE TABLE collected_turns (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  session_id uuid NOT NULL REFERENCES collected_sessions(id) ON DELETE CASCADE,
  incarnation_seq integer NOT NULL DEFAULT 1,
  turn_seq integer NOT NULL,
  native_entry_id text,
  parent_entry_id text,
  is_imported_seed boolean NOT NULL DEFAULT false,
  is_quarantined boolean NOT NULL DEFAULT false,
  payload_expired_at timestamptz,              -- Non-null when payload expired in place while preserving lineage
  dream_committed_at timestamptz,              -- Exact per-turn Dream marker; never skips late-committed lower turns!
  role text NOT NULL CHECK (role IN ('user', 'assistant', 'tool_call', 'tool_result', 'compaction')),
  model text,
  tool_name text,
  files_touched text[] NOT NULL DEFAULT '{}',
  files_touched_text text NOT NULL DEFAULT '', -- Scalar computed at ingest (<= 4 KB)
  content_text text NOT NULL,                  -- Scrubbed & capped <= 32 KB
  content_sha256 bytea NOT NULL,
  structured_payload jsonb,                    -- Capped <= 16 KB
  occurred_at timestamptz NOT NULL,
  ingested_at timestamptz NOT NULL DEFAULT now(),
  search_tsv tsvector GENERATED ALWAYS AS (
    setweight(to_tsvector('simple'::regconfig, left(files_touched_text, 4096)), 'A') ||
    setweight(to_tsvector('english'::regconfig, coalesce(left(tool_name, 256), '')), 'B') ||
    setweight(to_tsvector('english'::regconfig, left(content_text, 32768)), 'C')
  ) STORED,
  UNIQUE (session_id, incarnation_seq, turn_seq)
);

CREATE INDEX collected_turns_search_tsv_gin ON collected_turns USING GIN (search_tsv) WHERE NOT is_quarantined AND NOT is_imported_seed;
CREATE INDEX collected_turns_files_gin ON collected_turns USING GIN (files_touched) WHERE NOT is_quarantined;
```

*(CI Gate: Actual PG 18 `mix ecto.migrate` + insert + prose/path query test is required in the Archive Goal.)*

### 3.2 Phase 1 Native FTS Contract & Reserved Seams
Isolate search behind `SymmetryControl.Archive.SearchBackend`:
- **Phase 1 (Required for v2.0 — `PostgresFtsBackend`)**: `websearch_to_tsquery('english'::regconfig, q) || websearch_to_tsquery('simple'::regconfig, q)` ranked by `ts_rank_cd`, scoped with `SET LOCAL statement_timeout = '1500ms'`, **always filtering `NOT is_quarantined AND NOT is_imported_seed`**. Snippets return **structured match-offset spans over plain text** (never raw unsanitized `ts_headline` HTML injected into `innerHTML`).
- **Reserved Seams (Zero Phase 1 Infrastructure)**: Optional future `pg_trgm` (`gin_trgm_ops`) and side-table `archive_chunk_embeddings(..., embedding halfvec(1536))` (`HybridRrfBackend`) require zero MCP/UI signature changes.

---

## 4. Funes-Style Bounded Recall MCP Surface (`/mcp/symmetry`)

Authenticated by `run_token` (managed runs) or short-lived `recall_mcp_token` (`symmetry mcp-proxy` for member local CLIs; **excluded** on isolated external PR review runners per `P0-2`). **Every tool below unconditionally excludes `is_quarantined = true` turns/events** and enforces a **hard UTF-8 byte ceiling** (paired with an approximate `ceil(bytes / 3.2)` soft token estimate; `SET LOCAL statement_timeout = '1500ms'`):

| MCP Tool | Arguments | Bounded Return Contract |
| --- | --- | --- |
| `symmetry_recall` | `query`, `project?`, `repo?`, `file_path?`, `author?`, `harness?`, `since?`, `include_memory?: true`, `cursor?`, `limit?: 10` (max `20`) | Non-quarantined Memory notes + Turn FTS hits (each hit returning `turn_id` + `(session_id, incarnation_seq, turn_seq)`); max `240`-char plain-text snippet per hit; **hard response cap `<= 3,072 B` (`~960` est. tokens)**, with `next_cursor`. |
| `symmetry_sketch` | `session_id`, `incarnation_seq` (optional only for live browsing; defaults to `current_incarnation_seq`) | Session metadata, `incarnation_seq`, outcome, touched files (`<= 30`), and paginated 1-line outline of non-quarantined turns; **hard cap `<= 2,048 B`**. |
| `symmetry_scan` | `session_id`, `incarnation_seq`, `keyword_or_re2`, `role_filter?`, `from_seq?`, `to_seq?`, `limit?: 20` | Bounded RE2/substring scan (`<= 500` non-quarantined turns per call, linear-time regex only) returning `(turn_id, incarnation_seq, turn_seq)` + `160`-char plain preview; **hard cap `<= 3,072 B`**. |
| `symmetry_get_turn` | **`turn_id`** OR explicit **`(session_id, incarnation_seq, turn_seq | seq_range)`** (max `5` turns), `max_bytes?: 8192` | Scrubbed non-quarantined turn(s) (`404 turn_quarantined` if quarantined) truncated to `max_bytes` (**hard ceiling `<= 16,384 B`**) with `{turn_id, session_id, incarnation_seq, turn_seq, truncated, total_bytes}` + `/portal/archive/:session_id?incarnation=:incarnation#turn-:seq`. |
| `symmetry_get_room_turns` | `workroom_id`, `from_seq`, `to_seq` (max `20` events, **`<= 12,288 B`**) | Durable non-quarantined `room_events` slice (carrying `archive_turn_id` + `(archive_session_id, archive_incarnation_seq, archive_turn_seq)` where linked). |

---

> **Memory layers and delivery** ([ADR-0008](../adr/0008-project-context-and-memory.md)): memory notes are scoped to the team or to a project, in PostgreSQL. A project note overrides a team note with the same slug. Appending needs no approval: a note from a person or from an agent (`symmetry_remember`) is active at once and attributed. Team Dreaming's Consolidate and Prune stage is the scheduled memory maintainer that keeps notes tidy through new, revertible revisions, skipping pinned notes and skipping the model when nothing changed. Control renders a `MEMORY.md` index per project, which each new native agent session receives at start.

## 5. Team Dreaming: PG-Claimed Batch Consolidation & Attributed Proposals

### 5.1 Append-Only Archive, Exact Input Dependency Tracking & Quarantine-Safe Memory Schema (`P0-2`, `P1-3`)
Dreaming **never** mutates `collected_sessions` or `collected_turns`, and **never** writes directly into CLI `AGENTS.md` / `CLAUDE.md` standing rules. All Dream outputs are **attributed, project-scoped memory notes/proposals**:

```sql
CREATE TABLE dream_batch_claims (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  claim_owner text NOT NULL,            -- Current worker identity (e.g., node + Oban job attempt)
  claim_attempt_id uuid NOT NULL DEFAULT uuidv7(), -- Rotated on every lease takeover!
  lease_expires_at timestamptz NOT NULL,
  retry_count integer NOT NULL DEFAULT 0 CHECK (retry_count <= 2),
  state text NOT NULL CHECK (state IN ('claimed', 'succeeded', 'failed', 'abandoned'))
);
-- Enforces at most ONE active Dream batch claim per project in PostgreSQL!
CREATE UNIQUE INDEX dream_batch_one_active_per_project
  ON dream_batch_claims (project_id) WHERE state = 'claimed';

CREATE TABLE dream_claim_attempts (
  claim_attempt_id uuid PRIMARY KEY,
  dream_batch_id uuid NOT NULL REFERENCES dream_batch_claims(id) ON DELETE CASCADE,
  claim_owner text NOT NULL,
  reserved_budget_microusd bigint NOT NULL, -- Per-attempt spend reservation before model dispatch!
  actual_spend_microusd bigint NOT NULL DEFAULT 0,
  input_bytes integer NOT NULL DEFAULT 0,
  started_at timestamptz NOT NULL DEFAULT now(),
  finished_at timestamptz
);

-- Immutable exact model-input turn_ids frozen per attempt BEFORE invoking the model
-- (never rewritten on lease takeover, and never using a session max_turn_seq watermark!)
CREATE TABLE dream_attempt_inputs (
  claim_attempt_id uuid NOT NULL REFERENCES dream_claim_attempts(claim_attempt_id) ON DELETE CASCADE,
  turn_id uuid NOT NULL REFERENCES collected_turns(id) ON DELETE RESTRICT,
  session_id uuid NOT NULL REFERENCES collected_sessions(id) ON DELETE CASCADE,
  input_kind text NOT NULL CHECK (input_kind IN ('gathered', 'orient_transitive')),
  PRIMARY KEY (claim_attempt_id, turn_id)
);

CREATE TABLE memory_notes (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  slug text NOT NULL,
  category text NOT NULL CHECK (category IN (
    'architecture_decision', 'repo_gotcha', 'verification_recipe', 'team_workflow', 'domain_glossary'
  )),
  state text NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'proposed_conflict', 'superseded', 'archived')),
  current_revision_id uuid,             -- Points to active memory_revisions.id (title/summary live on revision!)
  superseded_by_note_id uuid REFERENCES memory_notes(id),
  pinned_by_user_id uuid REFERENCES users(id),
  lock_version bigint NOT NULL DEFAULT 1,
  inserted_at timestamptz NOT NULL,
  updated_at timestamptz NOT NULL,
  UNIQUE (project_id, slug)
);

CREATE TABLE memory_revisions (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  note_id uuid NOT NULL REFERENCES memory_notes(id) ON DELETE CASCADE,
  project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  revision integer NOT NULL,
  title text NOT NULL CHECK (char_length(title) <= 120),
  summary_line text NOT NULL CHECK (char_length(summary_line) <= 200),
  body_markdown text NOT NULL CHECK (octet_length(body_markdown) <= 8192),
  authored_by_kind text NOT NULL CHECK (authored_by_kind IN ('dream_worker', 'human')),
  authored_by_user_id uuid REFERENCES users(id),
  human_verified boolean NOT NULL DEFAULT false, -- Versioned per revision, never carried blindly across edits!
  is_quarantined boolean NOT NULL DEFAULT false, -- Redacted & excluded if ANY input or cited turn is quarantined!
  dream_batch_id uuid REFERENCES dream_batch_claims(id),
  claim_attempt_id uuid REFERENCES dream_claim_attempts(claim_attempt_id),
  inserted_at timestamptz NOT NULL,
  UNIQUE (note_id, revision)
);

-- Exact model-input turn dependencies for every published revision (enables full redaction even when uncited!)
CREATE TABLE memory_revision_inputs (
  revision_id uuid NOT NULL REFERENCES memory_revisions(id) ON DELETE CASCADE,
  turn_id uuid NOT NULL REFERENCES collected_turns(id) ON DELETE RESTRICT,
  PRIMARY KEY (revision_id, turn_id)
);
CREATE INDEX memory_revision_inputs_turn_idx ON memory_revision_inputs (turn_id);

CREATE TABLE memory_citations (
  revision_id uuid NOT NULL REFERENCES memory_revisions(id) ON DELETE CASCADE,
  turn_id uuid NOT NULL REFERENCES collected_turns(id) ON DELETE RESTRICT,
  session_id uuid NOT NULL,             -- Derived strictly from collected_turns(id = turn_id) at insert!
  incarnation_seq integer NOT NULL,
  turn_seq integer NOT NULL,
  is_quarantined boolean NOT NULL DEFAULT false,
  excerpt text NOT NULL CHECK (char_length(excerpt) <= 400),
  PRIMARY KEY (revision_id, turn_id),
  FOREIGN KEY (session_id, incarnation_seq, turn_seq)
    REFERENCES collected_turns(session_id, incarnation_seq, turn_seq) ON DELETE RESTRICT
);
```

### 5.2 Frozen Exact Input `turn_id`s, Per-Attempt Spend Reservation & Serialized Quarantine Recheck (`P0-2`, `P1-3`)
Dreaming **never** uses session-wide `max_turn_seq` watermarks (which would skip late-committed lower turns if turn 2 commits after turn 3 is dreamed) and **never** rewrites an earlier attempt's input membership or spend reservation on lease takeover:
1. **Short Claim & Freeze Transaction (`< 10 ms`, Before Model Dispatch, Zero DB Lock Held During LLM Call)**:
   - If an existing `state = 'claimed'` row for `project_id` has `lease_expires_at < now()`, takeover atomically increments `retry_count` (marking `'failed'` if `retry_count > 2`), **mints a fresh `claim_attempt_id = uuidv7()`**, updates `claim_owner`, and **checks remaining daily project Dream spend (deducting active/prior `dream_claim_attempts` reservations/actuals) to insert a brand-new `dream_claim_attempts` row with its own `reserved_budget_microusd`** plus its own frozen `dream_attempt_inputs` rows (**never** mutating or reusing a prior `claim_attempt_id`'s rows or budget reservation).
   - Selects exact eligible uncommitted turns (`collected_turns.dream_committed_at IS NULL AND NOT collected_turns.is_quarantined AND NOT is_imported_seed`, belonging to `<= 40` non-quarantined terminal/completed `collected_sessions` in `project_id`, excluding untrusted external-fork PR text, capped at `<= 192 KB` UTF-8 / `~60,000` est. input tokens and `<= 8,000` output tokens) once `>= 8` eligible sessions have uncommitted turns and daily spend allows.
   - **Transitive `Orient` Lineage Capture**: Snapshots the project's active non-quarantined `memory_revisions` to be read by `Orient`, inserting BOTH the gathered new turns (`input_kind = 'gathered'`) AND the transitive union of `memory_revision_inputs.turn_id` from those `Orient` revisions (`input_kind = 'orient_transitive'`, using `ON CONFLICT DO NOTHING` so `'gathered'` takes precedence) into **`dream_attempt_inputs`** alongside the per-attempt `dream_claim_attempts` reservation **before** invoking the model. Late-arriving turns outside `dream_attempt_inputs` stay `dream_committed_at IS NULL` for the next Dream attempt.
2. **Stateless `Orient → Gather → Consolidate` Outside DB Transaction**:
   - **`Orient`**: Reads strictly the snapshot of non-quarantined `memory_revisions` whose transitive input `turn_id`s were frozen in `dream_attempt_inputs`.
   - **`Gather`**: Loads new `collected_turns` strictly by `JOIN dream_attempt_inputs USING (turn_id)` (`input_kind = 'gathered' AND NOT is_quarantined`). If any frozen input turn (gathered or `orient_transitive`) was quarantined before model call, aborts/re-claims before dispatch.
   - **`Consolidate`**: Calls the configured model via `Req` (`redirect: false`, hard byte/token/cost cap), recording `actual_spend_microusd` on `dream_claim_attempts(claim_attempt_id)` regardless of whether commit later succeeds or loses a lease race.
3. **Fenced `(claim_owner, claim_attempt_id)` CAS, Full Input Quarantine Serialization & `>= 1` Validated Citation**:
   - Inside one PostgreSQL transaction, the worker executes `UPDATE dream_batch_claims SET state = 'succeeded' WHERE id = $1 AND state = 'claimed' AND claim_owner = $2 AND claim_attempt_id = $3` (`SELECT ... FOR UPDATE`). **If 0 rows match (lease was taken over by a newer attempt), the transaction rolls back immediately without writing revisions or marking turns committed.**
   - **Conflicting `FOR SHARE` Quarantine Serialization Over ALL Consumed Input `turn_id`s (Gathered + Transitive `Orient`)**: Locks all `collected_turns` rows in `dream_attempt_inputs(claim_attempt_id)` and their parent `collected_sessions` in deterministic ascending UUID order using **`SELECT ... FOR SHARE`** (NOT `FOR KEY SHARE`, because PostgreSQL 18 Table 13.3 `FOR KEY SHARE` does not conflict with non-key `UPDATE`, whereas `FOR SHARE` strictly conflicts with quarantine's `UPDATE` / `FOR UPDATE`), and verifies that **ZERO consumed input `turn_id`s (gathered or `orient_transitive`, and zero parent sessions) have `is_quarantined = true`**. If **any** dependency was quarantined since claim/Orient/Gather—even uncited—the batch commit **rejects the contaminated model output completely**.
   - **Requires `>= 1` Validated Citation & Authoritative Provenance Derivation**: Every `authored_by_kind = 'dream_worker'` `memory_revisions` row **MUST have at least one (`>= 1`) validated `memory_citations` row** (zero-citation proposals are rejected). Every cited `turn_id` must exist in `dream_attempt_inputs(claim_attempt_id)`, belong to `project_id`, be non-expired and non-quarantined, and contain the verbatim `excerpt` substring, and `(session_id, incarnation_seq, turn_seq)` on `memory_citations` is **derived strictly from that validated `collected_turns(id = turn_id)` row** (never trusting LLM-supplied composite coordinates).
   - Copies ALL `dream_attempt_inputs(claim_attempt_id)` rows (both `gathered` and `orient_transitive`) into **`memory_revision_inputs(revision_id, turn_id)`** for every committed Dream revision so subsequent quarantine of **any** direct or transitive input `turn_id` invalidates and physically redacts `title`, `summary_line`, `body_markdown`, and `memory_citations.excerpt` (`architecture-and-auth.md` §4.5).
   - Checks `memory_notes.lock_version` and `pinned_by_user_id`: concurrent human edits, pins, contradictions, or branch-only paths route to `state = 'proposed_conflict'`—never silently overwriting human-verified notes.
   - Atomically sets `collected_turns.dream_committed_at = now()` **only** on the exact `input_kind = 'gathered'` `turn_id`s in `dream_attempt_inputs(claim_attempt_id)`.
