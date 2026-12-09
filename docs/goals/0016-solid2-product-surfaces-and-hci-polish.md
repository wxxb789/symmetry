# Goal 0016 — Symmetry v2 Complete Product Surfaces (Workroom, Board, Sessions/Dreaming & Fleet Console)

Status: provisional — refine before activation

## Context & Purpose

Building on the verified Solid 2.0 foundation, design tokens, virtualizer, and Channel reducer (Goal 0015), plus the backend Workroom (Goal 0013) and Session Archive / Dreaming (Goal 0014) APIs, this goal delivers the complete, end-to-end daily-driver web experience for teams using Symmetry v2—fusing **Todos's calm workspace clarity** with **Multica's operational depth** and **AgentsView's instant session browsing**.

**Model Routing Directive (Owner-Locked):** Assign this frontend UI/UX/DX goal to **`m365/claude-opus-5.5`** or **`ghc/gemini-4-neon`**.

Governed by [`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) (including §3.1 Interaction Craft & AI-HCI Contract), [`visual-system-stitch.md`](../design/visual-system-stitch.md) (Obsidian Liquid Glass Dark & Warm Alabaster Silk Glass Light blueprints), [`collaboration-and-context.md`](../design/collaboration-and-context.md), and [`sessions-memory-dreaming.md`](../design/sessions-memory-dreaming.md).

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

## Open Questions to Refine Before Activation

- Confirm whether Goal 0017 (GDD Autonomous & External PR Review Automation) lands before or after Goal 0016 so Mode 2/3 status panels bind directly to live endpoints vs. progressive enablement.
- Confirm any visual refinements discovered after running Goal 0015's live Solid 2.0 shell against the Stitch token system.

## Provisional Acceptance Basis

Before activating this goal, refine into a standalone `Done when` section verified by:
- End-to-end Playwright Chromium journeys against live Phoenix + PostgreSQL 18 + `symmetryd` covering: Entra login (dev/test JWKS) → Task creation → live streaming Workroom → Human A → B in-place relay + CAS `Take Driver` → same-worktree Agent Switch with Fidelity Receipt → Session Archive search & citation click-through → Team Dreaming pin/conflict resolution → Harness Bundle sync status & drift view.
- Zero regression across all 6 Goal 0015 frontend gates (0 lint warnings, 0 type errors, 0 dev non-tail reruns, production 5k-row frame-work p95 `< 4.0 ms` / `0 px` anchor drift / `< 120 MB` heap, Storybook 10 `axe-core` Light & Dark 0 critical/serious violations, and hostile XSS browser check).
