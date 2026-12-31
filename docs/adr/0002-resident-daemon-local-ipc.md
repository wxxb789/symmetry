# Resident Single-Owner Daemon Over Owner-Only Local IPC

We converge `symmetryd` onto a single resident owner process (`symmetryd serve`) that exclusively owns the unified local `state.db` , active supervised runs, realtime WebSocket sessions, and the in-memory secret scrubbing registry. Runtime CLI subcommands (`workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) become thin clients talking to the resident daemon over an owner-only local IPC endpoint (`0600` Unix domain socket in a `0700` directory, or Windows Named Pipe created with `FILE_FLAG_FIRST_PIPE_INSTANCE | PIPE_REJECT_REMOTE_CLIENTS` and an explicit User SID SDDL denying `Everyone` and `Authenticated Users`) and fail closed with an actionable diagnostic when `symmetryd serve` is not running.

## Considered Options

- **Keep standalone multi-process subcommands with unified locks**: Retains ad-hoc CLI execution without a running daemon, but permanently preserves the AES-GCM `scrub_custody` cross-process file, seven OS file-lock namespaces, PID liveness probes, and five optional store interfaces on `workroom.Relay`—the primary source of recurring concurrency defects.
- **Opportunistic IPC with multi-process fallback**: Doubles the state-coordination surface by maintaining both IPC and cross-process lock paths simultaneously.

## Consequences

- Deletes `scrub_custody.go`, `scrub_custody_lock_*`, cross-process command/switch/evidence/relay lock namespaces, PID-based stale-lock probes, and `workroom.Relay`'s optional-interface fallbacks.
- Offline/bootstrap commands (`enroll`, `probe`, `recover`, `status`, `version`) remain usable without a running resident process.
- Cross-process state races collapse into in-process synchronization inside one process owning one SQLite database (`state.db`, absorbing `collector.db` at this cutover rather than earlier while multi-process subcommands still run, using WAL mode + `synchronous=FULL` + `busy_timeout=5000` + `_txlock=immediate` + a single-writer `MaxOpenConns=1` / multi-reader pool topology so collector writes never starve run stop receipts without weakening crash durability).
- Interactive hosts run `symmetryd serve` as an OS user service (`systemd --user` / `launchd` / Windows Service or foreground supervisor) so IDE-spawned thin clients like `mcp-proxy` connect reliably without silent multi-process fallback. Isolated `instance_kind = 'automation'` containers never mount a host IPC socket; each automation container runs its own container-local `symmetryd serve` as its entrypoint (or a container-private single-owner lifecycle).
- Windows Named Pipe security enforces `FILE_FLAG_FIRST_PIPE_INSTANCE` (blocking same-machine pipe squatting), `PIPE_REJECT_REMOTE_CLIENTS`, explicit current-user SID SDDL (never default/group-SID DACLs), and peer SID verification, gated in `--group daemon-windows`.

**Amendment ([ADR-0006](0006-pre-1-0-no-compatibility.md), 2026-12-30):** `state.db` is never migrated. The one-time `collector.db` absorption is removed; a `state.db` with an unknown schema fails closed and the operator deletes the state directory.
