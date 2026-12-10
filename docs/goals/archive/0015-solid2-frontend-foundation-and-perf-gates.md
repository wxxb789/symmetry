# Goal 0015 — Solid 2.0 Frontend Foundation, Two-Step Styling Spike, Channel Reducer & 5,000-Row Virtualizer Gate

Status: archived (2026-12-10; independent review VERDICT: APPROVED by GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3)

## Context & Purpose

Symmetry v1's React + Effect-TS frontend suffered from coarse whole-view invalidation refetches, 229 lint warnings, a monolithic stylesheet, and poor visual craft. Goal 0015 replaces `frontend/` from scratch on **Solid 2.0**—proving the renderer, headless `@ui-sdk/solid` primitives, styling engine (StyleX fail-fast spike with Tailwind 4 fallback), OKLCH Light/Dark design tokens, gap-safe Phoenix Channel delta reducer, untrusted-content rendering boundary, and **60/120Hz 5,000-row virtualized scroll performance** BEFORE building out all product pages.

**Model Routing Directive (Owner-Locked):** Assign this frontend UI/UX/DX goal to **`m365/claude-opus-5.5`** or **`ghc/gemini-4-neon`**.

Governed by [`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) and [`visual-system-stitch.md`](../design/visual-system-stitch.md).

**Prerequisite:** Goal 0011 (`archive/0011-v2-cutover-simplification-and-entra-auth.md`) accepted (and Goal 0013 for live Workroom channel testing; may run against the v2 Channel contract mock/harness if started before Goal 0013 merges, then verified against live Phoenix).

## Scope & Material Constraints

1. **Clean-Sheet Solid 2.0 Scaffold (Zero React, Zero Effect-TS)** ([`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) §1):
   - Replace `frontend/` with `solid-js@2.0.5`, `@solidjs/web@2.0.5`, `@solidjs/router@2.0.1`, `@solidjs/vite-plugin@3.0.1`, Vite 8, pinned `@ui-sdk/core@0.1.0-beta.24` + `@ui-sdk/solid@0.1.0-beta.24` (`optimizeDeps: { exclude: ["@ui-sdk/core"] }`, wrapped strictly behind `src/primitives/`), and `valibot` + `scanWireJson` (Draft 7 wire fixtures). Remove React, Effect-TS, Radix React, TanStack React Query/Router, and old `styles.css` completely. Preserve Phoenix release static asset serving under `control/priv/static/portal/`.
   - **Never install `@tanstack/solid-virtual`** (Solid 1.x peer lock) and **never use `solid-bits.dev`**.
2. **Two-Step Renderer + Styling Gate** ([`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) §2):
   - **Step 1A**: Prove an unstyled, focus-trapped, `Escape`/outside-click dismissible, `data-theme`-reactive `@ui-sdk/solid` `Dialog` + `Popover` inside `src/primitives/` works identically in both Vite 8 Solid 2 and Storybook 10 (`storybook-solidjs-vite@10.7.4` + `axe-core`) before evaluating StyleX.
   - **Step 1B**: Evaluate StyleX (`@stylexjs/unplugin`) against the 5 exit criteria (zero-rerun fine-grained Solid 2 reactivity, `< 100 ms` HMR without store loss, Light/Dark token switching across `document.body` portals, Storybook 10 parity, single deduplicated prod CSS `< 40 KB` gzipped). If ANY criterion fails, drop StyleX immediately and lock **Tailwind CSS 4 (`@tailwindcss/vite`)** over `src/styles/tokens.css`. Ship **exactly one** CSS engine.
3. **Design Tokens, Anti-AI-Slop Visual System & Core HCI Primitives** ([`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) §3 & §3.1):
   - Implement the exact **Stitch Obsidian Liquid Glass (Dark) & Warm Alabaster Silk Glass (Light)** token set from [`visual-system-stitch.md`](../design/visual-system-stitch.md) (`data-theme="dark" | "light"`, `0 ms` switch, zero FOUC, `milled-bevel`, `dual-shadow`, canvas micro-grain, sapphire focal accent, fixed-chrome-only `backdrop-filter` so virtualized rows stay compositor-fast), `Inter`/`JetBrains Mono` optical typography (`tabular-nums`, `font-optical-sizing: auto`, baseline alignment), `rem`-based Dynamic Text Size (`90%–120%`), and the three-zone desktop shell (`224px` collapsible Left Frosted Rail, Center Stage with `680px` reading measure, resizable `460px` Right Context Inspector with `setPointerCapture`/`pointercancel`, `4 px` drag slop, `260–290 px` collapse/expand hysteresis, double-click `240ms` spring reset, and `Cmd+K` focus-trapped Command Palette).
   - Implement the Entra PKCE login flow + authenticated session shell.
