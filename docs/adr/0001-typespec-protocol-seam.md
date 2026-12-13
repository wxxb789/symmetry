# TypeSpec as the Single Authoritative Protocol Seam

We adopt TypeSpec (`contracts/spec/*.tsp`) as the single human- and AI-authored source of truth for the Symmetry v2 wire protocol, replacing hand-maintained JSON Schema Draft 7 files and unschematized controller/client agreements, and upgrade all three runtime validators natively to **JSON Schema Draft 2020-12** (Elixir `jsv`, Go `santhosh-tekuri/jsonschema/v6`, TypeScript `Ajv2020`). Running `tsp compile` (plus a thin, deterministic TypeScript emitter on Bun) natively emits **OpenAPI 3.1**, **JSON Schema Draft 2020-12** documents (synced into `daemon/internal/contracts/schemas/`), a unified `protocol-manifest.json` covering both HTTP routes and Phoenix Channel events, an authoritative `errors.json` catalog with server-owned retry dispositions, and typed Go/TypeScript wire skeletons — with zero dialect-downgrade glue.

## Considered Options

- **Hand-written JSON Schema Draft 7 + custom `protocol.json`**: Zero compiler dependency, but repeats shared shapes (`RunFence`, `RoomEvent`, error envelopes) across dozens of verbose JSON files and lacks compile-time reference checks or standard OpenAPI tooling.
- **Hand-written OpenAPI 3.0 + AsyncAPI 3.0 YAML**: Standard ecosystem, but splits HTTP and realtime Channel contracts across two verbose YAML specifications whose shared types drift easily and are error-prone for AI agents to edit.
- **Protobuf + Buf + ConnectRPC**: Strong typing and breaking-change linting, but clashes with Phoenix Channels, browser JSON/WS transport, and Symmetry's strict raw-JSON wire scanner, requiring an invasive transport rewrite.
- **TypeSpec with a 2020-12 → Draft 7 downgrade layer**: Keeps Elixir's stalled `ex_json_schema 0.11.5` and Go's `jsonschema/v5`, but forces maintaining custom dialect-downgrade glue, blocks `unevaluatedProperties: false` for closed composed models, and preserves the `rewrite_codepoint_lengths` hack needed to work around `ex_json_schema`'s grapheme-vs-codepoint bug.

## Consequences

- `contracts/spec/*.tsp` is the only file an engineer or AI agent needs to read or edit to evolve the protocol; generated outputs under `contracts/generated/` and `daemon/internal/contracts/` are checked in and drift-gated in `.harness/`.
- Upgrading to Draft 2020-12 (`jsv` in Elixir, `santhosh-tekuri/jsonschema/v6` in Go, `Ajv2020` in TS) eliminates dialect-conversion glue, enables native `unevaluatedProperties: false` on composed TypeSpec models (`...RunFence`, `...RoomEvent`), and deletes the `ex_json_schema` Unicode code-point workaround in `control/lib/symmetry_control/contracts.ex`.
- Both sides drop all `decode_map` / lenient unschematized hot-path endpoints and converge on one `Error Catalog` and one `protocol_version` handshake.
- No backward-compatibility shims or multi-version projections are maintained during rapid v2 development; minor/breaking protocol changes update the TypeSpec source and re-emit both adapters in lockstep within a PR or via explicit protocol version mismatch rejection.
- This amends the "Wire Contracts" row in `docs/design/README.md` §2: TypeSpec becomes the canonical authoring source, runtime schemas upgrade cleanly from Draft 7 (`ex_json_schema` / `jsonschema/v5`) to **JSON Schema Draft 2020-12** (`jsv` / `jsonschema/v6` / `Ajv2020`) + **OpenAPI 3.1**, while keeping the strict raw-JSON wire scanner and shared cross-runtime fixture parity unchanged.
