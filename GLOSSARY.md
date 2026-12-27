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
The authority check that binds a mutation to the current **Run**, its incarnation, its lease, and its credential-proven **Instance**.
_Avoid_: Lease check, run lock, fence token

**Writer Lock**:
The exclusive right of an admitted writer **Run** to mutate a physical **Worktree**. Reply, Run end, and lease expiry do not release it; release requires an immutable stop fact for that Run.
_Avoid_: File lock, checkout lock, worktree claim

**Stop Proof**:
OS-verified confirmation (`WaitStopped` via Windows Job Objects or POSIX process-group sweep) that a supervised CLI process tree has terminated with zero surviving descendants.
_Avoid_: Exit code, turn completion, WaitTurn

**Room Command**:
An idempotent user or system mutation against a **Workroom** or **Task**, keyed by `client_command_id` and canonical request digest, persisting an exact replay response and publishing notifications only after PostgreSQL commit.
_Avoid_: Room action, mutation handler

## Harnesses, Sync & Collection

**Harness**:
An external coding-agent CLI supervised by `symmetryd` (such as `claude_code`, `codex`, `copilot`, `omp`, `pi`, `omo`, `opencode`, `dsh`, `antigravity`), encapsulated behind one **Harness Adapter**.
_Avoid_: Provider, coding tool, backend CLI

**Harness Adapter**:
The single daemon module encapsulating everything specific to one **Harness**: probing, honest capability reporting, supervised turn session execution, managed config projection, switch seeding, and transcript decoding.
_Avoid_: CLI wrapper, driver, launcher

**Harness Bundle**:
An immutable, content-addressed revision of team-approved skills, rules, and MCP definitions projected into Symmetry-owned directories or per-run flags without unattended overwrites of mixed user files.
_Avoid_: Config bundle, dotfiles sync

**Supervised Run**:
The daemon's supervision of the single process tree of a **Run** that starts. It is not a second Run identity or a native session. See [owner decisions D1 and D9 (2026-12-25)](docs/adr/0005-control-daemon-execution-lifecycle.md).
_Avoid_: Relaunch of a Run, native session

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
