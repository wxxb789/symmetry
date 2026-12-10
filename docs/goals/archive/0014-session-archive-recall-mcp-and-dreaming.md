# Goal 0014 — Centralized Session Archive, Funes Recall MCP, Quarantine & Team Dreaming Memory

Status: **archived 2026-12-10** — implemented, gated, and merged with the Goal 0014 pull request;
independent review returned `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 1 P3).

## Context & Purpose

A central promise of Symmetry v2 is turning every team member's AI-assisted coding sessions (both Symmetry-dispatched runs and ad-hoc local CLI sessions) into a single, searchable, self-improving team memory without premature vector/embedding over-engineering.

Governed by [`sessions-memory-dreaming.md`](../../design/sessions-memory-dreaming.md) and [`architecture-and-auth.md`](../../design/architecture-and-auth.md) §4.5.

**Prerequisite:** Goal 0012 (`0012-daemon-harness-worktree-sync-and-scrubber.md`) accepted (can run in parallel with Goal 0013 once Goal 0012 lands; integrates cleanly with `room_events` from Goal 0013 when present).

## Scope & Material Constraints

1. **Incremental Go Daemon Session Collector** (`daemon/internal/collector/`):
   - Discover and incrementally ingest both Symmetry runs and ad-hoc local sessions on team repos (`claude`, `codex`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`), using `fsnotify` hints + authoritative 30-second directory/stat rescan backed by SQLite WAL cursors.
   - Preserve immutable source-incarnation turn identity (`turn_id` UUID + `(session_id, incarnation_seq, turn_seq)`, native entry ID/parent, `content_sha256`, handling JSONL truncation/compaction/rewrites and mutable OpenCode SQLite rows without overwriting historical records, and marking imported `ccc` seeds `is_imported_seed = true` so switches never double-count usage or Dream evidence).
   - Apply the pre-emission scrubber (Goal 0012), omit opaque ad-hoc shell/MCP tool bodies whose repo scope cannot be verified inside `worktree_toplevel`, and enforce pre-decompression/per-field caps (`512 KB` gzip, `<= 2 MB` decompressed, `<= 100` turns/batch, `<= 32 KB` `content_text`, `<= 16 KB` `structured_payload`, `<= 4 KB` `files_touched_text`).
2. **PostgreSQL 18 Native FTS Search, Reserved Extension Seams & Retention** ([`sessions-memory-dreaming.md`](../../design/sessions-memory-dreaming.md) §§1.3, 3):
   - Implement archive search over PG 18 `IMMUTABLE` generated `search_tsv` + `GIN(files_touched)` + structured filters (project, member, harness, branch, outcome, date), returning **plain-text excerpts + `[start, end]` match offset spans** (NEVER raw `ts_headline` HTML).
   - Keep a clean `SearchBackend` behavior/seam so future `pg_trgm` or `pgvector` can plug in later without building embeddings or n-gram pipelines now.
   - Implement retention job: turns referenced by `dream_attempt_inputs`, `memory_revision_inputs`, or `memory_citations` undergo **in-place payload expiry** (`content_text = ''`, `structured_payload = NULL`, `files_touched = '{}'`, `files_touched_text = ''`, `tool_name = NULL`, `payload_expired_at = now()`) preserving lineage rows; unreferenced expired turns may hard-delete.
3. **Funes-Style Agent Recall MCP Server** (`/mcp/symmetry` + local `symmetry mcp-proxy`):
   - Expose bounded, token-capped, provenance-linked tools: `symmetry_recall`, `symmetry_get_turn` (accepting immutable `turn_id` or explicit `(session_id, incarnation_seq, turn_seq)`), `symmetry_get_room_turns` (for `workroom_id + seq` range), `symmetry_sketch`, and `symmetry_scan`.
   - Authenticate via scoped `recall_mcp_token` (enforcing user/instance revocation at use time) and hard-exclude quarantined turns across every tool.
