# Goal 0030 — Resident `symmetryd serve` Owner & Owner-Only 0600 Local IPC Cutover

Status: provisional — refine before activation

## Context & Purpose

Even after unifying transport (`0027`), supervision/adapters (`0028`), and collector decoding (`0029`), `symmetryd` still allows runtime subcommands (`launch`, `workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) to boot independent OS processes that coordinate via an encrypted AES-GCM `scrub_custody` file, 7 OS lock namespaces, PID liveness checks, and 5 optional store interfaces on `workroom.Relay`. Cross-process state sharing has been the single biggest source of concurrency bugs and defensive boilerplate in the daemon.

This final goal completes the architecture deepening series by making `symmetryd serve` the single **Resident Daemon** process owning `state.db`, active **Supervised Runs**, realtime `internal/phx` sessions, collector loops, and the in-memory secret scrubbing registry behind an owner-only local IPC endpoint (`0600` Unix domain socket / Windows Named Pipe with owner DACL).

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Architecture & Auth](../design/architecture-and-auth.md)
- [Domain Glossary](../../GLOSSARY.md)
- [ADR-0002: Resident Single-Owner Daemon Over Owner-Only Local IPC](../adr/0002-resident-daemon-local-ipc.md)

**Prerequisite:** Goal `0029` accepted.

## Intended Advance

1. **Single Resident Process Owner (`symmetryd serve`):** `symmetryd serve` acquires a single instance-level resident lock on `state.db` and exclusively owns all active **Supervised Runs**, `internal/phx` connections, collector scheduling, harness apply serialization, and the in-memory team-secret scrubbing registry.
2. **Owner-Only Local IPC (`0600` / Windows Owner DACL):** Expose a lean, typed local IPC interface over Unix domain socket (`0600` inside `0700` runtime dir) on Linux/macOS and owner-restricted Named Pipe on Windows. Runtime subcommands (`launch`, `workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) become thin IPC clients that fail closed with a clear actionable message when `symmetryd serve` is not running; offline/bootstrap subcommands (`enroll`, `probe`, `recover`, `status`, `version`) remain functional offline.
3. **Delete Cross-Process Coordination Machinery:** Remove `scrub_custody.go`, `scrub_custody_lock_*`, cross-process lock namespaces (`relay-import-locks`, `worktree-evidence-locks`, `switch-exec-locks`, `command-exec-locks`, `merge-apply-locks`), PID stale-lock probes, and `workroom.Relay`'s 5 optional store interfaces and in-memory fallback locks.

## Material Scope, Constraints & Assumptions

- **Security invariant preserved:** External automation PR review containers (`instance_kind = 'automation'`) must never mount or gain access to a member's local IPC socket/pipe (`architecture-and-auth.md` §3.4).
- **No multi-process fallback mode:** Clean cutover per ADR-0002 — do not maintain a dual IPC + cross-process-lock fallback path.
- **Documentation & E2E parity:** Update operator runbooks (`docs/runbooks/symmetryd-onboarding.md`) and `e2e/` container tests where CLI subcommands assume standalone execution without `symmetryd serve`.

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, review Goals `0027`–`0029` and confirm:
- exact local IPC framing (newline-delimited JSON-RPC or HTTP-over-UDS/Named-Pipe) and streaming behavior for `mcp-proxy` stdio forwarding and `launch` live output;
- graceful shutdown behavior when `symmetryd serve` receives `SIGTERM` while a **Supervised Run** is active (clean `WaitStopped` + durable terminal receipt persistence before exit).

Expected completion evidence when activated:
- `scrub_custody.go`, `scrub_custody_lock_*`, and all deleted cross-process lock namespaces/optional Relay interfaces no longer exist in `daemon/`;
- Unix socket (`0600`) and Windows Named Pipe (owner DACL) permission tests verify non-owner rejection and fail-closed offline behavior;
- End-to-end tests prove concurrent `launch` + `collect` + `mcp-proxy` + `workroom` calls through one running `symmetryd serve` with live in-memory secret scrubbing and clean `SIGTERM` shutdown;
- `bun run .harness/check.ts` passes across `daemon`, `daemon-windows` (Windows CI), `containers` (E2E J1–J6), and `hygiene`.