4. **Gap-Safe Channel Reducer, Byte-Bounded Virtualizer & Untrusted-Content Boundary** ([`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) §§1.1, 4):
   - Implement `WorkroomChannel` reducer: `cut_seq` snapshot bootstrap, warm replay (`after_seq < seq <= cut_seq`, incl. empty `events: []` + `active_turns` silent-`NO_REPLY` cleanup), `contiguous_seq` watermark with out-of-order buffer (`<= 64`) + `250 ms` gap HTTP catch-up, `quarantined_tombstone` + `redaction_applied` live eviction, `finalizedTurns` LRU (`<= 2,048`) rejecting late chunks across reconnects, `client_msg_id` optimistic reconciliation + rejected CAS rollback (`pending -> rejected`), and hidden-tab coalescing (`<= 256 KB` ring buffer).
   - Implement custom Solid 2 virtualizer (`src/lib/virtualizer.ts`) over `@tanstack/virtual-core` (`getItemKey`, `anchorTo`, `followOnAppend`, `scrollEndThreshold`, `<= 10,000`-entry height map cap, `<= 600`-event / `<= 8 MB` sliding window, per-view scroll restoration).
   - Implement `highlighter.worker.ts` (Shiki structured token arrays, incremental closed-fence highlighting only, `<= 32` pending jobs & `<= 2 MB` pending byte cap, `> 128 KB` plain-text fallback, `<= 16 MB` token LRU) and custom Solid Markdown token renderer with zero unsanitized `innerHTML` sinks.

### Out of Scope
- Full multi-page feature screens (Board, Sessions Archive, Dreaming Memory curation, Fleet/Harness Console, GDD/PR Automation views) belong to Goal 0016.

## Done when

All 6 verification gates from [`frontend-solid2-ui-dx.md`](../design/frontend-solid2-ui-dx.md) §5 pass on the actual built app, with command outputs and measurements recorded in the final report:

1. **Gate 1 & 2 (Zero-Warning Lint + Strict Typecheck)**: `oxlint` + `eslint-plugin-solid/configs/v2-strict` (`--max-warnings 0`) and `tsc --noEmit` exit `0`; `vite build` stages static assets into `control/priv/static/portal/` cleanly with exactly one CSS engine (explicitly documenting StyleX pass OR Tailwind 4 fallback evidence from Step 1B).
2. **Gate 3 (Dev Mounted-Row Reactivity Proof)**: `@solidjs/diagnostics` test mounts `>= 25` visible Workroom rows, runs the positive control mutating row #5 (proving observation works), then streams 200 `run:token_delta` chunks into the tail and asserts **`0` reruns on all mounted non-tail rows** and `<= 1` rerun per flush on the tail row.
3. **Gate 4 (Production 5,000-Row Frame-Work, Anchor & Heap Benchmark)**: Against the **production build** (`vite build` + `vite preview`) in Playwright Chromium with the deterministic fixed 5,000-row Workroom fixture (70% prose, 20% fenced code, 10% diff/receipts + live 60 chunks/sec streaming tail + 10,000-turn paging + hidden/visible tab soak; 50-frame warmup, `N = 300` measured frames; hardware & refresh rate declared):
   - Main-thread JS + style + layout frame work **p95 `< 4.0 ms`**, **p99 `< 8.0 ms`**, `< 1%` dropped presentation frames;
   - Observed scroll-anchor displacement **`== 0 px`** across upward scroll, history prepend, width resize, font load, and unpinned tail growth;
   - Peak JS heap **`< 120 MB`**.
4. **Gate 5 (Accessibility & Hostile-Content Browser Gate)**: Storybook 10 (`axe-core`) + Vitest Browser tests pass in BOTH Light and Dark themes across `src/primitives/*` and shell/splitter/focus-trap stories with **0 serious/critical WCAG 2.1 AA violations**; hostile XSS/Markdown/link/attribution fixture proves **0 script execution, 0 beacon requests, and 0 unsafe DOM sinks**.
5. **Gate 6 (`fast-check` Property Suite)**: `>= 1,000` shrinking runs pass on the real wire decoder and `WorkroomChannel` reducer covering out-of-order frames (`12` before `11`), gap HTTP catch-up, `quarantined_tombstone` + `redaction_applied`, empty warm replay + `active_turns`, late chunk rejection after `message`/`held_draft`, CAS rejection + Mode 3 takeover states (`superseded` / `potentially_issued` / `already_issued` / `unknown_needs_readback`), duplicate `client_msg_id`, and hidden-tab overflow.

**Stop-and-report conditions:** Stop immediately if Step 1A discovers an unresolvable upstream incompatibility between `solid-js@2.0.5`, `@ui-sdk/solid`, or `storybook-solidjs-vite@10.7.4` after checking `pnpm.overrides` / plugin aliasing, and report the exact failing stack trace rather than silently weakening a gate.
