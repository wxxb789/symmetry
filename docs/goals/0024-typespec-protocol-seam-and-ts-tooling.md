# Goal 0024 — TypeSpec Protocol Seam, Unified Error Catalog & Zero-JS/Bun Tooling

Status: ready

## Context & Purpose

Symmetry's Elixir control plane (`control/`) and Go daemon (`daemon/`) currently share 47 isolated JSON Schema payload files without a complete machine-readable operation, realtime channel, header, or error specification. Roughly 14 daemon-facing request bodies bypass schemas via `ContractRequest.decode_map/1`, ~18 daemon responses decode leniently, 11 Elixir error mappers and 5 Go retry classifiers have drifted apart, and no protocol version handshake exists. Meanwhile, 8 residual `.js`/`.mjs` scripts and configs remain alongside the strict TypeScript + Bun `.harness/`.

This goal establishes the **Protocol Contract** in TypeSpec (`contracts/spec/*.tsp`) as the single authoritative seam between `control/`, `daemon/`, and `frontend/`, unifies all wire errors under one closed **Error Catalog**, and completes the repository-wide cutover to strict TypeScript on Bun/pnpm with zero `.js`/`.mjs`/`.cjs` files and zero `npm` usage. Once accepted, Elixir and Go can evolve independently across this seam in subsequent goals (`0025`–`0030`).

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Domain Glossary](../../GLOSSARY.md)
- [ADR-0001: TypeSpec as the Single Authoritative Protocol Seam](../adr/0001-typespec-protocol-seam.md)
- [ADR-0003: Unified TypeScript + Bun/pnpm Tooling](../adr/0003-typescript-only-bun-pnpm-tooling.md)

**Prerequisite:** None.

## Intended Advance

1. **Single authoritative TypeSpec Protocol Contract (`contracts/spec/*.tsp`):** Every HTTP route (`/api/v2/*`, `/portal/api/*`, `/mcp/symmetry`, `/healthz*`), realtime channel topic/event/reply (`workroom:*`, `fleet:*`, `session:*`), credential class, idempotency rule, body size cap, payload model, shared primitive (`RunFence`, `RoomEvent`, `RunCommand`, canonical `HarnessKind` including `claude_code` and `copilot`, retiring the `claude` alias), and `protocol_version` handshake is declared once in typed, documented TypeSpec.
2. **Deterministic compiled artifacts & native Draft 2020-12 cutover:** Compiling `contracts/spec/*.tsp` natively emits **OpenAPI 3.1** (`contracts/generated/openapi.json`), **JSON Schema Draft 2020-12** documents (synced byte-identically to `daemon/internal/contracts/schemas/`), `contracts/generated/protocol-manifest.json`, and `contracts/generated/errors.json` (`{error, retry, detail?, context?}` with server-owned retry dispositions `never | after_refresh | backoff | reconcile`), plus typed Go and TypeScript wire bindings consumed by `daemon/` and `frontend/`. All three runtimes upgrade natively to Draft 2020-12 — Elixir `jsv` (retiring `ex_json_schema` and its `rewrite_codepoint_lengths` Unicode hack), Go `santhosh-tekuri/jsonschema/v6`, and TypeScript `Ajv2020` — with zero dialect-downgrade glue.
3. **Complete operation & fixture coverage with zero dead orphans:** Previously unschematized daemon hot-path endpoints (workroom admit, turns, room-messages, held-drafts, approvals, steer acks, switches, relay transfers, diff projection, GDD freeze/reconcile) and channel operations are fully specified with positive and negative shared fixtures; dead route `POST /api/v2/runs/:run_id/events` is removed from both spec and router; every remaining non-daemon route is explicitly tagged by producer (`browser`, `mcp`, `webhook`).
4. **Zero `.js`/`.mjs`/`.cjs` files and zero `npm` invocations:** All 8 residual JS files (`contracts/scripts/{generate,check,contracts.test}.mjs`, `frontend/scripts/{perf-gate,stage-assets,storybook-gate}.mjs`, `frontend/eslint.config.js`, `scripts/render-seo-assets.mjs`) are converted to strict TypeScript running on Bun/pnpm, and `.harness/` enforces this permanently.

