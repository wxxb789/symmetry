# Goal 0013 — Multi-Agent Workrooms, In-Place Human Relay & Same-Worktree Agent Switching

Status: **archived 2026-12-10** — implemented, gated, and merged with the Goal 0013 pull request;
independent review returned `VERDICT: APPROVED` (GPT-6.2-Sol, 0 P0 / 0 P1 / 0 P2 / 0 P3).

## Context & Purpose

This goal delivers Symmetry v2's core collaborative execution engine: real-time multi-human & multi-agent **Task Workrooms** with rigorous context governance (inspired by Raft, fixing Raft's loop and staleness gaps), **in-place web Human Relay (`Human A → Human B`)** without relocating the worktree, and **same-worktree mid-task Agent Switching (`Agent A → Agent B`)** via the local `ccc continue` CLI or Constructed Context fallback.

Governed by [`collaboration-and-context.md`](../../design/collaboration-and-context.md) and [`architecture-and-auth.md`](../../design/architecture-and-auth.md).

**Prerequisite:** Goal 0012 (`archive/0012-daemon-harness-worktree-sync-and-scrubber.md`) accepted.

## Scope & Material Constraints

1. **Workrooms, Threads, Attribution & Epoch Loop Bounds** ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §§1–3, 7):
   - Implement `workrooms`, sequenced `room_events` (including `message`, `held_draft`, `plan_updated`, `driver_changed`, `relay_state`, `switch_receipt`, `approval_state`, `redaction_applied`), `execution_requests`, `runs`, `run_commands`, and follower-only Threads.
   - Server-derived participant attribution envelopes (`[Human: Name]`, `[Agent: Profile]`); `PostHumanMessage` enforces client `client_msg_id` idempotency, assigns each initial target in `T_0` **exactly one** disposition (`steer` XOR `wake`, never both), and enforces epoch-bounded `max_agent_hops` + `NO_REPLY` silence semantics.
   - Implement `AckSteerApplied` (including late `instance_token` replay settling `'steer'` or `'steer_unknown'` without waking/reopening a finished turn) and `ResolveUnappliedSteer` (converting `'steer'` → `'wake'` at most once ONLY on `'not_applied_proven'`, holding `'steer_unknown'` on missing ACK).
2. **Stale-Room Freshness (`Held-Draft`) & Constructed Initial Context** ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §§4–5):
   - Track contiguous `observed_room_seq`; if `room_seq` advanced while an agent computed, commit a sequenced `held_draft` event (retaining the physical worktree claim until `WaitStopped`) and trigger at most `max_reconcile_attempts = 2` `:readonly` reconciliations before `held_for_human`.
   - Maintain structured Task Contract, Plan, Diff, and Artifacts outside raw chat; build deterministic Constructed Initial Context (with honest byte/estimate budgeting) for late-joining agents or threshold resets.
3. **In-Place Human Relay & Optional Consented Worktree Snapshot Relay** ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §6.1):
   - Default **In-Place Web Relay**: Human B joins the exact same Workroom, views live Plan/Diff/timeline, collaborates via messages, and can take driver control via explicit compare-and-set (`driver_revision`) with durable `driver_changed` receipt—leaving the worktree untouched on Instance A.
   - Optional secondary **Pull to My Instance** fallback: stages a local immutable Git candidate commit/patch FIRST, runs the secret scrubber, exclusion rules, and byte caps directly against the **staged candidate's immutable blobs**, binds user preview & consent to `(candidate_oid, files, destination, expiry)`, and transfers ONLY that scanned immutable object.
