# Symmetry v2 Visual Design System & Reference Screens (Stitch Baseline)

Status: **owner-approved canonical visual baseline** extracted losslessly from `stitch_symmetry_collaborative_engineering_workspace.zip` (covering Workroom, Sessions & Team Dreaming Memory, and Instances & Team Harness in both Dark and Light themes).
Companion to [`frontend-solid2-ui-dx.md`](frontend-solid2-ui-dx.md) (which owns Solid 2.0 reactivity, untrusted-content rendering, Channel protocol, HCI invariants, and 60/120Hz performance gates).

---

## 1. Visual Philosophy: Obsidian Liquid Glass (Dark) & Warm Alabaster Silk Glass (Light)

Symmetry pairs a tactile hardware-inspired architectural shell with restrained, jewel-toned light cues:
- **Zero visual noise**: No rainbow pastel pill walls, no nested box-in-box card clutter, no decorative gradients or marketing metrics.
- **Material & Surface Depth**: Depth comes from deliberate tonal surface stepping, subtle canvas micro-grain + ambient sapphire mist, translucent frosted chrome (`backdrop-blur-xl` / `backdrop-blur-md`), crisp `1 px` **milled specular top-edge bevels**, and dual-layer ambient + contact shadows reserved strictly for elevated surfaces (composer, active diff cards, primary tables).
- **Single Focal Accent**: Sapphire (`#6C9BFF` Dark / `#2452C9` Light) marks active focus, active worktree writer lock, live streaming rail, and primary send/CTA buttons. Emerald, Amber, and Rose are strictly semantic (verified/online/added diff, drift/pending-confirmation/in-place-relay ribbon, removed diff/error).

---

## 2. Authoritative Dual-Theme Token Table

