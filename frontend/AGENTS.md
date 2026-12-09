# TypeScript frontend

Follow the root contract, [design decisions](../docs/design/README.md),
[frontend Solid 2.0 UI/DX](../docs/design/frontend-solid2-ui-dx.md), and
[quality gates](../docs/design/quality.md).

Goal 0011 replaces the v1 React/Effect application with a minimal Vite + TypeScript shell that
implements the v2 Entra PKCE login flow. Goal 0015 lands the Solid 2.0 foundation; until then this
directory must stay buildable and must not reintroduce React, TanStack Query, Effect, or the
deleted `/api/v1` client.

- Current shell: fetch `/api/v2/auth/config`, start a server-bound login transaction with a PKCE
  `S256` challenge, keep `code_verifier`/`state` in `sessionStorage` for the redirect only, redeem
  the code at the Entra token endpoint, and post `{state, id_token}` to
  `/portal/api/auth/session`. Never store the session token in Web Storage; the server owns the
  `HttpOnly` cookie.
- Treat external JSON as `unknown` and decode at the boundary. Never `innerHTML` untrusted content.
- Target stack for Goal 0015: `solid-js@2.0.5`, `@solidjs/web`, `@solidjs/router`, Vite 8,
  `@ui-sdk/core` + `@ui-sdk/solid` behind `src/primitives/`, worker Shiki, and strict sanitization.
- Commands: `pnpm --filter @symmetry/frontend typecheck` and
  `pnpm --filter @symmetry/frontend build` (Vite output goes to `control/priv/static/portal`).
