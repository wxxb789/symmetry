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
- `src/lib/contract.ts` is the only module that names Control's payload shapes:
  decoders and types come from the generated validators, plus presentation
  refinements (safe links, normalized room projections). Never restate a wire
  shape or enum; if a generated model is too loose, tighten `contracts/spec` and
  regenerate.
- A Workroom is one `LiveWorkroom` (`src/lib/live-workroom.ts`): a read-only
  `view`, `state`, `commands`, `page(direction)` and `followTail`. Routes and
  components use only that; projection into the view is automatic. Underneath,
  `WorkroomChannel` (`src/lib/workroom-channel.ts`, plain TypeScript) owns
  sequencing, windows and command state, and `workroom-store.ts` projects it into
  per-key signals so a mounted row depends only on its own key. Any reducer
  change that alters `entries` must bump `revision`.
- `RoomTransport` is the seam to Control, with two adapters: Phoenix + HTTP
  (`src/lib/workroom-socket.ts`) and the fixture (`src/workroom/fixture-room.ts`).
  An adapter reports into the `RoomInbox` it is given and never holds room state.
- Board, inbox, instances and sessions reads go through `createLatest`
  (`src/lib/latest.ts`): a newer read supersedes the slot, only the current one
  settles, and failures arrive formatted. A page backed by one read uses
  `createPageRead` (`src/lib/page-read.ts`). Do not hand-roll `AbortController`
  or generation fences in these pages.
- Pull Board consistency between reads and task moves is the pure
  `src/board/reconcile.ts`; the board page only performs I/O and renders.
- Untrusted content renders as text nodes: `marked.lexer()` tokens through
  `src/lib/safe-markdown.tsx`, Shiki token arrays from the worker, link
  allowlist `https:`/`http:`/`mailto:`/`/portal/*`. No `innerHTML`; DOMPurify
  only for copy/export strings.
- `src/lib/room-commands.ts` is the only place room commands are built, fenced,
  routed (HTTP or channel) and retried; components call `room.commands` intents and render
  command state. Optimistic fences come from the current projection; an intent
  that needs the driver fence does nothing until the room has projected it. Two
  Room Commands stay outside it: worktree bind and relay invite are portal HTTP
  mutations whose dialogs (`src/workroom/dialogs.tsx`) keep their own
  `client_command_id` until success or a 4xx; the bind takes its fence from
  `room.commands.driverRevision()`.
- Commands stay pending until an authoritative receipt; a pending or rejected
  takeover never grants authority in the UI. A push timeout makes the outcome
  `unknown`; a retry resends the original payload under the same
  `client_msg_id`, and the composer keeps a draft (and the posted
  `client_msg_id`, restored on remount) until it is acknowledged. An unknown
  takeover keeps its retry control visible whatever the current authority.
- Every `workroom:<id>` join attempt is a fresh Phoenix channel carrying the
  reducer's cursor; the Phoenix adapter leaves a failed channel (cancelling
  Phoenix's stale-param auto-rejoin) and rejoins from that cursor. A history page
  applies only if it is contiguous with the window and was read at the room's
  `redaction_version` (a newer one replaces the room by snapshot); "Jump to
  latest" is `page("tail")`, not a reconnect. A server `phx_close` on the current
  attempt is a lost connection.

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
Gate 4 is manual: no harness group or CI workflow runs it.
