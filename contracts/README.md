# Symmetry v2 Wire Contracts

`contracts/v2/*.schema.json` is the only binding protocol for Symmetry v2. Every
document declares **JSON Schema Draft 7** (`"$schema": "http://json-schema.org/draft-07/schema#"`)
and is enforced identically by Elixir (`ex_json_schema`), Go
(`santhosh-tekuri/jsonschema/v5`) and TypeScript (`valibot`, checked against the
canonical documents). The retired v1 schemas, Effect codegen and generated bundle
live only in [../docs/design/v1-archive/](../docs/design/v1-archive/README.md).

## Layout

| Path | Purpose |
| --- | --- |
| `contracts/v2/*.schema.json` | Canonical Draft 7 envelopes: auth, enrollment, room events, archive turns, run commands, terminal transitions, receipts, relay |
| `contracts/v2/fixtures/raw/{valid,invalid}` | Shared raw-wire corpus for the strict scanner |
| `contracts/v2/fixtures/schema/<schema>/{valid,invalid}` | Shared Draft 7 verdict corpus |
| `contracts/ts/` | Scanner, typed envelopes and corpus loaders used by the frontend and contract tests |
| `daemon/internal/contracts/schemas/` | Byte-identical Go copy generated from `contracts/v2` |
| `control/lib/symmetry_control/contracts/raw_json.ex` | Elixir raw-wire scanner |

## Enforcement Pipeline

Every JSON protocol boundary runs the same three steps before any business code:

1. **Bounded read**: at most 1 MiB of raw bytes (`400`/`413` before decoding).
2. **Strict raw scan**: reject invalid UTF-8, duplicate object members at any depth,
   bare integers outside `±(2^53 − 1)`, numbers outside the finite double range,
   nesting above 256 containers, and trailing data. A failure returns
   `400 malformed_wire_json` with the scanner code.
3. **Draft 7 validation**: decode once, then validate against the named schema; an
   unknown field, wrong version or out-of-range value returns
   `400 malformed_wire_json` with `code: schema_invalid`.

`/api/v1/*` never reaches the parser: the ingress plug answers `410 protocol_retired`
for every method, path, `Accept` header and malformed body.

## Generating And Checking Parity

```sh
bun run contracts/scripts/generate.ts           # copy contracts/v2 into the Go module tree
bun run contracts/scripts/generate.ts --check   # fail on drift
pnpm contracts:check                           # scan/validate the shared corpus in TS, Go and Elixir
pnpm --filter @symmetry/frontend build         # browser bundle, including the scanned HTTP client
```

`contracts/scripts/contracts.test.ts` refuses to pass when the Go copies drift, when a
raw fixture classifies differently, when a schema fixture validates differently, or when
the typed TypeScript envelopes disagree with canonical Draft 7 on minima, property caps
or array uniqueness.

## Change Rules

- A wire change edits the canonical schema and adds one valid and one invalid fixture;
  regeneration updates the Go copy, and all three runtime checks must pass.
- Never relax the raw scan to make a decoder accept a payload; fix the producer.
- Schema-level bounds and PostgreSQL column types must agree (for example long archive
  text and memory bodies are `text`, not `varchar(255)`).