## Material Scope, Constraints & Assumptions

- **No backward-compatibility shims:** Rapid v2 development mode — retire the `claude` harness alias cleanly in favor of `claude_code`, remove `POST /api/v2/runs/:run_id/events`, and reject mismatched `protocol_version` values explicitly rather than supporting multi-version shims.
- **Preserve runtime enforcement invariants on Draft 2020-12:** Enforce native JSON Schema Draft 2020-12 (`jsv` in Elixir, `santhosh-tekuri/jsonschema/v6` in Go, `Ajv2020` in TS) alongside the strict raw-JSON wire scanner (UTF-8, duplicate keys, IEEE-754 safe integer bounds, nesting limits) and shared cross-runtime fixture parity (including Unicode code-point string-length checks verified natively without custom format hacks). Requests remain strictly closed (`unevaluatedProperties: false` / `additionalProperties: false` → `400 malformed_wire_json`); responses are validated closed at producer/test time and parsed with strict raw-JSON scanning plus forward-compatible tolerance for additive optional fields on consumers.
- **No heavy AST codegen bloat:** Any custom TypeSpec emitter or sync script must stay lean, readable, strict TypeScript (`<= 1,000 LOC` per file) operating directly on TypeSpec compiler types.
- **Scope boundary:** This goal delivers the complete TypeSpec contract, compiler/emitter pipeline, generated bindings, conformance fixtures, dead-route removal, frontend error-enum alignment, and zero-JS/zero-npm cutover while keeping `control/`, `daemon/`, and `frontend/` compiling and green. Deepening the Elixir domain modules (`0025`–`0026`) and Go transport/runtime modules (`0027`–`0030`) happens in their dedicated goals.

## Done when

The run is complete when all of the following are demonstrated on the exact commit:

1. **TypeSpec compilation & drift gate pass:** Compiling `contracts/spec/*.tsp` via `pnpm`/`bun` succeeds with zero warnings or errors and natively emits `openapi.json` (OpenAPI 3.1), JSON Schema Draft 2020-12 files (byte-identical with `daemon/internal/contracts/schemas/`), `protocol-manifest.json`, `errors.json`, and generated Go/TypeScript wire bindings; a `--check` verification fails if any generated file drifts.
2. **100% operation, error, and fixture coverage:** Automated checks prove that:
   - every route in `control/lib/symmetry_control_web/router.ex` and every channel event in `workroom_channel.ex`, `fleet_channel.ex`, and `session_channel.ex` appears 1:1 in `protocol-manifest.json` (zero undocumented routes/events, zero dead orphans, `POST /api/v2/runs/:run_id/events` removed);
   - every schema referenced by the manifest has valid and invalid fixtures that classify identically across TypeScript (`Ajv2020`), Go (`santhosh-tekuri/jsonschema/v6`), and Elixir (`jsv`, with `ex_json_schema` and `rewrite_codepoint_lengths` removed);
   - `HarnessKind` uses `claude_code` everywhere and includes `copilot`;
   - `frontend/` consumes the generated error catalog / contract types from `@symmetry/contracts` instead of maintaining a divergent picklist.
3. **Zero JavaScript files & zero `npm` gate active:** `git ls-files` shows zero tracked `.js`, `.mjs`, or `.cjs` files anywhere in the repository; `package.json`, `.harness/`, `contracts/`, `frontend/`, `scripts/`, and `.github/workflows/` contain zero `npm` CLI invocations (only `bun` / `pnpm`); and a new `.harness/` hygiene check fails if any `.js`/`.mjs`/`.cjs` file or `npm` command is introduced.
4. **Repository gates pass:** `bun run .harness/check.ts --group contracts`, `--group hygiene`, `--group control`, `--group daemon`, and `--group frontend` all report `GATE: PASS` with zero regressions.
5. **Escalation & final report:** Stop and report immediately if any required toolchain dependency is unavailable at start. Otherwise take and report reversible defaults, stopping only for irreversible or out-of-bounds decisions. End with a structured report pairing each requirement above with the exact command run and observed output.
