# Goal 0030 — Resident `symmetryd serve`, Unified `state.db` & Owner-Only Local IPC

Status: archived; completed in [#420](https://github.com/wxxb789/symmetry/pull/420).

## Context & Purpose

Even after unifying transport (`0027`), supervision/adapters (`0028`), and collector decoding (`0029`), `symmetryd` still allows runtime subcommands (`launch`, `workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) to boot independent OS processes that coordinate via an encrypted AES-GCM `scrub_custody` file, 7 OS lock namespaces, PID liveness checks, and 5 optional store interfaces on `workroom.Relay`. Cross-process state sharing has been the single biggest source of concurrency bugs and defensive boilerplate in the daemon.

This goal completes the daemon's single-owner architecture deepening by making `symmetryd serve` the single **Resident Daemon** process owning the unified `state.db` (absorbing `collector.db` here so multi-process SQLite contention never occurs), active **Supervised Runs**, realtime `internal/phx` sessions, collector loops, and the in-memory secret scrubbing registry behind an owner-only local IPC endpoint (`0600` Unix domain socket / Windows Named Pipe with strict User SID SDDL + anti-squatting flags).

Governing documents:
- [Core Design — Architecture Deepening & Protocol Seam](../design/architecture-refactor-v2.md)
- [Architecture & Auth](../design/architecture-and-auth.md)
- [Domain Glossary](../../GLOSSARY.md)
- [ADR-0002: Resident Single-Owner Daemon Over Owner-Only Local IPC](../adr/0002-resident-daemon-local-ipc.md)

**Prerequisite:** Goal `0029` accepted.

## Intended Advance

1. **Single Resident Process Owner (`symmetryd serve`) & Unified `state.db`:** `symmetryd serve` acquires a single instance-level resident lock on `state.db`, absorbs `collector.db` tables into `state.db` (configured with WAL + `synchronous=FULL` + `busy_timeout=5000` + `_txlock=immediate` + single-writer `MaxOpenConns=1` / multi-reader pool topology so collector batches never starve run stop-receipt persistence without weakening crash durability), and exclusively owns all active **Supervised Runs**, `internal/phx` connections, collector scheduling, harness apply serialization, and the in-memory team-secret scrubbing registry.
2. **Owner-Only Local IPC (`0600` UDS / Hardened Windows Named Pipe):** Expose a lean, typed local IPC interface over Unix domain socket (`0600` inside `0700` runtime dir) on Linux/macOS and Windows Named Pipe created with `FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS` plus explicit current-user SID SDDL (denying `Everyone` and `Authenticated Users`, with peer SID check). Runtime subcommands (`launch`, `workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) become thin IPC clients that fail closed with a clear actionable message when `symmetryd serve` is not running; offline/bootstrap subcommands (`enroll`, `probe`, `recover`, `status`, `version`) remain functional offline.
3. **Delete Cross-Process Coordination Machinery:** Remove `scrub_custody.go`, `scrub_custody_lock_*`, cross-process lock namespaces (`relay-import-locks`, `worktree-evidence-locks`, `switch-exec-locks`, `command-exec-locks`, `merge-apply-locks`), PID stale-lock probes, and `workroom.Relay`'s 5 optional store interfaces and in-memory fallback locks.

## Material Scope, Constraints & Assumptions

- **Security & container execution topology:** External automation PR review containers (`instance_kind = 'automation'`) must never mount or gain access to a member's local IPC socket/pipe (`architecture-and-auth.md` §3.4); each automation container runs its own container-local `symmetryd serve` as its entrypoint (verified in `--group containers`). Interactive developer hosts run `symmetryd serve` via OS user service supervision (`systemd --user` / `launchd` / Windows Service or foreground supervisor) so IDE-spawned `mcp-proxy` connects reliably.
- **No multi-process fallback mode:** Clean cutover per ADR-0002 — do not maintain a dual IPC + cross-process-lock fallback path.
- **Documentation & E2E parity:** Update operator runbooks (`docs/runbooks/symmetryd-onboarding.md`) and `e2e/` container tests where CLI subcommands assume standalone execution without `symmetryd serve`.

## Provisional Basis for Acceptance (Refine Before Activation)

Before activating this goal, review Goals `0027`–`0029` and confirm:
- exact local IPC framing (newline-delimited JSON-RPC or HTTP-over-UDS/Named-Pipe) and streaming behavior for `mcp-proxy` stdio forwarding and `launch` live output;
- graceful shutdown behavior when `symmetryd serve` receives `SIGTERM` while a **Supervised Run** is active (clean `WaitStopped` + durable terminal receipt persistence before exit).

Expected completion evidence when activated:
- `scrub_custody.go`, `scrub_custody_lock_*`, `collector.db`, and all deleted cross-process lock namespaces/optional Relay interfaces no longer exist in `daemon/`;
- Unix socket (`0600` in `0700` dir) and Windows Named Pipe (`FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS`, explicit User SID SDDL, duplicate-pipe squatting rejection) tests pass on Linux and `--group daemon-windows`;
- End-to-end tests prove concurrent `launch` + `collect` + `mcp-proxy` + `workroom` calls through one running `symmetryd serve` with live in-memory secret scrubbing, zero `SQLITE_BUSY` starvation under collector load, container-local automation `serve` topology, and clean `SIGTERM` shutdown;
- `bun run .harness/check.ts` passes across `daemon`, `daemon-windows` (Windows CI), `containers` (E2E J1–J6), and `hygiene`.
