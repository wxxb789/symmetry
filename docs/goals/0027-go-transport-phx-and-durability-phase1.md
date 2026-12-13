# Goal 0027 — Go Control Transport, Phoenix Session & Durability Phase 1

Status: provisional — refine before activation

## Context & Purpose

On the Go daemon side (`daemon/`), transport and wire knowledge leak across ~8 packages: request structs live in `cmd/symmetryd/`, `control.Client` accepts opaque `[]byte` payloads without pre-send schema validation, 3 separate HTTP clients and 3 schema validators duplicate TLS/loopback/header logic, 5 retry classifiers disagree on server error codes, and `workroom.Client` + `FleetClient` duplicate Phoenix V2 WebSocket framing (`[join_ref, ref, topic, event, payload]`, `vsn=2.0.0`, `base64url.bearer.phx.`). Meanwhile, three live daemon channel events (`run:chunk`, `run:turn_started`, `run:diff_update`) and `steer/unapplied` have server handlers with no Go producer, and local persistence splits across two SQLite databases (`state.db` + `collector.db`), 4 duplicate OS lock implementations, and pass-through wrappers (`gdd/journal.go`).

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Domain Glossary](../../GLOSSARY.md)
- [ADR-0001: TypeSpec as the Single Authoritative Protocol Seam](../adr/0001-typespec-protocol-seam.md)

**Prerequisite:** Goal `0024` accepted. (Independent of Elixir Goals `0025`–`0026`; may run in parallel with `0025`.)

## Intended Advance

1. **Single Typed `internal/control` Protocol Adapter & `ContractFakeControl`:** Consolidate all daemon↔Control HTTP traffic (`control/client.go`, `collector/http_uploader.go`, `cmd/symmetryd/mcp_proxy.go`) and schema validation into one deep `internal/control` module backed by Goal `0024`'s generated bindings, enforcing pre-send validation, pre-emission scrubbing at the seam, internal credential-class selection, `protocol_version` handshake, mandatory `runtime_epoch` on all run calls, and one `ProtocolError` with `Disposition()` (deleting all 5 ad-hoc retry classifiers). Introduce one contract-checked `ContractFakeControl` test adapter to replace ad-hoc `httptest.NewServer` fakes across daemon tests.
2. **Isolated Phoenix Realtime Transport (`internal/phx`):** Extract all Phoenix V2 framing, heartbeat, ref correlation, auth subprotocol, and backoff into `internal/phx` (`Session.Join`, `Channel.Push`, `Channel.Frames`), shrinking `FleetClient` to a thin consumer, stripping `sym_inst_` prefix checks from business logic, and wiring the missing daemon producers (`run:chunk`, `run:turn_started`, `run:diff_update`, `steer/unapplied`) onto the transport seam.
3. **Durability Phase 1 (Single SQLite & Unified `oslock`):** Merge `collector.db` tables into `state.db`, replace the 4 duplicate OS lock implementations with one `internal/oslock` package (`Blocking | NonBlocking`), and delete single-adapter pass-throughs (`gdd/journal.go` and misuse of `SetCursor` for non-collector toggles).

## Material Scope, Constraints & Assumptions

- Preserve fail-closed HTTPS outside loopback, redirect refusal, bounded response reads, and strict raw-JSON wire scanning.
- Preserve existing cross-process safety (`scrub_custody` and multi-process locks) until Goal `0030` completes the resident `serve` + 0600 local IPC cutover; do not break standalone CLI commands yet.
- Keep `go vet ./...` and `go test -race ./...` green on Linux and Windows (including Job Object / process-tree tests).

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, review Goal `0024`'s generated Go bindings and confirm:
- whether instance-token Phoenix socket multiplexing (`fleet:*` + `workroom:*` on one socket) ships in `0027` or remains single-topic per session until `0030`;
- exact SQLite migration / fresh-schema handling when folding `collector.db` tables into `state.db` (clean break acceptable per v2 rapid-dev mode).

Expected completion evidence when activated:
- Single HTTP client, single compiled Draft 2020-12 validator, and single `ProtocolError.Disposition()` across all of `daemon/`;
- Zero Phoenix V2 5-tuple framing or `base64url.bearer.phx.` references outside `internal/phx`;
- All daemon request payloads pass pre-send Draft 2020-12 validation and tests run against `ContractFakeControl`;
- Single `state.db` (zero `collector.db` creation) and single `internal/oslock`;
- `bun run .harness/check.ts --group daemon`, `--group contracts`, and `--group hygiene` pass green.
