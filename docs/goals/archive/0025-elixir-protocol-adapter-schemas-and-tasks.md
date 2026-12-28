# Goal 0025 — Elixir Protocol Adapter, Core Ecto Schemas, Tasks & GDD Receipt Authority

Status: archived; completed in [#416](https://github.com/wxxb789/symmetry/pull/416).

## Context & Purpose

With the TypeSpec **Protocol Contract** and **Error Catalog** established in Goal `0024`, the Elixir control plane (`control/`) still carries three layers of structural friction:
1. Transport parsing and error mapping are scattered across ~23 lenient `ContractRequest.decode_map/1` call sites, 11 error mappers producing ≥6 envelope shapes (including `Atom.to_string/1` and `inspect/1` leaks), and inline domain/DB queries inside `RunController` and `WorkroomChannel`.
2. Core execution tables (`tasks`, `workrooms`, `runs`, `execution_requests`, `leases`, `worktree_claims`) have no Ecto schemas (unlike `accounts/` and `archive/`), causing 4 duplicate UUID helpers and 3 divergent **Task** creation paths (`portal/workspace.ex`, `workrooms/messages.ex`, `pr_review/human_fallback.ex`).
3. GDD **Stage Intent** receipt settlement is split across `Runs.record_effect_receipt/3` (production), `Gdd.Intents.reconcile/4`, and `Gdd.settle_intent/4` (test-only bypass), forming a `Gdd ↔ Intents ↔ Runs` call cycle.

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Domain Glossary](../../GLOSSARY.md)
- [ADR-0001: TypeSpec as the Single Authoritative Protocol Seam](../adr/0001-typespec-protocol-seam.md)

**Prerequisite:** Goal `0024` accepted. (Independent of Go Goals `0027`–`0031`; may run in parallel with `0027`.)

## Intended Advance

1. **Single Compile-Time-Driven Elixir Protocol Adapter (`SymmetryControlWeb.Protocol` & `WireErrors`) & View-Ready Portal Payloads:** All HTTP controllers and Phoenix Channels dispatch through one compile-time-loaded manifest/schema adapter (`JSV.build!/2` precompiled roots, zero per-request schema compilation, deleting all `decode_map/1` escape hatches), `protocol_version` checking, response schema validation in `:test`, and one compile-time `WireErrors` catalog mapper guaranteeing HTTP and Channel errors share `{error, retry, detail?, context?}` (including structured `context.field_errors` for portal form errors) with zero `inspect/1` or uncatalogued atom leakage. Portal endpoints emit View-Ready projections (server-computed `allowed_actions` capability booleans/reasons, badges, and `state_version`) so the Solid 2.0 SPA stays stateless with zero client-side permission or workflow derivation.
2. **Core Ecto Schemas & Single `Tasks` Creation Seam:** Typed Ecto schemas cover `tasks`, `workrooms`, `runs`, `execution_requests`, `leases`, and `worktree_claims`, deleting the 4 duplicate UUID cast/dump helpers; all **Task** creation converges on `SymmetryControl.Tasks.create!/2` (`origin: :portal | :promotion | :trigger`).
3. **Single Production GDD Receipt Path:** `Gdd.Intents.record_receipt/3` becomes the sole **Stage Intent** settlement transition; `Runs` delegates to it, breaking the `Gdd ↔ Intents ↔ Runs` cycle, and the test-only `Gdd.settle_intent` path is removed so tests exercise the production interface.

## Material Scope, Constraints & Assumptions

- Keep `pr_review_requests` and `gdd_stage_intents` as separate state machines (do not force-merge them).
- Keep `Archive.SearchBackend` reserved per `docs/design/README.md` §2.
- All hand-written Elixir files remain `<= 1,000 LOC` and compile with `mix compile --warnings-as-errors`.
- Deepening `Execution.Fence`, `Worktrees.WriterLock`, and `Workrooms.Command` is intentionally separated into Goal `0026` to keep each PR cleanly verifiable.

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, verify against Goal `0024`'s accepted manifest format and confirm:
- exact Elixir manifest loading path (compile-time module attribute vs boot cache) and whether any portal-only endpoints need special streaming/multipart exemptions;
- exact error codes emitted for malformed UUID path parameters on `RunController` and channel join failures.

Expected completion evidence when activated:
- Zero `ContractRequest.decode_map` call sites remain in `control/lib/`;
- Router/Channel ⇔ `protocol-manifest.json` conformance tests and `:test`-mode response schema assertions pass;
- Uncatalogued domain error atoms fail unit tests instead of formatting via `inspect/1` or `Atom.to_string/1`;
- All GDD intent tests run through the production receipt seam (`Gdd.settle_intent` removed);
- `bun run .harness/check.ts --group control`, `--group contracts`, and `--group hygiene` pass green.
