# Goal 0016 — Symmetry v2 Complete Product Surfaces (Workroom, Board, Sessions/Dreaming & Fleet Console)

Status: archived (2026-12-10; independent review VERDICT: APPROVED by GPT-6.2-Sol Round 8, 0 P0 / 0 P1 / 0 P2 / 0 P3)

## Context & Purpose

Building on the verified Solid 2.0 foundation, design tokens, virtualizer, and Channel reducer (Goal 0015), plus the backend Workroom (Goal 0013) and Session Archive / Dreaming (Goal 0014) APIs, this goal delivers the complete, end-to-end daily-driver web experience for teams using Symmetry v2—fusing **Todos's calm workspace clarity** with **Multica's operational depth** and **AgentsView's instant session browsing**.

**Model Routing Directive (Owner-Locked):** Assign this frontend UI/UX/DX goal to **`m365/claude-opus-5.5`** or **`ghc/gemini-4-neon`**.

Governed by [`frontend-solid2-ui-dx.md`](../../design/frontend-solid2-ui-dx.md) (including §3.1 Interaction Craft & AI-HCI Contract), [`visual-system-stitch.md`](../../design/visual-system-stitch.md) (Obsidian Liquid Glass Dark & Warm Alabaster Silk Glass Light blueprints), [`collaboration-and-context.md`](../../design/collaboration-and-context.md), and [`sessions-memory-dreaming.md`](../../design/sessions-memory-dreaming.md).

**Prerequisite:** Goals 0013, 0014, and 0015 accepted.

## Intended Advance

1. **Task Workroom & Pinned Context Inspector**:
   - Full interactive human + multi-agent thread with `Focused / Trace / Skim` reading lenses, collapsible tool calls, queued steer input buffering while an agent turn is active, optimistic message/driver mutations (`< 16 ms` perceived feedback), and floating `"Jump to latest"` scroll anchor.
   - Pinned Right Context Inspector (**Plan**, **Diff** with virtualized hunks and frozen GDD commit OID badge, **Participants & Lock** showing Host Instance / Physical Worktree Lock / Driver / **Take Driver** / concurrent `:readonly` runs, and **Memory / Citations**).
   - First-class **In-Place Human Relay** (`Hand off / Invite @teammate` + optional consented "Pull to my instance" preview bound to staged `candidate_oid`) and **Mid-Task Same-Worktree Agent Switch** dialog displaying the four-state **Fidelity Receipt** (`converted / installed / loaded / resumed` + itemized losses).
   - Clear **Execution Mode & Adjustable Autonomy** controls (`Co-working` / `GDD Auto` / `PR Review Auto`) with an unmistakable **`Pause & Take Over`** bar.
2. **Inbox & Shared Team Task Board**:
   - Attention-first Inbox (pending approvals, `steer_unknown`, `held_for_human`, `waiting_for_human_runner`, incoming relays, Dreaming `proposed_conflict` items).
   - Compact List & Board projections over team Projects and Tasks with URL-backed filters and `Cmd+K` instant navigation.
3. **Session Explorer & Team Dreaming Memory**:
   - AgentsView-style virtualized Session Explorer over the central PostgreSQL archive: instant FTS search with safe offset-span match highlighting, filters (project, member, harness, branch, outcome), `Focused / Trace / Skim` transcript viewer, and operator `Quarantine` action.
   - Team Dreaming Memory browser showing attributed project memory notes, version history, clickable source-session citations (jumping directly to the exact archived turn), human pin/edit/supersede controls, and conflict resolution for `proposed_conflict` proposals.
4. **Instances & Unified Harness Fleet Console**:
   - Live Phoenix Presence view of connected team & automation instances, honest per-CLI Capability Matrices, Harness Bundle revision history, per-instance sync/drift provenance diagnostics, executable Skill/MCP approval queue, and mixed-config merge diff viewer.

## Decisions Resolved Before Activation

- **Mode 2/3 Progressive Enablement**: Goal 0016 ships before Goal 0017. The Workroom Execution Mode switcher (`Co-working` / `GDD Auto` / `PR Review Auto`) and `Pause & Take Over` controls bind directly to Control's live `driver` / `pause_takeover` / `gdd_stage` contracts while progressively surfacing Mode 2/3 status and disabling unmounted Goal 0017 automation dispatch triggers cleanly with explicit status labels.
- **Read-Only Portal Projections**: All four product surfaces bind to real `control/` `/portal/api/*` and `/api/v2/*` JSON endpoints and Phoenix Channels (`workroom:<id>`, `fleet:presence` / presence-backed instances) with strict `scanWireJson` + `valibot` decoding—zero production mock fallbacks.
- **Visual & File-Size Baseline**: All surfaces reuse Goal 0015's Obsidian Liquid Glass Dark & Warm Alabaster Silk Glass Light tokens (`tokens.css` / Tailwind 4), `@ui-sdk/solid` wrappers under `src/primitives/`, `backdrop-filter` restricted to fixed chrome containers, and every maintained source file strictly `<= 1,000 LOC`.