4. **Same-Worktree Mid-Task Agent Switching (`Agent A → Agent B`)** ([`collaboration-and-context.md`](../../design/collaboration-and-context.md) §6.2):
   - Driver-gated `InitiateSwitch`: fences worktree claim via `active_switch_id`, sends `abort`, waits for durable `WaitStopped` proof from Agent A (NEVER admits Agent B on timeout alone), and captures post-stop live Git state.
   - Invokes local `ccc continue <provider>:<id-or-path> --to <target> --verify load --json` (with process `cwd` set and switch-private staging / explicit `switch_id` installation markers) for evidenced target directions (`codex`, `claude`, `pi`, `omp`, `opencode`, `dsh`), or falls back cleanly to Constructed Context for unsupported directions (`omo`, `antigravity`, or missing `ccc` binary).
   - Emits a durable `switch_receipt` with four separate booleans (`converted`, `installed`, `loaded`, `resumed`) plus itemized loss counts; crash recovery reconciles strictly via switch-bound markers (never heuristic timestamp/cwd adoption).
5. **Phoenix Channel Snapshot-Cut & Contiguous Replay API** ([`frontend-solid2-ui-dx.md`](../../design/frontend-solid2-ui-dx.md) §4.1):
   - Serve `workroom:<id>` Channel join with authoritative `cut_seq` snapshot (on cold join or overflow `> 500`) and warm delta replay (`after_seq < seq <= cut_seq`, returning `events: []` when caught up) plus the authoritative `active_turns: [{ run_id, turn_id }]` set on every join so silent `NO_REPLY` completions reconcile cleanly.
   - Support concurrent `:readonly` reviewer runs alongside one `:writer` (per-request `execution_requests` generations) and native approval-prompt lifecycle expiring on switch.

### Out of Scope
- Do not build centralized ad-hoc session collection, Funes MCP, Team Dreaming, Mode 2/3 GDD/Webhook automation, or the Solid 2.0 UI here (Goals 0014–0017).

## Done when

1. **Stateful Property Gate for Invariants I1–I4**: `StreamData` (Elixir) stateful property tests (`>= 1,000` shrinking runs) pass against the real Workroom transition module and PostgreSQL transactions, proving:
   - **I1**: Physical worktree exclusion holds across `PublishAgentReply`, `HoldStaleReply`, lease expiry, and concurrent switch/room races until same-owner `WaitStopped`.
   - **I2**: Epoch termination holds for `max_agent_hops = 0..5`, single `wake` XOR `steer` per `T_0`, `steer_unknown` suppression of duplicate wakes, and Thread follower mention gating.
   - **I3**: Published agent replies satisfy `observed_room_seq == S - 1` with contiguous `applied` steer receipts; late `AckSteerApplied` settles `steer_unknown` without reopening or waking the finished turn.
   - **I4**: Switch never admits Agent B before `WaitStopped`, even under timeout, dropped ACK, or daemon restart.
2. **End-to-End In-Place Relay & Same-Worktree Switch Proof**:
   - Integration test demonstrates User A and User B collaborating in one Workroom with CAS `take_driver` (rejecting stale `driver_revision` with `409`), keeping Instance A's worktree untouched.
   - Integration test demonstrates switching Agent A → Agent B on a dirty worktree: exercises both the real `ccc continue --json` path (if `ccc` is available on PATH, else a verified JSON-contract stub plus explicit note) and the Constructed Context fallback, verifying `switch_receipt` four-state reporting, crash recovery without duplicate/misadopted sessions, and dirty file preservation.
   - Consented snapshot-relay test proves modifying a working-tree file after staging does NOT alter the scanned/transferred `candidate_oid` blobs.
3. **Channel Protocol & Redaction Tombstone Parity**: Phoenix Channel tests verify cold `cut_seq` snapshot, warm `after_seq < seq <= cut_seq` delta (including `events: []` + `active_turns` silent-`NO_REPLY` cleanup), and `quarantined_tombstone` + `redaction_applied` contiguous replay.
4. **Full Backend Green**: `mix test` and `go test -race ./...` pass cleanly.

**Stop-and-report conditions:** Stop at start if Goal 0012 is unmerged or PostgreSQL 18 is unavailable. Report explicitly whether real `ccc` binary conversion was exercised live or via contract fixture.
