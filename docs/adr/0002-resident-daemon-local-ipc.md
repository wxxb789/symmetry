# Resident Single-Owner Daemon Over Owner-Only Local IPC

We converge `symmetryd` onto a single resident owner process (`symmetryd serve`) that exclusively owns the unified local `state.db`, active supervised runs, realtime WebSocket sessions, and the in-memory secret scrubbing registry. Runtime CLI subcommands (`launch`, `workroom`, `collect`, `gdd`, `harness apply`, `mcp-proxy`) become thin clients talking to the resident daemon over an owner-only local IPC endpoint (`0600` Unix domain socket or Windows Named Pipe with owner DACL) and fail closed when `symmetryd serve` is not running.

## Considered Options

- **Keep standalone multi-process subcommands with unified locks**: Retains ad-hoc CLI execution without a running daemon, but permanently preserves the AES-GCM `scrub_custody` cross-process file, seven OS file-lock namespaces, PID liveness probes, and five optional store interfaces on `workroom.Relay`—the primary source of recurring concurrency defects.
- **Opportunistic IPC with multi-process fallback**: Doubles the state-coordination surface by maintaining both IPC and cross-process lock paths simultaneously.

## Consequences

- Deletes `scrub_custody.go`, `scrub_custody_lock_*`, cross-process command/switch/evidence/relay lock namespaces, PID-based stale-lock probes, and `workroom.Relay`'s optional-interface fallbacks.
- Offline/bootstrap commands (`enroll`, `probe`, `recover`, `status`, `version`) remain usable without a running resident process.
- Cross-process state races collapse into in-process synchronization inside one process owning one SQLite database (`state.db`, absorbing `collector.db`).
