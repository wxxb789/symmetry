# Symmetry Domain Glossary

Symmetry is an engineering-work control plane pairing a central Elixir/Phoenix server (`control/`) with per-member or dedicated-automation Go daemons (`daemon/`) over a versioned TypeSpec contract seam (`contracts/`).

## Protocol & Seam

**Protocol Contract**:
The single authoritative TypeSpec definition (`contracts/spec/*.tsp`) of every HTTP operation, realtime channel topic/event, credential class, payload shape, and wire error code shared across server, daemon, and frontend.
_Avoid_: API spec, ad-hoc schema, payload doc

**Protocol Manifest**:
The machine-readable operation and error catalog compiled from the **Protocol Contract** (`contracts/generated/protocol-manifest.json`), driving server route/channel conformance and daemon client bindings.
_Avoid_: Route table, endpoint list

**Error Catalog**:
The closed set of machine-readable wire error codes paired with HTTP status and server-owned retry disposition (`never`, `after_refresh`, `backoff`, `reconcile`) declared in the **Protocol Contract**.
_Avoid_: Error mapper, status mapping

## Authority & Execution

**Instance**:
One enrolled machine-local `symmetryd` installation holding a durable **Instance Token**, owning local **Worktree** registrations, **Harness** discovery, and supervised runs.
_Avoid_: Agent node, worker host, daemon client

**Worktree**:
One physical Git working tree on an **Instance**, identified durably by host filesystem identity (`--git-dir` device/inode or Windows volume/file-id), never by pathname alone.
_Avoid_: Repo checkout, workspace folder

**Task**:
A durable, collaborative engineering work item inside a project, owning a **Workroom**, contract revision, driver assignment, and execution mode (`interactive`, `gdd`, `trigger`).
_Avoid_: Ticket, issue, goal

**Workroom**:
The ordered, durable collaboration stream bound to a **Task** (or standalone room before promotion), projecting contiguous `room_seq` events, **Sequence Tombstones**, threads, and live turn activity.
_Avoid_: Chat room, thread channel

**Execution Request**:
A durable unit of work queued against a **Task** or **Workroom**. A failed or expired **Run** does not automatically requeue its request.
_Avoid_: Job, command request

**Run**:
One admitted execution attempt of an **Execution Request** on one **Instance**, with at most one supervised process-tree incarnation. A Run may end without starting; a new attempt always has a new Run. An interactive Run covers one turn, not the native session. See [owner decisions D1 and D9 (2026-12-25)](docs/adr/0005-control-daemon-execution-lifecycle.md).
_Avoid_: Process, invocation, session

**Run Fence**:
The authority check that binds a mutation to the current **Run**, its incarnation, its lease, and its credential-proven **Instance**. Callers enter it through a **Lock Profile**.
_Avoid_: Lease check, run lock, fence token

**Lock Profile**:
A named **Run Fence** entry point (`SymmetryControl.Execution.Fence`) that locks exactly the rows one kind of Run operation needs, in the one canonical lock order, verifies them, and returns the locked chain for the rest of the transaction.
_Avoid_: Lock helper, lock sequence

**Run End**:
The single committed terminal transition of a **Run**, caused by settlement, expiry, switch stop, or forfeiture (`SymmetryControl.Execution.RunEnd`). It projects the **Execution Request** and closes turn receipts and approvals; it is not a **Stop Fact** and never releases the **Writer Lock**.
_Avoid_: Run completion, terminal write

**Stop Request**:
Control asking a Run that has not ended to stop (Pause & Take Over or **Agent Switch**): the Run becomes `stopping`, an abort command is queued, and pending approvals expire. It proves nothing about the process.
_Avoid_: Kill, abort proof

**Writer Lock**:
The exclusive right of an admitted writer **Run** to mutate a physical **Worktree**. Reply, **Run End**, and lease expiry do not release it; release requires an immutable **Stop Fact** for that Run.
_Avoid_: File lock, checkout lock, worktree claim

**Occupancy**:
The physical writer hold on one (Instance, Worktree): the **Writer Lock** claim plus the **Stop Facts** that release it, owned by `SymmetryControl.Worktrees.Occupancy`.
_Avoid_: Worktree claim table, lock state

**Stop Fact**:
An append-only record that ends a Run's claim on a **Worktree**: a `WaitStopped` **Stop Proof**, a **NoLaunchStop**, or an administrative stop written by instance forfeiture. Only `WaitStopped` is OS evidence and only it satisfies **Agent Switch** I4.
_Avoid_: Release record, stop row

**NoLaunchStop**:
Control's verified record that an admitted writer Run never started a process tree. It may release matching **Occupancy** but is not a **Stop Proof**.
_Avoid_: Empty stop proof, prelaunch release