All frontend CSS tokens (`frontend/src/styles/tokens.css`, switched via `<html data-theme="dark" | "light">` in `0 ms` with zero FOUC) MUST match these exact Stitch reference values (note: the 6 exported HTML screens use the refined **Obsidian / Warm Alabaster** tokens below, which supersede the earlier draft hex values in Stitch's `symmetry_design_system.md`):

| Semantic Token | Dark (`Obsidian & Liquid Glass`) | Light (`Warm Alabaster & Silk Glass`) | Role |
| --- | --- | --- | --- |
| `--color-canvas` | `#0C0D10` | `#F6F4EF` | Root viewport canvas (`obsidian-grain` / `alabaster-grain`) |
| `--color-on-canvas` | `#F2F1EC` | `#171614` | Primary ink on canvas |
| `--color-rail` | `#121419` | `#EFECE5` | Frosted left nav rail (`80%` alpha) & right inspector (`90%` alpha) |
| `--color-on-rail` | `#F2F1EC` | `#171614` | Primary ink on rail/inspector |
| `--color-surface` | `#15171D` | `#FCFBF8` | Center stage background (`60%–80%` alpha) & primary card/table surfaces |
| `--color-on-surface` | `#F2F1EC` | `#171614` | Primary ink on surfaces |
| `--color-surface-float` | `#1B1E26` | `#FFFFFF` | Elevated composer, active segmented tab, active nav item, milled buttons |
| `--color-code-well` | `#0E1015` | `#F3F0EA` | Recessed code blocks, diff cards, table headers, inline filter bar |
| `--color-hairline` | `#262932` | `#E3DFD6` | `1 px` structural rules, splitters, dividers |
| `--color-ink-secondary` | `#A09E96` | `#5A5750` | Secondary labels, timestamps, metadata, inactive tabs |
| `--color-ink-muted` | `#66645E` | `#8B877E` | Quiet separators (`/`), subdued hints |
| `--color-primary` | `#6C9BFF` | `#2452C9` | Focal sapphire accent (focus rings, active lock, streaming rail, Send CTA) |
| `--color-on-primary` | `#0C0D10` | `#FFFFFF` | Text on primary accent button |
| `--color-emerald` | `#4ADE9A` | `#157A54` | Online presence, synced bundles, verified memories, diff `+` lines |
| `--color-emerald-tint` | `#11241D` | `#ECF7F2` | Diff added-line background |
| `--color-amber` | `#E8A84C` | `#B4690E` | Drift warning, pending executable approval, active relay/attention indicator |
| `--color-amber-tint` | `#211A12` | `#FAF2E4` | In-place relay telemetry ribbon (`70%` alpha), pending approval banner |
| `--color-rose` | `#F07178` | `#B83B44` | Errors, diff `−` lines |
| `--color-rose-tint` | `#251519` | `#FDF0F1` | Diff removed-line background |

---

## 3. Signature Surface Treatments & Motion Tokens

All decorative animations (`breathe-pulse`, `tool-shimmer`, hover lifts) MUST disable cleanly under `@media (prefers-reduced-motion: reduce)`.

| Recipe | Dark Implementation | Light Implementation | Usage & Perf Guard |
| --- | --- | --- | --- |
| **Canvas Grain & Mist** | `radial-gradient(ellipse 65% 200px at 50% 0%, rgba(108,155,255,0.045), transparent)`, bottom `rgba(108,155,255,0.04)`, `repeating-radial-gradient(circle at 17% 32%, rgba(255,255,255,0.014) 0px, transparent 1px, rgba(0,0,0,0.015) 2px)` | Same geometry with `rgba(36,82,201,0.035)` / `0.03` mist and `rgba(28,25,20,0.014)` / `rgba(255,255,255,0.02)` grain | Applied once on root shell background (zero per-row cost) |
| **Milled Specular Bevel** | `border: 1px solid rgba(255,255,255,0.04); border-top-color: rgba(255,255,255,0.09)` | `border: 1px solid rgba(28,25,20,0.08); box-shadow: inset 0 1px 0 rgba(255,255,255,0.95)` | Active nav pill, milled action buttons, floating composer, code wells, diff cards, fleet tables |
| **Dual-Layer Shadow** | `0 1px 2px rgba(0,0,0,0.48), 0 16px 36px -10px rgba(0,0,0,0.65)` | `0 1px 2px rgba(28,25,20,0.05), 0 12px 28px -6px rgba(28,25,20,0.08)` | Floating composer, active diff card, main fleet/memory tables |
| **Primary Button Sheen** | `inset 0 1px 0 rgba(255,255,255,0.28), 0 1px 3px rgba(0,0,0,0.45), 0 0 14px -3px rgba(108,155,255,0.35)` | `inset 0 1px 0 rgba(255,255,255,0.28), 0 1px 2px rgba(36,82,201,0.22), 0 6px 14px -4px rgba(36,82,201,0.28)` | Primary `Send ⌘↵` button |
| **Jewel Status Halos** | `0 0 8px 1px rgba(74,222,154,0.45)` (emerald), `rgba(108,155,255,0.50)` (sapphire), `rgba(232,168,76,0.45)` (amber) | `0 0 7px 1px rgba(21,122,84,0.28)`, `rgba(36,82,201,0.30)`, `rgba(180,105,14,0.28)` | `6 px` (`w-1.5 h-1.5`) status dots & streaming vertical rail |
| **Fading Handoff Seam** | `linear-gradient(90deg, transparent, rgba(255,255,255,0.09))` + centered pill (`✦ Switched agent...`) | `linear-gradient(90deg, transparent, rgba(28,25,20,0.14))` | Mid-task same-worktree Agent Switch timeline divider with Fidelity Receipt |
| **Ambient Streaming / Composer Glow** | `radial-gradient(ellipse 80% 70% at 15% 40%, rgba(108,155,255,0.045), transparent 70%)` behind active streaming turn (`2 px` left sapphire rail); `0.05` bottom glow behind composer | Same at `rgba(36,82,201,0.035)` / `0.04` | Applied strictly to the single active streaming turn & docked composer |
| **Spring & Theme Motion** | Spring `240 ms cubic-bezier(0.22, 1, 0.36, 1)`; theme crossfade `200 ms ease-out`; calm pulse `2.4 s`; active tool shimmer `3.2 s` (`transform: translateX`, compositor-only); interactive row lift `translateY(-1px)` | Identical timing | Only animate `transform` / `opacity` / colors — never layout properties inside virtualized lists |

**Performance Note (Reconciling Liquid Glass with Gate 4 `< 4.0 ms` Frame Budget):** Restrict `backdrop-blur-xl` / `backdrop-blur-md` strictly to the **fixed chrome containers** (Left Rail, Top Header, Floating Composer, Right Inspector, Bottom Dock) — **NEVER** apply `backdrop-filter` to individual virtualized message rows or table rows so 60/120Hz scrolling stays strictly compositor-fast.

---

## 4. Typography, Spacing & Geometry Scale

- **Font Families**: `Inter` (`400`, `500`, `600`, system UI fallback) for UI/prose; `JetBrains Mono` (`400`, `500`, system monospace fallback) for IDs, OIDs, paths, diffs, timestamps, counts, and harness codes.
- **Numeric & Optical Rules**: Mandatory `font-variant-numeric: tabular-nums` on every timestamp, line number, file/turn counter, OID, duration, and table metric; `font-optical-sizing: auto`; baseline alignment on header/turn/row metadata pairs; root `rem` scaling (`90%–120%`) for Dynamic Text Size.
- **Scale**:
  - `title-md`: `15px / 20px`, `600`, `-0.025em`
  - `title-sm`: `13px / 18px`, `600`, `-0.015em`
  - `body-md`: `14px / 22px`, `400`, `-0.005em`
  - `body-sm`: `13px / 19px`, `400`, `0em`
  - `label-md`: `13px / 18px`, `500`, `0em`
  - `label-sm`: `12px / 16px`, `500`, `+0.01em`
  - `label-xs`: `11px / 14px`, `500`, `+0.04em` (uppercase section headers)
  - `mono-sm`: `12px / 18px`, `400`
  - `mono-xs`: `11px / 16px`, `400`
- **Spacing (`4 px` base grid)**: `xs=4px`, `sm=8px`, `md=12px`, `lg=16px`, `xl=24px`, `2xl=32px`.
- **Radii**: `xs=4px`, `sm=6px`, `DEFAULT=8px`, `md=10px`, `lg=12px`, `full=9999px` (only for status dots, avatars, and the centered handoff seam badge).
- **Icons**: Clean outlined `14–16 px` stroke icons (single consistent icon set such as `lucide-solid` or `Material Symbols Outlined` bundled locally—never hotlinked CDN fonts in production Phoenix releases).

---

## 5. Canonical Screen Blueprints (3 Flagship Surfaces, Both Themes Verified)

All 6 Stitch HTML reference screens share one coherent **224 px Left Rail** (`Symmetry` double-pane brand glyph + `Core · N online` emerald breathing indicator, `Inbox [count]`, `Workrooms`, `Projects & Tasks`, `Sessions & Memory`, `Instances & Harness`, `Active Workrooms` live list with `CX`/`CC`/`OMP` harness codes, and floating bottom utility bar with user initial + `⌘K` + theme toggle):

1. **Flagship Screen 1 — Task Workroom (`224px | 1fr (680px measure) | 1px splitter | 460px Inspector`)**:
   - **56 px Frosted Top Header**: `repo / SYM-142 / Title`, recessed `Focused | Trace | Skim` segmented control, `Co-working ▾` execution-mode pill (with `Pause & Take Over` when in `GDD Auto` / `PR Review Auto`), `Switch Agent`, and `Relay` milled buttons.
   - **32 px Amber-Tinted Telemetry Ribbon**: `In-place relay · Alice → Bob (alice-win-workstation · worktree intact)` on the left; `Writer lock: Codex · main@8f4c1a` on the right.
   - **Flowing Editorial Stream (`max-w-[680px]`)**: Clean borderless human turns (`Human · Alice`, `10:14`), fading hairline **Agent Switch Handoff Seam** (`✦ Switched agent: Claude Code → Codex · same worktree · 42/42 turns · 38 tools · thinking omitted`), streaming agent turn with `2 px` breathing sapphire left rail + collapsible shimmer tool summary bar + recessed `code-well` block.
   - **Docked Floating Composer (`16 px` above bottom)**: Frosted `surface-float/90` container with milled bevel, dual shadow, `@` / `/skill` triggers, `Directing Codex · same worktree` status, and sapphire-sheen `Send ⌘↵`.
   - **Pinned Right Context Inspector (`460 px`, resizable with `4 px` slop & `260–290 px` collapse hysteresis)**: `Plan | Diff (2) | Participants | Memory` tabs with `2 px` sapphire underline; unified Diff cards inside `code-well` showing dual `32 px` line-number gutters + frozen `OID 8f4c1a` badge; frosted bottom summary dock (`2 files changed · 0 untracked · All tests green` + `Open PR`).

2. **Flagship Screen 2 — Sessions & Team Dreaming Memory (`224px | 360px Session List | 1fr Reader`)**:
   - **360 px Left Session Browser**: `52 px` instant FTS search bar (`Search team sessions, files, decisions...`), `32 px` inline `Repo ▾ | Member ▾ | Harness ▾` filter strip + `N sessions` counter, and borderless hairline-divided virtualized session rows (`SYM-142 · Physical worktree lock` / `14m` / `Bob · Codex` / `2 files`).
   - **Right Reader (`max-w-[740px]`)**: `52 px` frosted header with `Transcript Reader | Team Dreaming Memory` tabs and `Focused | Trace | Skim` lens toggle. Distilled Memory notes sit inside a single hairline-divided milled surface—each showing emerald verified dot, title, absolute date (`2026-12-08`), crisp rationale, clickable provenance link (`3 source sessions · SYM-118 #t24 →`), and `Verified` / `Conflict` state.

3. **Flagship Screen 3 — Instances & Team Harness (`224px | 1fr (max-w-[1000px])`)**:
   - **52 px Frosted Header**: `symmetry / Instances & Harness`, `6 machines · bundle v24`, and `Sync All` milled button.
   - **Section 1 — Connected Team Instances Table**: Single milled surface (`Member`, `Machine`, `OS`, `Installed CLIs` with honest inline tags like `Codex (Lock)` / `OMP (Auto)`, and right-aligned `bundle v24 · synced` or amber dot `bundle v23 · 1 drift`).
   - **Section 2 — Team Harness Bundle (Skills, Rules & MCP)**: `v24 · SHA 9c4e12` + `Propose Skill`, subtle amber-tinted **Pending Confirmation** banner (`worktree-gc-prune · executable script · proposed by Bob` with `Inspect` + `Confirm & Sync`), and hairline artifact table (`Artifact`, `Kind`, `Scope`, `Version`, `Sync State`).

4. **Derived Surfaces (Inbox & Projects/Tasks Board)**:
   - Follow the exact same `224 px` frosted rail, `52 px` frosted header, hairline-divided row/table surfaces, milled buttons, and single sapphire focal accent without introducing any separate visual language.

---

## 6. Checked-In Lossless Stitch Reference Artifacts (`docs/design/stitch-reference/`)

All 6 exported HTML/CSS screens are checked in verbatim as read-only visual reference for Goal `0015` and Goal `0016` implementers (never served by Phoenix in production; Tailwind CDN & Google Fonts links in these reference files are for offline visual inspection only—the Solid 2.0 app bundles all styles and fonts locally):

- [`stitch-reference/workroom-dark.html`](stitch-reference/workroom-dark.html) — Task Workroom (Obsidian Liquid Glass)
- [`stitch-reference/workroom-light.html`](stitch-reference/workroom-light.html) — Task Workroom (Warm Alabaster Silk Glass)
- [`stitch-reference/sessions-memory-dark.html`](stitch-reference/sessions-memory-dark.html) — Sessions & Team Dreaming Memory (Dark)
- [`stitch-reference/sessions-memory-light.html`](stitch-reference/sessions-memory-light.html) — Sessions & Team Dreaming Memory (Light)
- [`stitch-reference/instances-harness-dark.html`](stitch-reference/instances-harness-dark.html) — Instances & Team Harness (Dark)
- [`stitch-reference/instances-harness-light.html`](stitch-reference/instances-harness-light.html) — Instances & Team Harness (Light)
