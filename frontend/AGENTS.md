# Solid 2 frontend

The operator portal: Solid 2.0 + Vite 8 + pnpm, served by Phoenix under
`/portal/`. Normative design: `docs/design/frontend-solid2-ui-dx.md` (stack,
untrusted-content boundary, HCI contract, reducer bounds, the six gates) and
`docs/design/visual-system-stitch.md` (tokens, bevels, shadows, typography).

- Before writing Solid code, read `node_modules/solid-js/CHEATSHEET.md` and
  `node_modules/solid-js/skills/solid-2.0/SKILL.md`. Solid 2 is not Solid 1:
  split `createEffect(compute, apply)`, `onSettled`, `flush`, no `batch`.
- Styling is Tailwind CSS 4 over `src/styles/tokens.css` (StyleX failed the
  Step 1B HMR criterion). One CSS engine only. `backdrop-filter` only on fixed
  chrome, never on virtualized rows.
- Headless primitives come from `@ui-sdk/solid`, wrapped in `src/primitives/`.
  Never install `@tanstack/solid-virtual` or use solid-bits; the virtualizer is
  `src/lib/virtualizer.ts` over `@tanstack/virtual-core` and is the single
  scroll-anchor authority.
- External JSON enters through `scanWireJson` (`src/lib/wire-json.ts`) and a
  compile-time zero-`eval` validator (`valibot`/generated TS bindings from `contracts/spec/*.tsp`;
  never bundle `ajv` runtime in the browser SPA due to strict CSP) — never `JSON.parse` wire or
  storage data directly.
- `WorkroomChannel` (`src/lib/workroom-channel.ts`) is plain TypeScript and owns
  sequencing, windows and command state; `workroom-store.ts` projects it into
  per-key signals so a mounted row depends only on its own key. Any reducer
  change that alters `entries` must bump `revision`.
- Untrusted content renders as text nodes: `marked.lexer()` tokens through
  `src/lib/safe-markdown.tsx`, Shiki token arrays from the worker, link
  allowlist `https:`/`http:`/`mailto:`/`/portal/*`. No `innerHTML`; DOMPurify
  only for copy/export strings.
- Commands stay pending until an authoritative receipt; a pending or rejected
  takeover never grants authority in the UI. A push timeout makes the outcome
  `unknown`; a retry resends the original payload under the same
  `client_msg_id`, and the composer keeps a draft (and the posted
  `client_msg_id`, restored on remount) until it is acknowledged. An unknown
  takeover keeps its retry control visible whatever the current authority.
- Every `workroom:<id>` join attempt is a fresh Phoenix channel carrying the
  reducer's cursor; `workroom-socket.ts` leaves a failed channel (cancelling
  Phoenix's stale-param auto-rejoin) and rejoins through `channel.connect()`.
  History pages carry a `historyTicket()` (join epoch, window generation,
  redaction version) plus the page's own `redaction_version`, and are refetched
  after a rejoin, a racing redaction, or an older server read; "Jump to latest"
  is a tail-window request, not a reconnect. A server `phx_close` on the
  current attempt is a lost connection.

## Commands (run from `frontend/`)

| Gate | Command |
| --- | --- |
| 1 lint | `pnpm lint` (oxlint + eslint `solid/v2-strict`, `--max-warnings 0`) |
| 2 types | `pnpm typecheck` |
| 3, 5, 1A | `pnpm test:browser` (Vitest Browser, Playwright Chromium) |
| 4 perf | `pnpm test:perf` (production build + preview, trace-based frame work, anchors, heap, soaks) |
| 5 Storybook | `pnpm test:storybook` (builds Storybook, runs axe in both themes and exercises Step 1A) |
| 6 properties | `pnpm test` (fast-check property suite; the retired v8 coverage floors are not a gate) |
| build | `pnpm build` (Vite build, then stages into `control/priv/static/portal/`) |

Set `PLAYWRIGHT_BROWSERS_PATH` when Chromium lives outside the default cache.