**Stranded Writer**:
A writer launch with no live owner and no **Stop Fact**. The daemon cannot prove its process tree gone, so the **Writer Lock** stays held until an operator forfeits the instance and resets the daemon state.
_Avoid_: Stale lock, orphaned claim

**Stop Proof**:
OS-verified confirmation (`WaitStopped` via Windows Job Objects or POSIX process-group sweep) that a supervised CLI process tree has terminated with zero surviving descendants.
_Avoid_: Exit code, turn completion, WaitTurn

**Room Command**:
An idempotent user or system mutation against a **Workroom** or **Task**, keyed by `client_command_id` and canonical request digest, persisting an exact replay response and publishing notifications only after PostgreSQL commit. In the browser a retry reuses the original id and payload, and the **Command Fence** is read once from the room projection when the command is built.
_Avoid_: Room action, mutation handler

**Command Fence**:
The expected driver user, driver revision, or mode generation a **Room Command** carries so Control can reject it against a newer projection.
_Avoid_: Version check, optimistic token

**LiveWorkroom**:
The browser's single handle on one **Workroom**: a read-only projection plus operator intents and history paging, reached through a room transport with a Phoenix adapter and a fixture adapter.
_Avoid_: Workroom source, channel wrapper

## Harnesses, Sync & Collection

**Harness**:
An external coding-agent CLI supervised by `symmetryd` (such as `claude_code`, `codex`, `copilot`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`), encapsulated behind one **Harness Adapter**.
_Avoid_: Provider, coding tool, backend CLI

**Harness Adapter**:
The single daemon module encapsulating everything specific to one **Harness**: probing, honest capability reporting, **Launch Plan** inputs (read-only restriction, seed binding, stream decoding), managed config projection, switch seeding, and transcript decoding. It never starts or supervises a process.
_Avoid_: CLI wrapper, driver, launcher

**Launch Plan**:
The harness package's verdict on one turn command (trusted executable, read-only admission, seed-bound argv, steer mode, stream decoding), produced before the turn and executed only by the **Supervised Run**.
_Avoid_: Invocation tuple, argv builder

**Harness Bundle**:
An immutable, content-addressed revision of team-approved skills, rules, and MCP definitions projected into Symmetry-owned directories or per-run flags without unattended overwrites of mixed user files.
_Avoid_: Config bundle, dotfiles sync

**Supervised Run**:
The daemon's supervision of the single process tree of a **Run** that starts, owned by `daemon/internal/execution`: lease renewal, **Stop Proof** journaled before **Writer Lock** release, NoLaunchStop for a Run that never started, and exactly one terminal. It is not a second Run identity or a native session. See [owner decisions D1 and D9 (2026-12-25)](docs/adr/0005-control-daemon-execution-lifecycle.md).
_Avoid_: Relaunch of a Run, native session

**Outbox**:
The daemon's durable, sequence-ordered queue of scrubbed receipts (`daemon/internal/outbox`), journaled before the first send and retired only after Control's disposition is settled locally; immediate send and background drain share one path.
_Avoid_: Retry queue, replay runner

**Record Decoder**:
A pure, record-scoped parser inside a **Harness Adapter** that translates native CLI transcript records into turn drafts while leaving file scanning, byte offsets, digests, and partial-ACK checkpointing to the collector engine.
_Avoid_: Collector provider, log scraper

## Collaboration, Privacy & Automation

**Agent Switch**:
Mid-task transition from one **Harness** to another in the same physical **Worktree**, gated on **Stop Proof** before seeding via `ccc` or Constructed Context and emitting a four-stage fidelity receipt.
_Avoid_: Model swap, CLI handoff

**Snapshot Relay**:
Consented physical transfer of uncommitted **Worktree** state between **Instances**, scanning an immutable staged `candidate_oid` before consent and reserving the destination before mutating files.
_Avoid_: Patch sync, dirty copy

**Sequence Tombstone**:
A content-free placeholder at a quarantined `room_seq` preserving contiguous replay while physically clearing sensitive payload data and incrementing `redaction_version`.
_Avoid_: Deleted event, redacted message

**Stage Intent**:
A durable, `mode_generation`-fenced external-effect record (`gdd_stage_intents`) binding a GDD stage (`implement`, `simplify`, `review`, `gates`, `publish`) to an exact immutable Git commit OID and frozen check/bundle digests.
_Avoid_: Effect record, GDD job

**Resident Daemon**:
The single long-lived `symmetryd serve` process owning the local `state.db`, active **Supervised Runs**, realtime transport sessions, and in-memory scrub registry, exposed to local CLI subcommands over an owner-only (`0600` / Windows owner DACL) IPC socket.
_Avoid_: Background worker, daemon CLI