## Done when

1. **Task Workroom & Pinned Context Inspector**:
   - Interactive human + multi-agent Workroom supports `Focused / Trace / Skim` reading lenses, collapsible tool calls, queued steer input buffering while an agent turn is active, `< 16 ms` optimistic message/driver pending feedback (never granting authority before server CAS receipt), and floating `"Jump to latest"` scroll anchor.
   - Pinned Right Context Inspector renders live **Plan**, **Diff** (virtualized hunks + frozen GDD commit OID badge), **Participants & Lock** (Host Instance / Physical Worktree Lock / Driver / CAS **Take Driver** / concurrent `:readonly` runs), and **Memory / Citations** tabs.
   - **In-Place Human Relay** dialog (`Hand off / Invite @teammate` + optional consented "Pull to my instance" preview bound to staged `candidate_oid` and `file_manifest_sha256`) and **Mid-Task Same-Worktree Agent Switch** dialog displaying the four-state **Fidelity Receipt** (`converted / installed / loaded / resumed` + itemized losses) execute against Control APIs/Channels.
   - **Execution Mode & Adjustable Autonomy** bar (`Co-working` / `GDD Auto` / `PR Review Auto`) pairs automation modes with an unmistakable **`Pause & Take Over`** control and graceful progressive enablement where Goal 0017 endpoints are not yet mounted.
2. **Inbox & Shared Team Task Board**:
   - Attention-first Inbox surfaces pending approvals, `steer_unknown`, `held_for_human`, `waiting_for_human_runner`, incoming relays, thread notifications, and Dreaming `proposed_conflict` items with direct links to the target surface.
   - Compact List & Board projections over team Projects and Tasks support URL-backed filters (project, state, execution mode, search), task/workroom creation, and `Cmd+K` instant navigation across routes, workrooms, tasks, and view actions.
3. **Session Explorer & Team Dreaming Memory**:
   - Virtualized Session Explorer over the PostgreSQL archive supports instant FTS search with **safe offset-span match highlighting** (zero `innerHTML` / XSS-safe DOM slices), filters (project, member, harness, branch, outcome), `Focused / Trace / Skim` transcript viewer, and operator **Quarantine** action.
   - Team Dreaming Memory browser renders attributed project memory notes, revision history, clickable source-session citations jumping directly to the exact archived `(session_id, incarnation_seq, turn_seq)`, human pin/edit/supersede controls, and conflict resolution (`Approve` / `Reject`) for `proposed_conflict` proposals.
4. **Instances & Unified Harness Fleet Console**:
   - Live Presence-backed connected team & automation instances view, honest per-CLI Capability Matrices, Harness Bundle revision history, per-instance sync/drift provenance diagnostics, executable Skill/MCP approval queue, and mixed-config merge diff viewer with preview-hash-bound consent.
5. **Verification & Zero Regression Across All 6 Goal 0015 Frontend Gates**:
   - `pnpm typecheck`: 0 errors.
   - `pnpm lint`: 0 errors, 0 warnings (`oxlint` + ESLint `solid/v2-strict`, `--max-warnings 0`).
   - `pnpm test`: all unit + `fast-check` property tests pass (coverage floors maintained).
   - `pnpm build`: production bundle builds and stages cleanly to `control/priv/static/portal/`.
   - `pnpm test:browser`: Playwright Chromium browser tests pass covering all 4 new surfaces, Gate 3 mounted-row reactivity (`0` non-tail reruns), WCAG 2.1 AA `axe-core`, and hostile XSS/HTML/link/FTS-span checks (0 unsafe DOM sinks, 0 script execution, 0 network leaks).
   - `pnpm test:storybook`: Storybook 10 Light & Dark `axe-core` passes with 0 critical/serious violations across all primitives and product-surface stories.
   - `pnpm test:perf`: Gate 4 5,000-row production perf benchmark passes with zero regression (frame-work p95 `< 4.0 ms`, `0 px` anchor drift, `< 120 MB` peak heap).
   - `mix test` (for any touched `control/` endpoints), `bash scripts/ci/check-line-endings.sh`, `git diff --check origin/main..HEAD` exit 0, and every maintained source file stays strictly `<= 1,000 LOC`.