4. **Team Dreaming Memory (`Orient → Gather → Consolidate → Prune`) & Quarantine Serialization** ([`sessions-memory-dreaming.md`](../../design/sessions-memory-dreaming.md) §5, [`architecture-and-auth.md`](../../design/architecture-and-auth.md) §4.5):
   - Implement Oban-scheduled per-project Dreaming worker using PostgreSQL `dream_batch_claims` + per-attempt `dream_claim_attempts` (spend reservation, `claim_attempt_id`) + frozen `dream_attempt_inputs` (`input_kind IN ('gathered', 'orient_transitive')` capturing both newly gathered turns AND transitive source `turn_id`s of snapshotted `Orient` revisions) before calling the model outside any DB lock.
   - On commit: CAS `(claim_owner, claim_attempt_id)`, take conflicting **`SELECT ... FOR SHARE`** locks (PG18 Table 13.3) on all `dream_attempt_inputs` turns and parent sessions in ascending UUID order, abort if ANY direct or transitive input was quarantined, require **`>= 1` validated citation** per Dream revision (deriving composite coordinates strictly from `collected_turns(id = turn_id)`), copy all attempt inputs into `memory_revision_inputs`, route human-edit/pin conflicts to `proposed_conflict`, and mark `dream_committed_at` ONLY on `input_kind = 'gathered'` turns.
   - Implement `POST /api/v2/archive/quarantine`: takes conflicting **`SELECT ... FOR UPDATE`** locks in ascending UUID order, clears `content_text`, `structured_payload`, `files_touched`, `files_touched_text`, and `tool_name`, emits `quarantined_tombstone` + `redaction_applied` room events when linked, physically redacts `title`, `summary_line`, `body_markdown`, and `memory_citations.excerpt` across ALL `memory_revision_inputs`-derived revisions (cited or uncited), and flags matched `team_credentials` for rotation.

### Out of Scope
- Do not implement vector embeddings, `pg_trgm` fuzzy search, or frontend UI screens in this goal.

## Done when

1. **Incremental Collection & Incarnation Safety**: Go + Elixir integration tests verify ingesting sample multi-harness transcripts (including truncated/compacted JSONL rewrite creating `incarnation_seq = 2`, mutable SQLite update, oversized `> 32 KB` tool output truncation, `> 2 MB` zip-bomb rejection, and opaque ad-hoc shell output omission) with zero overwrite of earlier immutable turns and accurate `origin_kind` attribution.
2. **PG 18 FTS & Recall MCP Contract**: Tests verify `symmetry_recall`, `symmetry_get_turn`, `symmetry_get_room_turns`, `symmetry_sketch`, and `symmetry_scan` return exact provenance and plain-text offset spans (zero HTML tags), respect response byte/token caps, and immediately reject revoked `recall_mcp_token`s.
3. **Dreaming Concurrency, Quarantine Race & Transitive Redaction Gate**:
   - Deterministic concurrency tests against live PostgreSQL 18 prove:
     - Simultaneous `POST /api/v2/archive/quarantine` (`FOR UPDATE`) and Dream commit (`FOR SHARE`) serialize cleanly so a quarantined turn (direct gathered OR transitive `Orient` ancestor, cited OR uncited) can NEVER be published into a new `memory_revisions` row.
     - Post-commit quarantine physically redacts `title`, `summary_line`, `body_markdown`, and `memory_citations.excerpt` across direct and transitive dependent revisions and clears `search_tsv` + `files_touched` GIN entries.
     - Lease takeover mints a new `claim_attempt_id` + spend reservation without mutating the prior attempt, and stale-owner CAS commit rolls back cleanly.
     - Zero-citation model proposals are rejected; late-committed lower `turn_seq` turns remain eligible for the next Dream run.
4. **Retention vs. Lineage Gate**: Retention test proves referenced expired turns clear `content_text`, `structured_payload`, `files_touched`, `files_touched_text`, and `tool_name` (`payload_expired_at != NULL`, empty `search_tsv`) while keeping `ON DELETE RESTRICT` lineage intact, whereas unreferenced expired turns delete cleanly.
5. **Full Green Suite**: `mix test` and `go test -race ./...` pass with zero errors.

**Stop-and-report conditions:** Stop at start if PostgreSQL 18 or Goal 0012 is missing. Exercise the Dreaming model call against a deterministic stub/fixture in CI tests (no live billable LLM spend required unless owner explicitly supplies credentials).
