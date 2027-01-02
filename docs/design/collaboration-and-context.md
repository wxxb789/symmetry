# Multi-Agent Collaboration, Context, Relay & Agent Switching

Status: **normative v2 target specification**; companion to [README.md](README.md) and [architecture-and-auth.md](architecture-and-auth.md).
Synthesizes **Raft** (attribution, `room_seq` held-draft, constructed context), **Todos** (side-panel state separation), and **Paseo / Orca + local `ccc`** (same-worktree cross-harness switching), with hard physical worktree locks, durable stop proof, and epoch-bounded wakeup invariants.

**Owner amendment (2026-12-25):** [Execution lifecycle decisions D0–D9](../adr/0005-control-daemon-execution-lifecycle.md).
The lifecycle clauses below are targets; the staged rollout is recorded in the [goal queue](../goals/README.md#execution-lifecycle-queue).

---

## 1. Unified Room Event Stream, Threads & Driver Seat

1. **Single Monotonic `room_events` Stream (`workrooms.room_seq`)**: Every durable change in a Workroom—human/agent message, thread summary, plan update, contract revision, driver transfer, relay state, approval request/resolution, or switch receipt—commits as one ordered `room_events(workroom_id, seq)` row under `SELECT ... FOR UPDATE` on `workrooms`. Ad-hoc rooms (`task_id = NULL`) promote transactionally via `PromoteWorkroomToTask` (creating `tasks` + initial `task_contract_revisions` and setting `workrooms.task_id` in one transaction without resetting `room_seq`).
2. **Scoped Threads (`threads` + `thread_subscriptions`)**: Any room message can open a Thread.
   - **Notification vs. Explicit-Mention-Only Thread Wakeup**: `thread_subscriptions` delivers UI inbox notifications to human followers; **followers and `default_agent_profile` are never implicit wakeup paths inside a Thread**. In a Thread (`thread_id IS NOT NULL`), unmentioned posts set `T_0 = ∅` (evaluated *before* parent-room default targeting); agents run in a Thread **only** when explicitly `@mentioned` under the parent room's epoch hop budget.
   - **Explicit Summarize-Back**: `Promote Summary to Workroom` appends one `room_events(kind = 'thread_summary')` turn into the parent timeline.
3. **Equal Humans + Compare-and-Set Driver Seat**:
   - Every authenticated team member can view any Workroom, post collaborative messages/threads, and `@mention` read-only reviewers.
   - Destructive or exclusive host mutations (**Bind Worktree**, **Switch Agent**, **Start/Pause/Resume GDD**, **Approve Native Tool Prompt**, **Pull Worktree Relay**) require the current **`tasks.driver_user_id`** (or an explicit **Take Driver** CAS transition).
   - **Take Driver (`POST /api/v2/tasks/:id/driver`)**: Requires `{expected_driver_user_id, expected_driver_revision}` under row lock, increments `driver_revision`, and appends an auditable `room_events(kind = 'driver_changed')` receipt. Viewing a shared URL or `Phoenix.Presence` join **never** implicitly transfers driver authority, and stale tabs with an old `driver_revision` fail `409 driver_revision_mismatch`.
4. **Native CLI Permission Prompts (`approval_requests`)**:
   - When a supervised CLI raises an interactive tool/command approval prompt (`approval_bridge: true`), `symmetryd` records a pending `approval_requests(id, run_id, turn_id, status = 'pending')` row and emits `room_events(kind = 'approval_state')`.
   - Approval/rejection binds to `(approval_request_id, run_id, turn_id)` from the current `driver_user_id`. Switching agents, aborting the run, or lease expiry automatically transitions pending requests to `'expired'`. In unattended `gdd` / `trigger` modes, unexpected interactive approval prompts **fail closed** into a visible `'waiting_for_human'` state rather than auto-approving.

---

## 2. Server-Derived Attribution Envelope

Every `room_events` message stores server-authenticated author identity (`author_kind`, `author_user_id`, `author_agent_profile`, `relayed_from_user_id`). Attribution and `@mention` targets are extracted on the server **only** from top-level unquoted, non-code-fenced tokens—never from fenced code blocks, inline code, quoted PR text, or agent-supplied metadata strings. These defenses target accidental triggers among good-faith teammates ([Principle 1 — Benign-Teammate Trust Model](README.md#enduring-design-principles)), not hostile members.

When projecting non-self turns into harness `X`, `symmetryd` formats each turn inside a deterministic XML envelope (escaping any literal `<room-turn` or `</room-turn>` inside `body` to `&lt;room-turn`):

```xml
<room-turn seq="42" author="human:alice@team.com" ts="2026-12-09T14:02:11Z">
Please extract JWKS claim policy into `EntraVerifier` and keep `Req.Test` injectable.
</room-turn>

<room-turn seq="43" author="agent:claude-opus (claude_code)" mode="writer" head="a1b2c3d" ts="2026-12-09T14:03:05Z">
Updated `control/lib/symmetry_control/accounts/entra_verifier.ex`.
</room-turn>

<room-turn seq="44" author="human:bob@team.com" relay="in-place-from:alice@team.com" driver="true" ts="2026-12-09T14:05:19Z">
@codex Taking driver from Alice—keep Claude's dirty edits and add group-overage fail-closed tests.
</room-turn>
```

---

## 3. Epoch-Bounded Loop Prevention & Physical Worktree Locking

### 3.1 Root-Cause Epochs & Atomic `max_agent_hops` Model
To prevent infinite agent ping-pong, race double-spawns, and credit theft across human turns:

1. **Human Epoch vs. Automation Epoch**:
   - **Only an authenticated human post** (`PostHumanMessage`) starts a new human epoch: `epoch_id += 1`, `epoch_kind = 'human'`, `agent_hops_remaining = max_agent_hops` (default `3`, configurable `0..8`).
   - **Webhook / Cron / System triggers** start a separate `epoch_kind = 'automation'` with `agent_hops_remaining = 0` (a GDD Start is a driver grant that sets the generation's hop budget; [ADR-0007](../adr/0007-teamwork-core-and-automation-plugins.md))—automation posts **never** reset a human hop counter or masquerade as human input.
2. **Initial Targets vs. Hop Budget**:
   - On `PostHumanMessage` at `seq = S`, Control computes the sorted, deduplicated set of initial targets `T_0`: explicit unquoted `@mentions`; else if `thread_id IS NULL` and `[discuss]` human-only mode is off, `[default_agent_profile]` (`|T_0| = 1` even when `max_agent_hops == 0`!; inside Threads `thread_id IS NOT NULL`, unmentioned messages always yield `T_0 = ∅`).
   - **Single Durable Disposition (`wake` XOR `steer`—Never Both)**: Inside the **same PostgreSQL transaction** as the message, each target `p in T_0` receives **exactly one** durable disposition (consuming **zero** agent-to-agent hops):
     - **`disposition = 'steer'`** if `p` already has an active running turn in this Workroom whose probed `steer_mode == 'native_mid_turn'`: Control inserts **only** `run_commands(kind = 'steer', covered_room_seq = S)` on that active run (and records a non-runnable `execution_requests(disposition = 'steer')` tracker—**never** concurrently enqueueing a second runnable `wake`). `symmetryd` persists steer application/non-application receipts in local SQLite and replays them idempotently on reconnect. Control converts that tracker (`disposition: 'steer' -> 'wake'`, `reconcile_attempt = 0`) **only on definitive non-application proof** from `symmetryd` (`AckSteerNotApplied`, e.g., active turn already settled/aborted before the steer command reached the harness). If the turn ends with steer receipt status still unknown (missing ACK / crash after dispatch), Control transitions the tracker to **`disposition = 'steer_unknown'`** (surfaced visibly in the Workroom for human confirmation) rather than blindly issuing a duplicate `wake`.
     - **`disposition = 'wake'`** otherwise (target idle, or `steer_mode != 'native_mid_turn'`): Control inserts one runnable `execution_requests(disposition = 'wake', reconcile_attempt = 0)` queued behind any active turn.
3. **Agent-to-Agent Hops (Row-Locked & Epoch-Pinned)**:
   - When an agent run belonging to `run.epoch_id` publishes at `seq = S'`, Control locks `workrooms FOR UPDATE`:
     - If `run.epoch_id != workroom.epoch_id` (a newer human message already started a new epoch), the older agent reply **cannot spend the new epoch's hop credits** and enqueues zero agent wakeups.
     - Otherwise, deduplicated valid `@mentions` (excluding self) are sorted deterministically; for each target while `agent_hops_remaining > 0`, Control decrements `agent_hops_remaining -= 1` and inserts `execution_requests` (`UNIQUE(workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt)`). When `agent_hops_remaining == 0`, Control appends a `system_notice` (`Agent hop budget exhausted — waiting for human`) and enqueues nothing.
4. **Root-Bound Reconcile; No Automatic Physical Retry (D3)**: Held-Draft reconciliation still binds to `root_request_id` with at most `max_reconcile_attempts = 2` across the root logical turn and then holds for a human if still stale. A failed, expired, or forfeited Run ends its request in `held_for_human`; it does not requeue it. The `max_physical_attempts = 2` generation bound remains a persisted constraint, not permission to retry.
5. **`NO_REPLY` After Tool Side Effects**:
   - If a `:readonly` run emits trimmed `NO_REPLY` with zero state changes, Control settles silently (`room_seq` unchanged, zero downstream wakeups), removing `(run_id, turn_id)` from the room's authoritative `active_turns` set—returned on **every** `workroom:<id>` join response, **including warm delta replay with `events: []`** (`frontend-solid2-ui-dx.md` §4.1)—so reconnecting clients immediately drop tentative buffers for silent completions.
   - If a `:writer` run executed mutating tools or altered Git working-tree state (`pre_turn_status != post_turn_status` or commits created) and then outputs `NO_REPLY`, silence is **not** accepted as a no-op: Control records a visible compact receipt (`[System] codex modified 2 files without prose comment`) so mutations are never hidden.

### 3.2 Physical Worktree Identity & Mutual Exclusion (`(instance_id, worktree_id)`)
Locking `workrooms.active_writer_run_id` or hashing a caller-supplied subdirectory path fails when two rooms attach to subdirectories or symlink aliases of the same checkout, or when a warm CLI process remains alive after `WaitTurn`. Symmetry v2 locks the **canonical physical Git worktree across the full OS process lifetime**:
- **Physical Host Filesystem Identity (Defeats Symlinks & Linux Bind Mounts)**: On attachment from any path inside a repo, `symmetryd` runs `git rev-parse --path-format=absolute --show-toplevel --git-dir --git-common-dir` (`GIT_OPTIONAL_LOCKS=0`), resolves symlinks, and establishes **host filesystem identity** on `--git-dir` and `--show-toplevel`: `(st_dev, st_ino)` on Linux/POSIX and `GetFileInformationByHandle` `(dwVolumeSerialNumber, nFileIndexHigh, nFileIndexLow)` (canonical volume + file ID) on Windows—**never** hashing pathnames alone (which a Linux bind mount aliases without symlinks). If host filesystem identity cannot be established (e.g., synthetic/network mount returning zeroed or unstable file IDs), `symmetryd` **rejects attachment** (`ErrWorktreeIdentityUnproven`). `worktrees` keys uniqueness on `(instance_id, git_dir_fs_id)` **and** `(instance_id, toplevel_fs_id)`, so subdirectories, symlinks, and bind mounts resolve to the **identical `worktree_id`**.
- **Writer Admission and Release (D1–D4, D6, D9)**:
  - The Task must already be bound (§6). The daemon journals the admission intent and reserves the registered physical worktree in SQLite **before** Control admits the writer and commits the PostgreSQL claim. On the stage-2 wire, the daemon-minted UUIDv7 `claim_id` names that intent and incarnation. Exact admission retry keeps the same Run and occupancy; another attempt gets a new Run.
  - `WaitTurn`, reply publication, Held Draft, Run end, and lease expiry do not release occupancy. Control clears ownership only on an immutable same-Run stop fact: `WaitStopped` for a started tree, verified `NoLaunchStop` for an attempt that never started, or authorized `Forfeit` for a revoked or declared-lost instance. At stage 2 the four-field `StopProof` represents only `WaitStopped`; `NoLaunchStop` is a separate fenced, replayable transition ([owner decision e5080, 2026-12-25](../adr/0005-control-daemon-execution-lifecycle.md)). Neither `NoLaunchStop` nor `Forfeit` satisfies switch I4. The daemon keeps a stopped local lock until it records the exact Stop ACK.
  - No reacquire or verified-continuation path reuses the Run. Native session continuity carries context, not writer authority.
- **Stable Read-Only Views (`:readonly`)**:
  - **Acceptance / Gate Reviews** (read-only reviewer turns, including those a GDD skill routes, and PR reviews) **never** share a live writer's mutable working tree or Git index: they inspect either the frozen commit/patch from `P0-4` or an isolated detached read-only worktree snapshot.
  - **Live Observational Room Advice** (e.g., asking `@consultant` a quick question while `@codex` is idle or working) runs with `GIT_OPTIONAL_LOCKS=0` so background `git status` never contends on `.git/index.lock`; if the target CLI lacks verified sandboxed `readonly_mode`, Control either passes an immutable file/diff evidence packet or queues behind the active turn, labeling any concurrent read as `[Observational — live tree]`.

---

## 4. Transactional Command Delivery & Contiguous Freshness (`observed_room_seq`)

1. **Transactional Command Creation**: Supervisory commands (`run_commands` for `steer`, `abort`, `approve_tool`) and `execution_requests` are inserted in the **same PostgreSQL transaction** as the initiating `room_events` row. Phoenix Channels merely push a wakeup hint; `symmetryd` polls/acknowledges `run_commands` by monotonic `command_seq` on connect and heartbeat so a process crash after commit never drops a command.
2. **Contiguous `observed_room_seq` Watermark (Never Advanced on Dispatch)**:
   - Pushing a `steer` command **never** increments `runs.observed_room_seq`.
   - `runs.observed_room_seq` advances from `K` to `M` **only** when `symmetryd` submits a durable `AckSteerApplied` receipt (persisted in local SQLite and replayed across reconnects) carrying native turn-bound application proof matching **`(run_id, turn_id, command_id)`** (proving active `turn_id` accepted `run_commands.id = command_id` covering contiguous `(K+1 .. M]` **before** turn completion, or seeded `(K+1 .. M]` at turn launch). An unverified fire-and-forget write never produces an application receipt; if `symmetryd` proves definitive non-application (`AckSteerNotApplied`), the watermark stays `43` and triggers the single bounded `steer -> wake` fallback (or Held-Draft path), whereas if the turn ends with receipt status still unknown after dispatch, Control holds **`disposition = 'steer_unknown'`** rather than blindly auto-waking a potentially already-applied input.
3. **Held-Draft Reconciliation Without Undoing Side Effects**:
   - If `run.observed_room_seq < current_room_seq` when `run` finishes `(run_id, turn_id)`, Control inserts `held_drafts` **and** commits a sequenced **`room_events(kind = 'held_draft', source_run_id = run.id, source_turn_id = turn_id)`** receipt so live UIs and reconnecting clients deterministically finalize `(run_id, turn_id)` and discard tentative chunks.
   - Because holding prose cannot undo file edits already written during the turn, `symmetryd` captures post-turn `workspace_display` (`HEAD`, `git status` with `GIT_OPTIONAL_LOCKS=0`); holding the draft does not release occupancy (§3.2).
   - Automatic reconciliation (`reconcile_attempt <= 2`) runs **`:readonly` by default** over `(held_draft, missed_events, current_diff_summary)` so a stale turn cannot silently make unrequested extra file mutations; if the missed human message requires new code edits, reconciliation emits an explicit summary/proposal or requests a fresh authorized `:writer` turn.

---

## 5. Constructed Initial Context & Soft Byte-Estimated Context Budgets

Each Task maintains structured side-panel state outside chat prose: **Task Contract (`task_contract_revisions`)**, **Live Plan (`task_plan_items`)**, **Working Diff (`workspace_display`)**, and **Pinned Artifacts**.

When seeding a new agent or compacting (`SymmetryControl.Workrooms.ContextBuilder`), Symmetry enforces a **hard `12,800`-byte UTF-8 ceiling paired with a `~4,000` estimated-token soft budget** (`ceil(utf8_bytes / 3.2)` + structured overhead; explicitly an **approximate byte-derived token estimate**, not an exact provider tokenizer guarantee, unless an exact model tokenizer is configured) across the seed sections below (the Project Context files of item 3 are delivered separately and are outside this budget):
1. **System & Attribution Prefix** (`<= 1,600 B` / `~500` est. tokens, cache-stable).
2. **Current Task Contract + Plan Checklist + Git Status Summary** (`<= 2,880 B` / `~900` est. tokens).
3. **Project Context** ([ADR-0008](../adr/0008-project-context-and-memory.md)): the project's `PROJECT.md` and the rendered `MEMORY.md` index of team and project memory are **not** seed sections. They are files handed to the CLI once, when a native session starts, and reused byte for byte when it resumes, so a colleague's edit never breaks a live session's prompt cache. Their notes are framed as untrusted team history and never override the repository or the Task contract.
4. **Rolling Room Summary (`seq 1..165`) + Verbatim Tail Window (`15` messages: `seq 166..180` inclusive)** (`<= 6,400 B` / `~2,000` est. tokens, truncating oversized single messages cleanly with a `[truncated — call symmetry_get_room_turns(workroom_id, 166, 180)]` pointer).

Drill-down uses `symmetry_get_room_turns(workroom_id, from_seq, to_seq)` for room history and `symmetry_get_turn(turn_id)` (or explicit `(session_id, incarnation_seq, turn_seq)`) for immutable linked CLI tool transcripts.

---

## 6. Consented Human Relay & Safe Same-Worktree Agent Switching

**Initial Bind (D2, D7):** Only the current Task driver, using the expected driver revision, can
bind an unbound Task in the portal to a registered physical worktree on an instance they own.
Admission never chooses a host. Unbound interactive writers, GDD writer admission, and
`resume_gdd` return `binding_required` even before the Bind action is available; existing unbound
pause targets stay fail-closed until replaced under D4. Snapshot Relay is the only rebind path.

### 6.1 Human A → Human B Relay
1. **Default — In-Place Web Relay (`0 ms` Git movement)**: Bob joins `/portal/tasks/:id` and steers collaboratively, or executes CAS **Take Driver** while runs continue on Alice's `instance_a` worktree under `[Human: Bob (relayed)]` attribution.
2. **Fallback — Candidate-Bound Snapshot Relay ("Transfer Worktree to Instance B", `P1-3`)**:
   - **Stage Immutable Candidate First, Then Scrub Staged Blobs Before Preview**: Because concurrent IDE edits can modify working-tree files at any moment (`README.md` §3), `symmetryd` ensures any active writer on `instance_a` is stopped (`WaitStopped`), **stages a local immutable Git commit candidate FIRST** via temporary `GIT_INDEX_FILE=<temp>` + `git write-tree` + `git commit-tree` (excluding `.gitignore`/sensitive path globs; never `git stash create`), and **then runs the secret scrubber, file-list extraction, and byte-size cap checks directly against the staged candidate's immutable Git blobs** (`git ls-tree -r -l` + `git cat-file --batch`—pruning/re-creating `candidate_oid` over clean blobs if any staged blob trips secret/size rules) **before** displaying the preview.
   - **Consent Bound to Exact Scanned `(candidate_oid, file_manifest_sha256, target_instance_id, expires_at)`**: The UI **Transfer Preview** is bound to that exact scanned `candidate_oid`, displaying its immutable path + blob-OID + byte-size manifest, excluded secret/ignored paths, target `instance_b`, and `5m` consent expiry. Driver confirmation submits `{candidate_oid, target_instance_id}`, and `symmetryd` pushes **only that already-scanned immutable `candidate_oid`** (`git push <remote> <candidate_oid>:refs/symmetry-relay/<transfer_id>` or Git bundle of `candidate_oid`)—**never** re-reading the working tree. Any file edit or selection change requires staging + blob-scanning a fresh `candidate_oid` and new consent. If unavailable, handoff defaults to the **last published branch commit** and is labeled an **offline fork with unrecovered local edits on `instance_a`**.
   - **Former-Host Fencing**: Task `host_instance_id` rebinds to `instance_b` **only after** `instance_b` verifies exact `candidate_oid` checkout readback; when `instance_a` reconnects, Control fences its stale `worktree_claims` row so `instance_a` cannot resume writing until explicitly re-selected.

### 6.2 Mid-Task Agent Switching (`Agent A → Agent B` with Durable Stop Proof & Local `ccc`)
Switching agents in `(instance_id, worktree_id)` executes as an idempotent durable state machine (`agent_switch_handoffs(switch_id PK, worktree_id, from_run_id, from_fence, source_session_id, source_end_offset, room_seq_cut, to_agent_profile, seeded_target_session_id, state)`):

1. **Drain & Mandatory Physical Stop Proof (Never Timeout-Only)**:
   - Control sets `worktree_claims.active_switch_id = switch_id` and requests End, issuing `run_commands(kind = 'abort')` to `from_run`. The authenticated switch stop settles the source Run in the same transaction as the stop fact; a target writer is separately admitted. Concurrent room messages during switching queue durably in `room_events` for the eventual writer.
   - `symmetryd` requests graceful turn interrupt (`5s` grace), then escalates to OS process-tree termination (`TerminateJobObject` on Windows / PGID `SIGKILL` + cgroup/process sweep on Linux) and waits for **`WaitStopped`** (all descendant processes exited).
   - **Hard Rule**: If `symmetryd` disconnects, times out, or cannot prove descendant termination (`ErrDescendantContainmentUnproven`), `worktree_claims` **remains `switch_blocked`** (`fenced_until_stop_of_run_id = from_run.id`) and **never admits Agent B on wall-clock time alone**. On reconnect, `symmetryd` replays the persisted stop receipt from local SQLite without re-executing destructive actions.
   - Post-stop, `symmetryd` captures live Git status (`GIT_OPTIONAL_LOCKS=0`), flagging any half-written/interrupted tool invocation from A's tail log in the switch context.
2. **Local Packaged `ccc` CLI Integration (`daemon/internal/ccc/`)**:
   - Symmetry **does not** Go-import `ccc/internal/ccc`, vendor AgentsView's CGO/FTS5 archive, execute printed shell commands, or maintain a bespoke 8×8 session writer matrix.
   - **Actual `ccc` CLI Contract (`P1-5`)**: For evidenced `source → target` pairs where the target is one of `ccc`'s supported targets (**`codex`, `claude`, `pi`, `omp`, `opencode`, `dsh`**), `symmetryd` invokes the separately packaged local `ccc` binary with **`cmd.Dir` set to the canonical `worktree_toplevel`** (`ccc` records `os.Getwd()` as the working directory) and bounded timeout:
     ```sh
     ccc continue <source_provider>:<source_session_id_or_path> --to <codex|claude|pi|omp|opencode|dsh> --target-home <switch_staging_dir> --target-binary <bin> --verify load --json
     ```
     (using `ccc inspect <provider>:<id-or-path> --json` for preflight inspection when needed—**never** `--verify resume`, which fires an unapproved billable LLM turn).
     - Multi-agent room turns from *other* agents are normalized as attributed `<room-turn>` user/context history when the target format only models single-assistant roles, recording `role_flattened` in losses.
     - **Switch-Private Staging & Explicit `switch_id` Installation Marker for Crash Recovery**: `symmetryd` **never** adopts a target session by heuristic `(source_ref, cwd, started_at)` matching in a shared `<target_home>` (which could adopt an unrelated concurrent conversion of the same source). Instead, before invoking `ccc continue`, `symmetryd` creates a **switch-private staging home** (`.../switch-staging/<switch_id>/`) and records `switch_seed_attempts(switch_id PK, staging_dir, target_kind, seeded_target_session_id NULL)` in SQLite; `ccc continue` installs strictly into `<switch_staging_dir>`, and `symmetryd` atomically writes a signed/explicit `.symmetry-switch-marker.json` (`{switch_id, seeded_target_session_id, sha256}`) alongside promoting the session into `<target_home>`. On crash recovery before SQLite commit, `symmetryd` adopts an installation **only** when `<switch_staging_dir>` or `<target_home>` carries a verified marker explicitly bound to `switch_id` (`--verify load`); absent that exact `switch_id` proof, it **cleans `<switch_staging_dir>` and falls back cleanly to Constructed Context** (`fallback_after_interrupted_install`), never adopting an ambiguous session. Once `seeded_target_session_id` is in SQLite, network retries replay it idempotently.
   - **Constructed Context Fallback (Normal Path for `omo`, `antigravity`, Unevidenced Pairs, or Missing `ccc`)**: Because `omo` and `antigravity` are not `ccc` targets, switching to/from them (or when `ccc` reports `no_transferable_conversation` / unsupported pair) launches a fresh Target B session seeded with `ContextBuilder` + scrubbed tail tool/edit digest + post-stop Git diff summary.
3. **Honest Multi-Stage Fidelity Receipt**:
   - `switch_receipt` reports four distinct booleans—`converted`, `installed`, `loaded`, and (filled on B's first real turn) `resumed`—plus itemized loss counts (`encrypted_thinking_stripped`, `role_flattened`, `aborted_partial_tool`, `truncated_tool_output`, `fallback_constructed_context`).

---

## 7. Formal State Table & Required Property Suite

| Transition | Preconditions (Row-Locked in PG) | Durable Mutation | Post-Commit Wakeup |
| --- | --- | --- | --- |
| `PostHumanMessage(u, cid, thread_id, body)` | Valid `user_session`; `cid` unseen for `(room, u)` | `room_seq += 1`; `epoch_id += 1`; `epoch_kind = 'human'`; `agent_hops_remaining = max_agent_hops`; insert `room_events`; compute `T_0` (`thread_id != NULL` requires explicit `@mention`); for each `p in T_0`, insert **either** `run_commands(steer)` + tracker (`disposition='steer'`) if `p` has an active `native_mid_turn` turn **or** runnable `execution_requests(disposition='wake')` (**never both**) | Broadcast `room:event`; wake daemon poller. |
| `AckSteerApplied(run, turn_id, cmd_id, seq_m)` | Valid run fence (or `instance_token` reconnect replay); persisted `(run.id, turn_id, cmd_id)` matches durable native application receipt for `run_commands.id == cmd_id`; tracker in `('steer', 'steer_unknown')`; if turn is active, contiguous `seq_m == run.observed_room_seq + 1` | Mark `run_commands(id=cmd_id, state='applied', applied_in_turn_id=turn_id)` & settle `'steer'`/`'steer_unknown'` tracker to `'applied'`; advance `run.observed_room_seq = seq_m` **only** while turn is active (**never** wake or reopen an already-settled turn on late replay) | None (broadcast resolved status if settled from `'steer_unknown'`). |
| `ResolveUnappliedSteer(run, cmd_id, status)` | Turn settled without `AckSteerApplied`; `status IN ('not_applied_proven', 'unknown')` | If `status == 'not_applied_proven'`, mark `run_commands.state='rejected'` and convert `'steer'` tracker once to runnable `'wake'`; if `'unknown'`, hold tracker as `'steer_unknown'` (**never** blind duplicate `'wake'`) | Wake poller if `'wake'`; else broadcast `steer_unknown` notice. |
| `PublishAgentReply(run, turn_id, body)` | Valid fence; `run.observed_room_seq == room_seq` | `room_seq += 1`; insert `room_events(kind='message', source_run_id=run.id, source_turn_id=turn_id)`; **retain `worktree_claims` on `run` owner**; if `run.epoch_id == workroom.epoch_id`, debit `agent_hops_remaining` per sorted distinct `@mention` while `> 0` and insert `execution_requests(disposition='wake')` | Broadcast `room:event`; wake daemon poller. |
| `HoldStaleReply(run, turn_id, body)` | Valid fence; `run.observed_room_seq < room_seq` | `room_seq += 1`; **retain `worktree_claims` on `run` owner** (updating `workspace_display`); insert `held_drafts` + sequenced `room_events(kind='held_draft', source_run_id=run.id, source_turn_id=turn_id)`; if `root.reconcile_attempt < 2` insert `:readonly` reconcile request bound to `root_request_id` else mark `held_for_human` | Broadcast sequenced `room:event` (`held_draft`). |
| `Bind(task, instance, local_worktree_id)` | Current driver with matching `driver_revision`; Task unbound; registered worktree on a driver-owned instance | Set Task host and worktree together | Refresh Task projection. |
| `Admit(claim_id, request, worktree)` | Request pending; instance authorized; writer has a matching binding, prior local reservation, and free occupancy | Create Run and lease; admit request and, for writers, claim occupancy in the same transaction. Exact eligible replay returns the original admission with a freshly issued token. | Return admission receipt. |
| `Start(run, turn_id)` | Owned, live lease; no end requested; turn not closed | Move admitted Run to running, persist the turn seed; never reopen a settled turn | Return turn-start receipt. |
| `RequestEnd(run, reason)` | Authorized pause, switch, abort, or revoke | Mark Run ending and persist abort; never transition back to running | Wake supervisor. |
| `Renew(run)` | Authorized per-run supervisor; live lease, non-ended Run | Extend lease on Control; never revive an expired lease or ended Run | Return renewed lease. |
| `End(run, outcome)` | Original run or authorized instance recovery fence; live lease or terminal grace for a new terminal | Settle once; request becomes `done` or `held_for_human` unless already superseded; expire pending approvals. No release from End alone. | Return exact terminal receipt on replay. |
| `Expire(run)` | Oban reaper finds non-ended Run strictly beyond lease plus grace under lock | End as expired; hold request for a human; keep occupancy until Stop | No automatic requeue. |
| `ReleaseWorktreeOnStop(run, stop_proof)` | Original/recovery auth and same-Run `WaitStopped` | Record immutable Stop and clear matching ownership; exact replay changes neither | Return Stop ACK; daemon may release local lock. |
| `NoLaunchStop(run)` | Original/recovery stop auth and matching Run/claim; verify the attempt never started. Run end or expiry, including expiry of terminal grace, does not bar authenticated stop recovery. | Record immutable no-launch stop and clear matching ownership; exact replay changes neither and never satisfies switch I4 | Return exact Stop ACK; daemon may release the matching local lock. |
| `Forfeit(instance)` | Authorized recovery for a revoked or declared-lost instance | Record administrative stop for its unstopped writers and End as forfeited if not already ended; never overwrite a terminal or authorize switch seeding | Surface the forfeiture for audit. |
| `InitiateSwitch(u, from_run, to_prof)` | `u == driver_user_id` (matching `driver_revision`); `active_switch_id IS NULL` | Insert `agent_switch_handoffs(state='stopping')`; set `active_switch_id`; request End of the source | Wake daemon to drain & prove `WaitStopped`. |
| `CompleteSwitchStop(switch_id, proof)` | Valid source fence, `WaitStopped` proof, and post-stop Git snapshot | Commit the source Stop and End at accepted stop proof. Completion then finishes seeding/receipt, clears `active_switch_id`, and permits separate target admission. | Broadcast `switch_receipt`; wake B's queued turn. |

**Derived barriers (D4):** For a Task, `pause_satisfied` means every admitted writer has a stop
fact. `resume_allowed` additionally requires no live writer and no unresolved intents. `occupied`
means an admitted writer lacks a stop fact; the claim indexes that occupancy. The derived
predicates expose liveness and occupancy independently: a terminal or expired Run can still occupy
a worktree. The Control-side residual view (`protocol_drain_residuals`, a read-only diagnostic read
by `SymmetryControl.Predicates.drain_residuals/0`) additionally requires no open switch, relay, or
intent before reporting `control_drained`. Do not store a pause target.

### Required Invariants (Checked via `StreamData` / `fast-check` Stateful Generators & Integration Tests)
*(Note: 1,000+ shrinking property runs sample counterexamples across interleavings; they are a required CI gate, not a mathematical proof. Quint/TLC is limited to the Run Fence and the release seam; see [architecture-refactor-v2.md §5.2](architecture-refactor-v2.md#52-formal-verification-scope-goals-00330034).)*
- **I1 (Physical Worktree Exclusion)**: Keyed on host filesystem identity (`git_dir_fs_id`, `toplevel_fs_id`; attachment rejected when unproven), at most one live `:writer` process tree owns `(instance_id, worktree_id)` across all Workrooms, subdirectories, symlinks, and bind mounts. Only an immutable stop fact releases its claim (§3.2).
- **I2 (Epoch Logical & Physical Termination Bound, D3)**: Within any human epoch `E`, each `p in T_0` gets one disposition (`wake` XOR `steer`, converting `steer -> wake` at most once **only** on proven non-application and holding `steer_unknown` on missing ACK). Logical chat turns satisfy `logical_turns(E) <= (|T_0| + max_agent_hops) * (1 + max_reconcile_attempts)` with `max_reconcile_attempts = 2`; `|T_0| = 1` still runs when `max_agent_hops == 0` in a main room, and `|T_0| = 0` for unmentioned Thread posts. Each automatically scheduled logical turn gets at most one Run; the retained physical-attempt bound is not an automatic retry rule. A failed, expired, or forfeited request stops in `held_for_human`.
- **I3 (Contiguous Causal Freshness)**: Every published agent `room_events` message at `seq = S` has `source_run.observed_room_seq == S - 1` backed by contiguous turn-start or `(run_id, turn_id, command_id)`-verified `applied` steer receipts.
- **I4 (Stop-Before-Seed Switch Safety)**: Target writer B is never started while `from_run` lacks a durable `WaitStopped` receipt.
