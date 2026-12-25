# Symmetry Control ⇄ daemon protocol: what it is, where it breaks, and why work keeps hitting surprises

> Historical analysis, not a current contract. The owner approved §7 on 2026-12-25;
> see [ADR-0005](../adr/0005-control-daemon-execution-lifecycle.md). Local scratch paths are omitted.

- **Repository:** `wxxb789/symmetry`. Code read at `5c5ae321` (#472, the 0039 landing). `origin/main` is now `35a030ca`. Between the two, only these changed:
  - #474: the daemon outbox sequence.
  - #475: `specs/quint/release_seam.qnt`.
  - #473, #476, #477, #478: the 0034a–d tests. #478 is one test file, `workrooms_driver_stage_intents_test.exs`, with 762 lines.
  - Nothing else in `control/lib` or `contracts/` changed, and no daemon run, launch, claim or release code changed. The command was `git diff --stat 5c5ae321 origin/main -- control/lib daemon/cmd daemon/internal contracts/spec`.
- **Orca item:** 192. Read-only analysis.
- **Probes:** run in a private scratch tree (`git archive 5c5ae321`) on an isolated PostgreSQL 18.6 container (`symproto-pg`) and the repo's Elixir test image. Go probes ran with Go 1.27.5 on Windows. All probes are listed in Appendix A, and every claim tagged `[P-x]` or `[G-x]` comes from a passing probe. Appendix A also states, for each probe, whether a shipped product path can reach its starting state. Results:
  - Control ExUnit: 15/15 pass.
  - Go: 6/6 pass.
- **Evidence tags:** `[code]` means read from source at the cited line, with no probe. `[inference]` means reasoned but not executed.
- **Prior work:** this builds on a separate internal design review ("the review"), whose findings F1–F10 are not repeated here. Where that review is relevant, this report cites it and goes one level deeper.
- **Independent challenge:** a read-only consultant on `m365/claude-opus-5.5` challenged the draft. §9 lists each of its corrections, and whether code accepted or refuted it. The ranking below already includes the accepted corrections.

---

## 1. Executive verdict

**Yes, there is a fundamental protocol flaw. The Control ⇄ daemon protocol has no explicit execution lifecycle.** "Run" names three things at once, and none of them has a complete state machine:

1. **The logical attempt.** This is the Control `runs` row: a fenced unit of work for one `execution_request`.
2. **The occupancy.** This is the right to mutate one physical worktree. It lives in two stores with two keys:
   - `worktree_claims` in PostgreSQL;
   - `local_worktree_locks` in daemon SQLite.

   Four paths acquire it, each in a different order. On Control it exists only if the task has a worktree binding.
3. **The physical incarnation.** This is one OS process tree on one daemon. Its only identity is `launch_id`, which is:
   - optional on the wire;
   - minted at five daemon sites;
   - defaulted at two Control sites;
   - absent from the Run Fence and from the terminal transition.

**What users hit first.** The shipped product has no way to bind a task to a worktree:

- `Tasks.create!` has three callers, and none passes a binding.
- The only update of a task's binding is Snapshot Relay (`snapshot_relay.ex:826`), and Relay itself requires an existing binding (`:58–60`).
- The e2e stack binds by raw SQL (`e2e/stack.ts:347`).

So every interactive writer turn in the product is unbound. On that path, the real `executeAdmittedTurn` [G-E2E] does the following:

- publishes its reply;
- gets `host_instance_mismatch` on the diff push;
- never attempts release;
- leaves its local lock `stopped`.

**The next writer on that physical worktree gets `ErrWorktreeBusy`. One writer turn per worktree, then a wedge that only manual SQLite surgery clears.** Every Control-side safety mechanism (claim, stop fact, switch, relay, pause target) is reachable only on a task that someone bound by SQL.

**The flaw has two co-equal roots and one latent multiplier.**

- **Root 1 (S1-1): occupancy and binding were designed but never shipped.**
  - The design's I1 promises one writer per worktree on both sides (`collaboration-and-context.md:72`).
  - In the product, Control never sees occupancy for interactive turns. GDD writers see it on neither side, and run in the daemon's own working directory when no worktree is bound [G-CWD].
  - Admission binds the Control claim before the daemon takes its lock, so a busy local lock abandons a claim nothing releases [G-ORD].
  - Unbound writers are the source of 0039 blocker 3.
- **Root 2 (S1-2): runs have no end.**
  - The daemon submits a terminal transition only for GDD stages and pre-launch failures.
  - An interactive turn, and the source run of a completed Agent Switch, stay `running` forever [P-C, P-K, G-E2E].
  - No lease renewal exists, and no reaper exists either. `runs.state` has seven write sites in five modules, and none moves an expired run.
  - So nothing maintains any predicate built on "active run": pause barrier, `resume_gdd`, Agent Switch, cutover drain.
- **Delivery semantics are undefined (S1-3).**
  - Admission [P-E] and reply publication [P-F] lose their only success receipt when an ACK is lost.
  - Release errors collapse into one 409 that the turn path tolerates [P-H].
- **The multiplier (S1-4): one run can own several incarnations.**
  - All of them share one Run Fence, and the terminal names none of them [P-A].
  - This is the root of 0039 blockers 2 and 4. It is why stop facts, receipts and pause targets keyed by `run_id` cannot be correct, which is the root of blocker 1.
  - **It is latent in the product, not reachable from the portal.** Its generators are the following:
    - the `symmetryd launch`/`claim`/`release` CLI, which no runbook, e2e test or harness calls;
    - Control seams on SQL-bound tasks.

    0039's goal text, its tests and the merged 0034d test (#478, `workrooms_driver_stage_intents_test.exs:501–567`) all exercise "launches A, B and D of one run" on a SQL-bound task.

**This is one structural flaw, not a list of bugs.** The protocol models a run as a row with a fence. The system actually executes incarnations that occupy worktrees. Every path that needed incarnation or occupancy semantics invented them locally:

| Path | What it invented |
| --- | --- |
| Admission | Binds a claim, but only when bound |
| Daemon local lock | Its own launch states |
| Release | Its own journal key |
| Switch | Its own handoff stop proof |
| Pause | A target selection with `List.first` |
| 0039 | Per-launch stop facts |
| 0042 | A model of two launches of one run |

Each of the four 0039 stops is one of these local inventions colliding with another. The goals and tests that found them live in a fixture world where tasks are bound and CLI relaunches happen. The product lives in an unbound world where runs neither end nor occupy anything on Control. No document describes either world.

**The in-flight 0039 narrowing (#472) is already merged. Do not revert it.** Its per-`(run_id, launch_id)` fact is correct under today's identities. But it cements two behaviors that are defects, not semantics:

- a relaunch of a live run under the same fence;
- the fail-closed unbound pause wedge.

Keep the code. Amend the goal text and README to record both as known defects with named successor goals. Redirect the remaining work at the lifecycle fix (§5), in this order: binding, then run end, then the incarnation rule. That covers M5, M7 and M8, 0044, 0045 and 0034e.

---

## 2. Findings by severity

The severity scale:

- **S1:** a structural flaw that keeps generating defects.
- **S2:** a correctness or safety gap.
- **S3:** fragility.

Order within S1 follows product reach. S1-1 and S1-2 are what shipped users hit. S1-3 turns every lost ACK into a stranded state. S1-4 generated the 0039 stops, but only through CLI and fixture paths.

### S1-1. Occupancy and binding were designed but never shipped: occupancy is split across two stores and three acquisition orders, and exists on Control only for bound tasks, which the product cannot create

**What the code does**

- **Writer admission binds the Control claim inside the admission transaction, but only when `task.worktree_id` is set** (`admission.ex:79,91–99,194–204`). The daemon takes its local lock afterwards (`workroom.go:247–265`).
- **The CLI claim path is the reverse.** It takes a local `admitting` row first, then claims on Control, then makes a CAS to `starting` (`report.go:340–429`).
- **The GDD stage path takes no local lock at all.** No `AcquireWorktreeLock` call appears in `gdd_*.go`.
- **No product path binds a task to a worktree:**
  - `Tasks.create!` has three callers: portal `workspace.ex:148–155`, PR fallback `human_fallback.ex:252` and promotion `messages.ex:80`. None of them passes `host_instance_id` or `worktree_id`.
  - The router has no bind route.
  - A scan of every `from(t in "tasks")` update in `control/lib` finds exactly one that sets `host_instance_id`/`worktree_id`: Snapshot Relay (`snapshot_relay.ex:826–832`). Relay requires an existing binding (`:58–60`, `:349–351`).
  - The e2e stack binds with raw SQL and says so: "The portal surface has no task -> worktree binding control yet" (`e2e/stack.ts:332–353`, called at `full-stack.spec.ts:119`). The cutover rehearsal does the same (`cutover-rehearsal-infra.ts:858–862`).
  - **Consequences in the shipped product:**
    - Agent Switch is refused with `worktree_required` / `host_instance_required` (`switches.ex:103–104`).
    - Snapshot Relay cannot start.
    - Every interactive writer turn is unbound.
- **For an unbound task, each step degrades on its own:**
  - Turn-start ownership is skipped (`steering.ex:454`, `_unbound -> :ok`).
  - The diff projection is refused with `host_instance_mismatch` [P-I].
  - Claim and release are refused with 409 `worktree_claim_conflict` [P-H] (`worktrees.ex:180`, `require_task_worktree: true`).

**What the probes show**

- **[G-E2E] Unbound interactive writer, real daemon code.**
  - The turn publishes.
  - The diff push is rejected twice.
  - No release is attempted, because the evidence push failed first.
  - The local lock stays `stopped` and the next writer on that physical worktree fails with `ErrWorktreeBusy`.
  - The heartbeat replay never fixes this. The physical worktree is wedged until a human deletes SQLite rows.
- **[G-B1] Same mechanism at the store level.** A stopped lock with an unacknowledged release blocks every other run.
- **[P-N] Unbound GDD writer stage.**
  - `resume_gdd` succeeds on an unbound task.
  - The pending stage list offers a writer `implement` stage with `worktree_path: nil` (`grants.ex:167–174,188`, a left join on `display_path`).
  - It is offered to every instance of the team, because the filter is `is_nil(t.host_instance_id) or …`.
- **[G-CWD] What happens next, with the real `runAdmittedGddStage`:**
  - This requires `SYMMETRY_GDD_IMPLEMENT_CMD` to be configured (`gdd_automation.go:132–134`). Without it the stage fails closed before launch.
  - The configured writer command runs with `Dir ""`, which is the daemon's own working directory (`gdd_automation.go:531–534`; `proc/tree_windows.go:93`, `tree_unix.go:40`).
  - It holds no local lock.
  - Only afterwards does it fail with "requires a worktree path to capture post-stop commit" (`gdd_executors.go:82–85`).
  - `deps.stageWorkDir` is declared and read but never assigned (`gdd_automation.go:86,531`).

**Why it is S1**

The design's I1 promises "at most one live writer process tree per physical worktree… in PostgreSQL **and** daemon SQLite" (`collaboration-and-context.md:72`). That is true only on the path that tests bind by SQL. In the shipped product:

- Control never sees occupancy for interactive turns.
- GDD writers see none on either side.
- The one interactive writer path works once per physical worktree, then wedges it [G-E2E].

**[inference, unprobed] A mixed-binding hole.** Two writers could share one checkout with no exclusion on either side:

- A GDD writer on a *bound* task holds the Control claim but takes no local lock (no `AcquireWorktreeLock` in `gdd_*.go`).
- An interactive writer for a different, *unbound* task skips the Control claim (`admission.ex:79`) and takes the local lock (`workroom.go:247–265`).

Neither side sees the other.

Every per-path patch (0039's fail-closed "unbound pause guard", #448's "no-worktree guarantees") adds another branch to a model whose premise, that occupancy is part of admission, is false.

Ranked first because it is the defect the shipped product hits on its main path. It also makes every other safety mechanism unreachable without SQL, so tests of those mechanisms can only run in a fixture world.

### S1-2. Runs have no end on most paths, and leases are never renewed

**What the code does**

- **`runs.state` has seven write sites in five modules of `control/lib`, and none of them is an expiry or reaper:**
  - insert as `claimed` (`admission.ex:156–179`);
  - `running` at turn start (`steering.ex:133`);
  - `running` again at publish (`messages.ex:352,417,452`);
  - `stopping` at pause (`driver.ex:234`);
  - terminal (`runs.ex:111`).
  - `execution_requests.state` also has no terminal value: `pending`, `running`, `superseded` and `applied` are all that is ever written.
  - Neither column has a CHECK constraint; both are plain `:string` (`runs/run.ex:21`, `runs/execution_request.ex:23`).
- **The daemon submits terminals for only two kinds of run:**
  - pre-launch failures (`workroom.go:396–415`);
  - GDD stages (`gdd_automation.go:474–480`, replayed by `gdd_receipts.go:415,451` and `replay.go:291–297`).
  - The only producers of terminal outbox rows are GDD paths (`gdd_automation.go:474`, `gdd_receipts.go:155`).
  - `executeAdmittedTurn` ends with the reply publish (`workroom.go:740–782`), and nothing settles the run.
  - The switch path (`workroom_handoff.go`), `symmetryd launch` and `symmetryd release` never settle the source run.
- **The lease is written once, at admission, with `expires_at = now + 600 s`** (`admission.ex:30,135,181–189`).
  - The only other lease writes shorten it (`accounts.ex:500–512`, `quarantine.ex:697–703`).
  - The daemon parses `lease_expires_at` and never reads it (`control/client.go:93`).
  - The heartbeat does not renew it (`worktrees.ex:68–160`).
  - `Runs.record_progress` (`runs.ex:235–305`), the Run Fence "progress" transition, has **no route**. Neither `router.ex` nor `contracts/spec` names it. Only four test files call it (`execution_fence_test.exs:223`, `enrollment_test.exs:165`, `run_fence_conformance_test.exs:164`, `workrooms_round3_fixes_test.exs:447`). It does not extend the lease either: it writes only `advisory_progress_seq` (`runs.ex:290–299`).
  - v1 had both renewal and a reaper (`docs/protocol-v1.md:229–233,400–402,1188–1189`); v2 dropped both.

**What the probes show**

- **[P-C] Two interactive writer turns publish replies.** Both runs stay `running` with no terminal.
  - `resume_gdd` returns `unproven_stop`.
  - The drain inventory lists both runs and reports `control_drained: false`.
  - The negative control adds one terminal transition, and then resume succeeds.
- **[G-E2E] The real `executeAdmittedTurn` makes three Control calls: `turns`, `diff` ×2, `publish`.** It makes no terminal call.
- **[P-C2] At `lease_expires_at + 1 s`, publish fails with `lease_expired`.**
  - At `+481 s`, terminal settlement fails with `terminal_grace_expired`.
  - The run stays `running` forever, and the stored lease expiry never moved.
  - Turn and stage lifetime is therefore capped at 10 minutes from admission, not from turn start.
  - GDD subject freezing also requires a live lease (`gdd/grants.ex:236–239`).
- **[P-K] After an authenticated switch completes, the source run is still `running` even though its claim is free.**
  - `resume_gdd` is blocked with `unproven_stop`.
  - The drain never empties.
  - `Switches.complete` writes no `runs` row (`switches.ex:617–696`).
- **[P-D] That live source run can re-acquire the worktree with a new launch.** The switch's wake admission is then refused with `worktree_claimed`.

**Reachability.** P-C and P-C2 use the real admission, turn-start and publish seams, and G-E2E runs the real daemon code. Those are product behavior. P-K and P-D need a bound task, because a switch requires a binding (S1-1), so in the product they are latent.

**Why it is S1**

Every derived condition in the system assumes that runs end. These include:

- pause/resume (`gdd.ex:286–303` ORs three "active writer" predicates);
- switch initiation (`switches.ex:116`);
- the drain (`inventory.ex:294–308`);
- I2 physical-attempt bounds (requests are never requeued in production; 0034b drives retries with a test-only `requeue_request!`, `workrooms_epoch_budget_test.exs:356–358,693–698`).

Nothing makes runs end. 0038 recorded this honestly: "an expired run can remain active on Control without a durable terminal to replay… The bounded TLC liveness check expects a temporal counterexample" (`0038:7`). But no goal owns fixing it.

### S1-3. Delivery semantics are undefined: idempotency keys sit on mutable state or are missing, and errors collapse

**What the code does**

- **The manifest labels all 34 mutating daemon routes `x-idempotency: natural_key`** (`contracts/generated/protocol-manifest.json`; 44 daemon routes, 10 read-only).
  - No document says what the natural key of any route is.
  - Only four routes declare an `Idempotency-Key` header (`OptionalIdempotencyHeader`): terminal, stop-proof receipt, effect receipt and switch completion (`runs.tsp:16`, `gdd.tsp:80,93`, `workrooms.tsp:97`; daemon `control/client.go:432,460,501`).
- **Admission is keyed by the mutable `execution_requests.state = 'pending'`** (`admission.ex:337–376`). It flips to `running` in the same transaction (`:151–154`).
- **Publish is keyed by the mutable `runs.active_turn_id`** (`messages.ex:335–337`). It clears that field in the same transaction (`:452–458`).
- **Turn start is keyed by `(active_turn_id, steer_mode)`** (`steering.ex:66`). Once the turn closes, the same `turn_id` starts a fresh turn.
- **Release errors collapse into one code.**
  - `Worktrees.claim/release` maps every unknown reason to `worktree_claim_conflict` (`worktrees.ex:229–240`), with retry `after_refresh` (`errors.tsp:489`).
  - The daemon's turn-cleanup path tolerates any 409 from release (`workroom.go:622–627`, present since #376 `e2bdf01b`). The tolerance only lets the turn go on to publish.
  - `releaseWriter` returns on the error *before* `AcknowledgeWorktreeRelease` (`report.go:506–508,512`). So the local lock stays `stopped`, and heartbeat replay retries the same rejected release forever.
- **The heartbeat sends each worktree's claim (owner run and session)** (`report.go:842–845`; wire `worktree-heartbeat.tsp:6–12,27`). Control ignores it (`worktrees.ex:68–160` stores only `read_only`). No reconciliation exists between the two occupancy stores.

**What the probes show**

- **[P-E] Lost admission ACK.** The run stays `claimed` and keeps the bound worktree claim, and the next admission is refused with `worktree_claimed`.
  - The stranding needs no retry. The lost ACK alone leaves it, because the request is no longer `pending`.
  - No daemon admit caller retries today: `workroom admit` and the GDD loop exit or move on. A retry, if one were added, would get `no_runnable_request`.
  - The lost response held the only copy of `run_token` (Control stores its hash, `admission.ex:185`).
  - So the run can never be settled by its own credential. It can only be settled by an instance-token terminal, which needs the `claim_id` the daemon never received.
- **[P-F] Lost publish ACK.** The exact retry returns `turn_not_active`, so the daemon cannot tell whether the reply landed.
- **[P-J, latent] Re-sending StartTurn after publish reopens the same `turn_id`,** and a re-publish then gets `stale_room_seq`.
  - The daemon calls `StartTurnWithReceipt` exactly once per admission (`workroom.go:382`, the only caller), so production does not reach this today.
  - It is the trap any future retry layer or long-lived run (D9(b)) would fall into: it could double-run the agent.
- **[G-ORD] Admission binds the Control claim, then `executeAdmittedTurn` finds the local lock busy.**
  - The cause is a prior stopped run whose release ACK was lost.
  - It returns `ErrWorktreeBusy` with **zero** Control calls: no terminal and no release. In code, the busy return at `workroom.go:260–263` skips `releaseUnstartedWriter`, and `runWorkroomAdmit` returns the error without settling (`:180–181`).
  - The newly admitted run holds the Control claim indefinitely.

**Why it is S1**

Every retry path either:

- reads a field the success path just overwrote, so the retry cannot recognize its own success; or
- has no key at all.

The fixes that landed (#448's replay chain, 0039's `run_stops`) give exactly one transition an immutable key: the stop. The same flaw remains on admission, publish, turn start and occupancy.

### S1-4. `run_id` is overloaded across attempt, incarnation and occupancy; the incarnation identity is optional, multi-minted and defaulted (latent in the product)

**What the code does**

- **Control mints `run_id`, `claim_id` and `run_token` together in one admission transaction** (`workrooms/admission.ex:131–133`).
  - `claim_id` is never written anywhere else (`admission.ex:162,184` are its only writes).
  - So `claim_id` is a second name for the run, not a claim identity.
- **`runtime_epoch` is the constant `0`** (`admission.ex:186,477`). Nothing writes it after admission (review F3).
- **`launch_id` and `receipt_id` are optional on the admit request** (`hotpath.tsp:146–158`) **and the admit receipt** (`http-workrooms.tsp:66–94`). Control fills them in itself when absent:
  - `"launch-" <> Ecto.UUID.generate()` and `"rcpt-" <> …` (`admission.ex:42–54`). The shipped daemon never reaches this default: its three admit callers all send `LaunchID` (`workroom.go:155`, `gdd_automation.go:401`, `workroom_handoff.go:364`).
  - `"launch-" <> run_id` and `"rcpt-" <> run_id` in `WriterLock.fence/1` (`writer_lock.ex:249–251`).
- **The daemon mints `launch_id` at five sites, and `receipt_id` at nine:**
  - **`launch_id`:**
    - `workroom.go:150`;
    - `workroom.go:225`, which is effectively dead: both callers pass a launch (`:180`, `workroom_handoff.go:375`);
    - `gdd_automation.go:397`;
    - `workroom_handoff.go:359`;
    - `launch.go:94`.
  - **`receipt_id`:**
    - a second random value at `workroom.go:151,229`, `gdd_automation.go:398` and `workroom_handoff.go:360`;
    - `"rcpt-" + launch_id` at `launch.go:97,111`, `report.go:351,375` and `workroom_runtime.go:776`.
  - `newLaunchIncarnationID` falls back to `"launch-%d"` of `UnixNano` when `crypto/rand` fails (`launch.go:497–503`).
- **The owner session defaults to `"session-" <> run_id` on both sides:**
  - Control: `admission.ex:140`;
  - daemon: `workroom.go:238`, `workroom_runtime.go:780`, `gdd_automation.go:498`.
- **Control later parses that sentinel string back** to decide whether a native session was really observed (`switches.ex:401,405`).
- **The Run Fence, the tuple that authorizes every run mutation, has no incarnation in it:**
  - `RunFence` is `run_id, generation, claim_id, runtime_epoch, lease_token, instance_id` (`primitives.tsp:69–82`);
  - `RunFenceFields` is `claim_id, generation, runtime_epoch` (`:92–100`; spread into 11 models).
  - `TerminalTransition` carries `generation, claim_id, transition_id, state, runtime_epoch` and no launch (`terminal-transition.tsp:16–29`).

**What the probes show**

- **[P-A] One run gets two launches under one fence.**
  - Launch A releases. The same run re-acquires the claim with launch B and an otherwise identical fence (`writer_lock.ex:281–348`; the only incarnation check is `RunStops.stopped?(run, launch)` at `:317`).
  - The terminal transition is then accepted while launch B still holds the worktree claim.
  - `run_stops` ends up with two rows for one run.
- **[P-G] A run that pause has already marked `stopping` re-acquires the worktree with a new launch.** `acquire!` admits `stopping` (`@active_run_states`, `writer_lock.ex:34,297`).
- **[P-L] The two daemon minters conflict.**
  - Admission binds a bound task's claim to the launch minted by `symmetryd workroom admit` (`workroom.go:150`; the probe uses `launch-admit`).
  - `symmetryd launch --run --claim --generation` (`main.go:455`; also served to the resident daemon's IPC clients, `serve.go:29`) then mints its own launch (`launch.go:94`) for that run, and is refused with `worktree_claimed`.
  - On an unbound task the same command is refused with `worktree_claim_conflict` [P-H].
  - So `symmetryd launch` can claim an admitted run only after an earlier launch of that run has released. That is exactly the relaunch path [P-A].
  - **Reach:**
    - `symmetryd launch`, `claim` and `release` are operator-only CLI commands. No runbook, e2e test or harness script calls them. The runbooks use only `symmetryd recover`, and e2e uses `symmetryd workroom admit`.
    - `acquire!` also requires a live lease (`writer_lock.ex:307`, `verify_lease_window!(:live)`). So the relaunch, P-D's reclaim and P-G are all confined to the first 10 minutes after admission.
    - 0039 stop 4's "same `(run_id, launch_id)`, different receipt" further needs `symmetryd claim --launch <id>` with a hand-supplied launch (`report.go:287,292`).
- **[G-B2] The daemon keys its stop journal by `(worktree_id, owner_run_id)`** (`state/harness.go:118–136`), while Control keys its facts by `(run_id, launch_id)` (`20261225000000_immutable_run_stops.exs:7–15`). Re-acquiring a lock for the same run deletes the prior launch's local receipt (`state/harness.go:697–703`).
- **[G-B3] Within one daemon, launch B of the same run is refused** with `ErrLaunchAlreadyActive` until launch A's release ACK deletes the lock row (`state/harness.go:744–753`).
  - So "B releases while A's ACK is lost" is **not producible through `AcquireWorktreeLock`**.
  - Other daemon paths also delete lock rows, and were not probed:
    - `ReleaseLocalWorktreeLock` deletes by worktree and switch fence (`state/relay.go:488–497`; called from the switch and relay import paths, `workroom_handoff.go:662`, `agentswitch/handoff.go:258–646`);
    - `symmetryd recover` after a lock-row loss.
  - Beyond those, it is reachable through the Control-side relaunch (P-A) or across two daemons on one instance. **[inference]**
  - 0039's must-fail control "drop A's ACK, then release successor launch B" therefore tests a sequence the normal daemon acquire path cannot produce. That is a sign the goal was written against an assumed protocol.

**Why it is S1**

There is no single answer to "which process is this message about?":

- The fence proves a run.
- The claim proves an owner fence.
- The stop proof proves a launch.
- The receipt proves a local journal row.
- The terminal proves a run.

Every stop/release defect since #444 sits in the gap between these. Examples: overwritten `last_stop_proof` (#448), a relaunch stranding a per-run fact (0039 stop 2), and a switch-then-claim collision (0039 stop 4).

**Why it is ranked fourth.** No portal path generates a second launch of one run. The generators are:

- the unused CLI commands;
- Control seams on SQL-bound tasks, which are the fixtures of 0039 and of the merged 0034d test (`workrooms_driver_stage_intents_test.exs:501–567`, launches `a`, `b` and `d` of one run).

It remains S1, because it generated all four 0039 stops, and because 0040 and 0042 propose making it permanent. It is the cheapest of the four to remove (D1 stage 1, §7).

---

### S2 findings

| # | Finding | Evidence |
| --- | --- | --- |
| **S2-1** | **Any writer turn or GDD stage longer than 10 min from admission cannot publish, freeze or settle.** The run then stays `running` with its claim held. No renewal path exists (S1-2). | [P-C2]; `admission.ex:30,135`; `fence.ex:199–211`; `grants.ex:236–239` |
| **S2-2** | **A lost admission ACK, a busy local lock, or an abrupt daemon death strands occupancy.** Clearing it requires manual SQL.<br>• On a lost ACK or a busy lock, the Control claim stays on a run that never starts.<br>• After an abrupt crash, the daemon's `started` lock row has no stop receipt. Nothing on restart reads it except the scrub registry and heartbeat reporters (`runtime.go:268–281`, `report.go:802`), so the row blocks the worktree locally while Control keeps its claim. 0038 records that "abrupt POSIX daemon death does not itself prove tree stop" (`0038:7`). | [P-E], [G-ORD]; crash: [code] |
| **S2-3** | **I1 is enforced per path:**<br>• an unbound interactive writer has no Control claim [P-H];<br>• a GDD writer has no daemon lock and may run in the daemon's cwd when `SYMMETRY_GDD_IMPLEMENT_CMD` is configured [G-CWD], [P-N];<br>• two GDD writers for two unbound tasks on one instance have no mutual exclusion on either side **[inference from G-CWD]**;<br>• a bound GDD writer (Control claim, no local lock) and an unbound interactive writer (local lock, no Control claim) on one checkout do not see each other **[inference, unprobed]**. | `steering.ex:454`; `gdd_automation.go:531–534`; `grants.ex:167–188`; `admission.ex:79` |
| **S2-4** | **The unbound GDD pause wedge is permanent.**<br>• Pause has two target branches when it finds no owner: `Enum.find` of a non-stopped writer when a claim row exists (`writer_lock.ex:568`), and `List.first` of active writers with launch `nil` when no claim row exists (`:577`). In the second branch, terminal settlement never opens the barrier.<br>• `resume_gdd` is blocked forever, and no API clears it. Only `resume_gdd` clears the marker (`gdd.ex:177–178`).<br>• The drain lists it as `pausing_tasks`.<br>• 0039 pins this as expected behavior (`0039:10,16`; test `gdd_takeover_test.exs:820`). | [P-B] |
| **S2-5** | **Stop requests neither end nor revoke a run:**<br>• Pause marks `stopping` and sends `abort`. Nothing refuses a later transition: on a bound task a `stopping` run re-acquires the worktree [P-G], and `start_turn` returns it to `running` [P-M].<br>• P-M is latent, because the daemon sends one `StartTurn` per admission. The aborted turn's own reply does **not** undo the pause: pause appends `driver_changed` (`driver.ex:216–229`), so the reply's publish rolls back with `stale_room_seq` (`messages.ex:341–342`, before any state write), and the daemon falls back to `hold_stale_reply`, which writes no `state` (`messages.ex:601–607`).<br>• A completed switch leaves the source run live [P-K]; it can reclaim and block its own replacement [P-D]. | `driver.ex:231–239`; `steering.ex:76–133`; `writer_lock.ex:34,297`; `switches.ex:617–696` |
| **S2-6** | **Release error collapse plus daemon 409 tolerance.**<br>• A fenced rejection, an unknown worktree and an unbound task all look like `worktree_claim_conflict / after_refresh`.<br>• The turn path tolerates any 409 so that it can publish (`workroom.go:622–627`). But `releaseWriter` returns before `AcknowledgeWorktreeRelease` (`report.go:506–508,512`), so the local lock stays `stopped` and replay retries the same rejected release forever (`report.go:582–689`).<br>• The response is never classified. One path ignores it and the other retries it. | [P-H]; `worktrees.ex:229–240` |
| **S2-7** | **No reconciliation between the occupancy stores.**<br>• The heartbeat carries the claim and Control discards it.<br>• Divergence (G-ORD, G-E2E, P-E) is never detected, only discovered when a later admission fails. | `report.go:842–845`; `worktrees.ex:68–160` |

### S3 findings

| # | Finding | Evidence |
| --- | --- | --- |
| **S3-1** | **Identities are synthesized by string concatenation and parsed back:**<br>• `"launch-"`, `"rcpt-"` and `"session-"` prefixes appear at 9 Control lines (6 defaults in `admission.ex:46,53,140` and `writer_lock.ex:249–251`, plus 3 comparison lines in `switches.ex`) and at 9 daemon lines;<br>• `switches.ex:401,405` compares to `"session-" <> run_id`;<br>• the outbox kind `TerminalKindPrefix + ":" + runID + ":" + transitionID` is split with `strings.SplitN` (`replay.go:30,55`).<br>• Test fixtures use the same defaults (`GraphFixtures.run/claim`, `graph_fixtures.ex:126,275–276`), so tests cannot tell "absent" from "default". | code |
| **S3-2** | **The pause target is chosen with `List.first` of "active writers ordered by `inserted_at desc`"** when no physical claim exists (`writer_lock.ex:577`; `driver.ex:167–186`). The choice is arbitrary among zombies (S1-2). | code; [P-B] |
| **S3-3** | **The daemon and Control key incarnations differently:**<br>• daemon: `(worktree, run)`, with launch as a mutable column;<br>• Control: `(run, launch)`.<br>• A local re-acquire erases the prior receipt [G-B2]; ACK settlement compares the launch and receipt columns (`worktree_releases.go:361–411`). | [G-B2], [G-B3] |
| **S3-4** | **"Active run" is spelled 17 times, and defined three ways.**<br>• `["claimed","running","stopping"]` appears 17 times in `control/lib`, with no CHECK constraint and no `Ecto.Enum`.<br>• A narrower `["claimed","running"]` defines "active" for pause's `stopping` update (`driver.ex:234`) and for GDD subject freezing (`gdd/grants.ex:236`).<br>• The runbook's pausing count (`deployment.md:703`, `IS NOT NULL`) no longer matches the inventory's derived predicate (`inventory.ex:350–353`). After #472, a task whose stop fact exists counts as pausing in the runbook SQL but not in the inventory. **[code]** | code |
| **S3-5** | **Dead identity fields stay on the wire as constants:**<br>• `runtime_epoch` is always 0;<br>• `generation` is bounded by `max_physical_attempts` but never requeued in production;<br>• `claim_id` aliases the run.<br>• Every mutating model echoes them. This is the remainder of review F3. | code |
| **S3-6** | **Overlapping stop-proof models, and multiple valid proofs:**<br>• `WorktreeReleaseStopProofValue` requires launch and receipt;<br>• `SwitchReceiptStopProof` and `SwitchCompletionStopProofValue` make all six identity fields optional (`receipts.tsp:9–28`, `switch-completion.tsp:6–25`);<br>• `WorktreeClaim.receipt_id` is optional (`worktree-claim.tsp:26–27`).<br>• The canonical fact (`run_stops`) normalizes all three (`run_stops.ex:11–35`), so the wire accepts proofs the fact must reconstruct.<br>• When no fact exists, legacy replay accepts **either** the claim's `last_stop_proof` **or** any settled handoff whose fence matches (`writer_lock.ex:792–819`). Two different proofs can both be "valid" for one run. | code |
| **S3-7** | **Cross-entity joins on JSON and string content:**<br>• the switch wake request is found by `seed_payload->>'switch_id'` (`switches.ex:369,723`);<br>• pause and release compare whole fences by canonical-JSON hash (`same_fence?`, `writer_lock.ex:255–259`).<br>• Any new field in a fence map changes equality. | code |
| **S3-8** | **Review-round scar tissue.** About 494 lines carrying `P1-xx` / `P2-xx` / `R3-…` review tags, in 64 production files (19 in `workroom.go`, 19 in `gdd_automation.go`). They record fixes as patches to findings, not as protocol rules. | `rg -c -e "\b(P[0-9]-[0-9]{2}\|R[0-9]+(-\| New )P?[0-9]*)" control/lib daemon --glob "!*_test.go" --glob "!**/gen/**"`; the count varies ±5% with the pattern |
| **S3-9** | **Implicit ordering that no document states:**<br>• Admission binds Control occupancy *before* the daemon lock; the CLI path does the reverse [G-ORD].<br>• The daemon keeps its stopped lock until the exact ACK, while Control has already freed the claim (modelled as `settleAck` in `release_seam.qnt`). In that window Control can admit a writer the daemon will refuse [G-ORD].<br>• The diff evidence push must succeed *before* release is attempted (`workroom.go:612–628`) [G-E2E].<br>• The pause target depends on whether pause commits before or after a release (the #448 defect 2 class).<br>• Timestamp order decides the run-only pause target (`driver.ex:175`, `desc: inserted_at`). Outbox order was decided by timestamp until #474.<br>• `newLaunchIncarnationID` falls back to `UnixNano` (`launch.go:500`). | code; [G-ORD], [G-E2E] |

Each S3 item is small. Together they explain why each change touches 10–20 files: a fact is spelled in many places and no one place defines it.

---

## 3. Why the work keeps hitting surprises

### 3.1 Blocker-to-flaw trace

| Event | What happened | Proximate cause | Root flaw (§2) | Reproduced by |
| --- | --- | --- | --- | --- |
| **0039 stop 1:** a direct release's only Control proof can be overwritten by a successor's release, so history cannot be backfilled | Before #472, the stop proof lived in `worktree_claims.last_stop_proof`, one slot per worktree, overwritten by the next release (pre-#472 `writer_lock.ex:439`) | The stop fact was stored on the occupancy row, not on the incarnation | **S1-4** (no incarnation identity, so the fact had nowhere immutable to live) + **S1-3** (replay read mutable state) | review F2; #472 backfill leaves overwritten history out (`20261225000000_immutable_run_stops.exs:24–26`) |
| **0039 stop 2:** the same live run can be relaunched with a new `launch_id`, so a fact per run would strand or reject the relaunch | `acquire!` accepts a new launch for a live run under an identical fence. The terminal names no launch | The review's `run_stops(run_id PK)` assumed one process per run | **S1-4** (run:launch is 1:N, fence and terminal have no launch) + **S2-5** (a stop does not end the run) | [P-A], [P-G], [P-D] |
| **0039 stop 3:** a GDD writer on an unbound task is admitted with no physical claim; its pause stores a run id that terminal settlement never opens | Admission binds occupancy only for bound tasks. Pause falls back to `List.first(active writers)` with launch `nil`. The barrier opens only on a `run_stops` row, which needs a claim | Occupancy depends on binding, and the barrier is stored state | **S1-1** (occupancy split, product cannot bind) + **S1-2** (end ≠ stop) + **S3-2** | [P-B], [P-N], [G-CWD] |
| **0039 stop 4:** a real switch followed by a claim and a release reuses the same `(run_id, launch_id)` with different receipts; both proofs are kept and the drain still passes | After the switch completes, the source run is still live (`switches.ex:617–696` writes no `runs` row). Before #472, `acquire!` let it re-bind its old launch with a new `receipt_id` | `receipt_id` is a second incarnation identity minted on its own, and the stop fact had two stores (handoff and claim) | **S1-4** (two identities for one incarnation) + **S1-2/S2-5** (switch source never ends) + **S3-6** (overlapping proof models) | [P-K], [P-D]; pre-#472 `acquire!` cond (`5c5ae321^:writer_lock.ex:315–331`) has no stopped-launch guard |
| **#448 defect 1:** exact release replay rejected after a lost ACK | Replay compared against the claim row, which a successor or a switch completion had already rewritten | Idempotency on mutable state | **S1-3** + **S1-4** | `e175b848` message: "exact historical authenticated release replay … without disturbing a successor writer" |
| **#448 defect 2:** pause barrier stranded by release-before-pause | The pause target came from "active writer runs", which never end. The barrier was cleared by hand on each release path (review F7) | The barrier is stored, not derived, and is computed from a liveness predicate that never changes | **S1-2** + review F7 | `e175b848` message: "pausing in the switch `stop_proven` window cannot strand…" |
| **#444 → #446 / #447 (+8,078 / +6,082 lines)** | #444 changed the format of the mutable `last_stop_proof` slot. In-flight daemons replay releases whose acceptance depends on that slot. So a drain, an attestation and a rehearsal were needed before the format could change | Replay correctness depended on a mutable stored format, and "in-flight" had no protocol definition | **S1-3** + **S1-2** (no run end, so "drained" cannot be computed from Control state alone and needs daemon SQLite attestation) | `ccd08661` (156 files), `8c5006fa` (21 files); 0035a/b |
| **0042 (#475) models "two launches of one run"** | The model makes the relaunch a design element. `markReady` can neither fail nor is it required to happen, so liveness never covers a stopped process whose evidence never becomes ready. That is exactly the unbound wedge | It models the implementation, not a specified protocol | **S1-4**, **S1-1** | `0042:11–29`; `release_seam.qnt:74–77,163–173`; [G-E2E] |
| **0034b needs a test-only requeue** to reach `generation = 2` | Production never returns a request to `pending` after its run ends | No run end and no requeue transition | **S1-2** | `workrooms_epoch_budget_test.exs:356–358,693–698` |
| **0034d (#478, merged after the evidence revision) pins launches `a`, `b` and `d` of one run** | Its stop/pause test binds the task by SQL in `setup`, builds runs with the `run` fixture, and claims and releases three launches of one run through `WriterLock` | The goal can only be tested in the fixture world, because the product cannot bind a task. The test then encodes the relaunch as protocol | **S1-1** (binding only by SQL) + **S1-4** (multi-launch run) | `workrooms_driver_stage_intents_test.exs:46–54,501–567,666–690` |

Every row reduces to the same three missing protocol elements:

- **occupancy acquired as part of admission, on a task the product can bind;**
- **an end transition on every path;**
- **an incarnation identity on the fence and on the end transition.**

### 3.2 The meta-cause

**1. No written protocol spec. The v1 spec was not carried into v2.**

- `docs/protocol-v1.md` (1,203 lines) defined all of the following:
  - identities, including a **daemon-minted `claim_id` for one claim-and-launch intent** (`:25`);
  - idempotent claim retry (`:313–317,370–374`);
  - lease renewal (`:229–233,400–402`);
  - an expiry reaper (`:70–71,93–94,1188–1189`);
  - "a retry or reclaim creates a new `run_id`" (`:74`).
- v2 replaced it with three things:
  - TypeSpec wire models, which give shapes but no semantics;
  - invariants I1–I4;
  - one state table with no run end, no launch, no lease renewal and no binding (`collaboration-and-context.md:139–150`).
- The manifest says `natural_key` for 34 routes and never defines one key.
- The glossary gives "run" two meanings:
  - **Run** is "one concrete execution attempt" (`GLOSSARY.md:41–43`);
  - **Supervised Run** is "one OS process-tree execution", and its entry says *Avoid: Launch path* (`:75–77`).
  - Meanwhile the code carries `launch_id` through 56 Control lines and 209 daemon lines.

**2. Semantics accreted path by path.**

- `launch_id` arrived in #375 and #376 (Goals 0012 and 0013) as a daemon-local incarnation guard. Control took it as an optional, defaulted field.
- #448 added cross-path replay. 0039 made `launch_id` the primary key of the stop fact and of the pause barrier. 0040 proposes making it, and a separate `receipt_id`, mandatory on the wire.
- Each step made a local rule global without a document saying what a launch *is*. That is why each 0039 attempt met a case nobody had written down.
- The roughly 494 lines of `P1/P2` review tags in production code (S3-8) are the trail of this process. `quality.md:57–61` added a stop rule after #449 and #447 for exactly this reason.

**3. Tests and models encode assumptions, not observed behavior.**

| Artifact | What it assumes | What production does |
| --- | --- | --- |
| `GraphFixtures.run/4` (`graph_fixtures.ex:121–177`) | Inserts a `running` run with a lease and session `"session-" <> run_id`. No admission | Admission inserts `claimed`. The session may be seeded |
| `GraphFixtures.claim/3` (`:267–277`) | `launch_id: "launch-" <> run_id` | The daemon's launch is random hex, so the defaults coincide only in tests |
| 0034a–c (#473/#476/#477) | 16 fixture runs, 12 `admit_next`, **0** worktrees or claims. Multi-turn runs (`workrooms_steer_settlement_test.exs:255,284`) | The daemon starts exactly one turn per admission (`workroom.go:382`, the only `StartTurn` caller) |
| 0034d (#478) | Task bound by SQL in `setup` (`workrooms_driver_stage_intents_test.exs:46–54`). Three launches of one run (`:501–567`) | The product cannot bind. No portal path produces a second launch of one run |
| `e2e/stack.ts:332–353` | Binds task to worktree by raw SQL | No product binding exists |
| `e2e/cutover-rehearsal-infra.ts:843–870`, `cutover-rehearsal.ts:501–531` | Seeds runs by SQL and **hand-writes their terminals** to drain | Interactive runs never get a terminal [P-C] |
| `release_seam.qnt` (#475) | `grant` happens on Control first; `start` waits until the local lock is free | The daemon abandons the run without telling Control [G-ORD] |
| `release_seam.qnt` liveness | "ready journal" | The unbound path never becomes ready [G-E2E] |
| `run_fence.qnt` (until M3) | Crash requeue, epoch bump | Neither exists (review F3) |
| `run_fence.qnt` "progress" + `run_fence_conformance_test.exs:164` | A run can report progress under the fence, and 0033b's conformance replay checks it against `Runs.record_progress` | `record_progress` has no route. Production cannot invoke the transition that the model and its conformance test verify |
| 0039 must-fail | "drop A's ACK then release B under the same run" | One daemon cannot produce this [G-B3] |

**4. Goals were written against an assumed protocol.**

| Goal | What it says or assumes about the protocol | What the code does |
| --- | --- | --- |
| 0032 (archive) | "every protocol transition has one canonical path" | True for steer and turn-start spelling. The interactive run end has **zero** paths |
| 0033 / 0033a (archive `:9`, `:7`) | "the only protocol state that spans machines is the Run Fence with lease, bounded retries and terminal grace, and the Writer Lock that a run keeps until a same-owner Stop Proof" | Bounded retries: no requeue exists. Writer Lock: bound tasks only. "A run keeps…": the run outlives its stop proof and relaunches. Also omitted: launches, receipts, local locks and journals, all of which span machines |
| 0033 `:50` | "`pausing_until_stop_of_run_id` clears only on that run's stop proof" | A run has many stops, or none on the unbound path |
| 0033 `:50`, design §3.2 | claim "cleared only by WaitStopped proof or verified continuation" | No "verified continuation" transition exists in `control/lib`. The nearest behavior is an unverified relaunch [P-A] |
| M1 / 0036, M2 / 0037 | Formal-gate verdicts and trace conformance. 0037 states that "restart and automatic re-admission are outside the M2 replay domain" (`0037:7`) | Correct, but the replay domain is the Run Fence only. No M-goal before M4 looked at launch, occupancy or run end |
| Review §3.3 (pre-M0) | `run_stops(run_id PRIMARY KEY)` | Infeasible because of the relaunch → 0039 stop 2 |
| M3 / 0038 `:7` | "an expired run can remain active on Control without a durable terminal … liveness expects a counterexample"; "No automatic lease-expiry re-admission" | Correct description. It records the generator, then fences it off as out of scope |
| M4 / 0039 `:9–10,16` | "A new launch under the same live run can claim and release"; pin the unbound pause wedge; "Do not change admission or terminal settlement" | Preserves two defects as semantics and forbids touching the two transitions that would fix them |
| M5 / 0040 | Every stop-proof field required, including `launch_id` and `receipt_id`; "receipt identity generated once as UUIDv7" | Would turn the redundant second incarnation identity into permanent wire contract |
| M6 / 0041 | Replay the outbox in commit order, because a hook appends a terminal after its parent effect with a lower id at the same timestamp | **Matched the code and landed in one pass** (#474). It was written from an observed failure, with a must-fail test. That is the counter-example to the pattern above |
| M7 / 0042 | Two launches of one run; no liveness for incomplete evidence | Models current accidents as the design |
| 0034d (merged, #478) / 0034e | Pause/takeover and host rebind on tasks that have a worktree | The product cannot create such a task. 0034d's tests bind by SQL and pin three launches of one run. 0034e's will rely on fixtures too |
| 0045 | The drain is entered and exited by an operator | The drain can never report `control_drained` while zombie runs exist [P-C], [P-K] |

**5. Two worlds, and tests can only see one.** The product creates unbound tasks only. Every test that exercises claims, stops, switch, relay or pause therefore binds the task by SQL or fixture first: e2e, the cutover rehearsal, 0034d and the 0039 tests. So the protocol that gets tested and specified is the bound, multi-launch protocol. The one users run is the unbound protocol: one turn, then a wedge, with no end. No failing test can catch the gap, because no test runs in the product's world. G-E2E is the first probe that does.

**In one sentence:** every goal since 0033 has been written against the design documents' protocol, where a run is a process that holds a claim until it proves it stopped. The shipped protocol is different in both worlds: in the product's, runs neither end nor hold occupancy on Control; in the tests', one run relaunches under one fence. No document records either difference, so each goal finds it again.

---

## 4. Target protocol

### 4.1 Principles

The protocol is built on five rules.

1. **A run is one incarnation.** A run is one OS process tree, or one admitted-but-never-started attempt, on one instance.
   - A new process is a new run.
   - A warm process that continues later still gets a new run. Session continuity is carried by the native session id.
   - Nothing re-acquires a worktree under an existing run.
2. **Every identity has one minter, and the minter is the side that owns the thing named.** The daemon mints the incarnation intent before it sends anything. Control mints everything Control creates.
3. **Occupancy is part of admission.** A writer cannot be admitted without naming its physical worktree. Control's claim and the daemon's lock are the same occupancy, recorded on two sides in one fixed order.
   - The task must already be bound. Binding is an explicit, driver-consented `Bind` transition (D2). Admission never chooses a host.
4. **Every run ends.** Each end reaches one `End` transition, from one of three causes:
   - the daemon reports the outcome;
   - Control ends the run because a stop was proven (switch, pause);
   - Control's reaper ends the run when the lease and grace have expired without renewal.

   Stop is a separate, immutable physical fact, and only stop releases occupancy.
5. **Every mutating transition is keyed by an immutable fact and journaled before it is sent.** A retry with the same key returns the stored result. Barriers and inventories are derived predicates, never stored markers.

### 4.2 Identities (target)

| Identity | Minter | Format (library) | Scope | Unique in | Reuse |
| --- | --- | --- | --- | --- | --- |
| `instance_id`, `worktree_id`, `task_id`, `execution_request_id`, `switch_id`, `transfer_id` | Control | PG 18 `uuidv7()` (already the column defaults, e.g. `v2_baseline.exs:85,152,272`) | as today | global | never |
| `local_worktree_id` | daemon | `sha256(git_dir_fs_id ‖ toplevel_fs_id)` (unchanged) | one physical checkout | per instance | never |
| **`claim_id` (incarnation key)** | **daemon**, journaled in SQLite *before* `Admit` is sent | UUIDv7 via `github.com/google/uuid` `NewV7` (v1.6.0 already in `daemon/go.mod:16`) | one run | global: `UNIQUE (runs.claim_id)` | never. A retried `Admit` reuses it |
| `run_id` | Control at `Admit` | PG `uuidv7()` | one incarnation | global | never |
| `run_token` (lease token) | Control at `Admit`. Re-issued, and the stored hash rotated, on an `Admit` replay while the run is still `admitted` | 32 random bytes (unchanged) | one run's lease | global | rotated, never reused |
| `turn_id` | daemon | UUIDv7 | one turn of one run | `UNIQUE (run_id, turn_id)` on a `turns` row, or on the run itself under D9 | never |
| `transition_id` | daemon | UUIDv7, or the existing deterministic hash | one `End` | per run | exact-body replay only |
| native session id | harness, observed | opaque | provider session | n/a | Not part of identity or fence. No `"session-" <> run` default |

**Deleted:**

- `launch_id`, `receipt_id`, and the `"launch-" / "rcpt-" / "session-"` defaults;
- `runtime_epoch`;
- `generation` from the fence;
- `owner_fence` JSON equality.

With one run per incarnation and a unique daemon-minted `claim_id`, every one of these is either redundant or constant.

- **Restored v1 meaning:** `claim_id` becomes again a "daemon-generated UUID for one durable claim-and-launch intent" (`protocol-v1.md:25`). This is the smallest wire change: 11 models already carry `claim_id`.
- **Possible later simplification:** collapse the fence to `(run_id, run_token)`, with the instance taken from the credential.

### 4.3 State machines (target)

#### Run (Control authority; one row per incarnation)

| From | Transition (actor · route) | To | Idempotency key | Precondition (under lock) | Durable effect |
| --- | --- | --- | --- | --- | --- |
| none | `Admit` (daemon · `POST /workrooms/{id}/admit`) | `admitted` | `claim_id` | request `pending`; for writers the task is bound to this instance and to the named `local_worktree_id`, and the worktree is free. Otherwise `binding_required` or `binding_mismatch` (D2) | Insert run and lease. Bind the claim. Request → `admitted` |
| `admitted` | `Admit` replay, same `claim_id` | `admitted` | `claim_id` | same instance | Return the stored receipt with a fresh `run_token` |
| `admitted` | `Start` (daemon · `POST /runs/{id}/turns`) | `running` | `(run_id, turn_id)` | lease live; no `End` requested | Seed cut and turn row |
| `running` | `Publish` / `Hold` (daemon) | `running` | `(run_id, turn_id)` → stored event seq | turn open | Room event. Replay returns the stored seq |
| `admitted`, `running` | `RequestEnd(reason)` (Control: pause, switch, abort, revoke) | `ending` | `(run_id, reason)` | — | Abort command. Guards refuse `Start` from `ending` |
| any non-ended | `End(outcome)` (daemon · `PUT /runs/{id}/terminal/{transition_id}`) | `ended` | `(run_id, transition_id)` + body digest | lease live or within grace | Outcome. Request → `done`/`failed`. Approvals expired |
| any non-ended | `Expire` (Control reaper: Oban cron, already configured `config.exs:12–16`) | `ended(expired)` | `run_id` | `expires_at + grace < now` | Same as `End`. Occupancy stays until `Stop` |
| non-ended writer | `Stop(proof)` on switch path (daemon · stop-proof receipt) | `ended(stopped)` | `run_id` | proof for this run | `run_stops(run_id)` + `End` in one transaction |

**Lease:**

- `expires_at` is extended by a per-run `Renew` sent from the goroutine that supervises the run's process tree (D3). It reuses the dormant `Runs.record_progress` fence checks (`runs.ex:235–305`), plus a new route and a lease extension.
- Renewal must not ride the heartbeat. Today `runOnce` sends the heartbeat and then runs `pollAutomationTick` on the same goroutine (`report.go:727–734`). That executes GDD stages synchronously (`gdd_automation.go:386–387,418`), so no heartbeat is sent while a stage runs. The heartbeat's claim report also lists only `local_worktree_locks` (`report.go:842–845`), which GDD and read-only runs never create. v1 required renewal to be "an independent liveness lifecycle, so a blocked dispatch … cannot starve renewal" (`protocol-v1.md:230–231`).
- Renewal never revives a lease. It is refused if the lease has expired or the run has ended.

#### Task binding (Control authority)

| From | Transition (actor · route) | To | Key | Precondition | Effect |
| --- | --- | --- | --- | --- | --- |
| unbound | `Bind(instance, local_worktree_id)` (driver · portal) | bound | `(task_id, expected_driver_revision)` | caller is the driver; the instance belongs to the driver; the worktree is registered to that instance | Set `host_instance_id`, `worktree_id` |
| bound | `Relay` rebind (existing Snapshot Relay) | bound (new host) | `transfer_id` | ¬`occupied(W_source)`; consent | unchanged |
| bound | `Forfeit(instance)` (operator, or revoke) | bound, with occupancy forfeited | `(instance_id, revoke_epoch)` | instance revoked or declared lost | Write `run_stops(R, source = forfeit)` for every unstopped writer run on that instance's worktrees, and `End(R, forfeited)` |

#### Stop fact and occupancy (writer runs only)

| Fact | Transition | Key | Effect |
| --- | --- | --- | --- |
| `run_stops(run_id)` immutable | `Stop(proof)`: direct release, or switch stop proof, or `NoLaunchStop` for an admitted run that never started | `run_id` (the 0039 table with `launch_id := claim_id` until the wire bump) | Clears `worktree_claims.owner_run_id` in the same transaction |
| Occupancy `held(W, R)` | **derived:** `R` is a writer admitted on `W` and has no `run_stops` row | — | `worktree_claims` is its index, written only by `Admit` and `Stop` |
| Legacy retirement | one migration writes `run_stops(R, source = legacy_retired)` for every writer run admitted before the cutover with no stop evidence | `run_id` | Makes the derived predicates total over history. Evidence-bearing history stays in 0044's evidence set (D8) |
| Daemon lock | `Reserve(W, claim_id)` **before** `Admit`; deleted on the exact `Stop` ACK | `(worktree_id, claim_id)` | One order on every path (`report.go:365–381` is already this order) |

#### Execution request

```text
pending ──Admit──▶ admitted ──End(succeeded | stopped)──▶ done
                         └──End(failed | expired | forfeited)──▶ held_for_human   (or ──▶ pending, generation + 1, if D3 keeps I2 retries)
pending|admitted ──RequestEnd(pause supersede)──▶ superseded
```

**Retry and requeue: a fixed design rule, so this is an escalation.** I2 fixes `max_physical_attempts = 2` and a `held_for_human` end state for exhausted requests:

- `collaboration-and-context.md:63,155`;
- `architecture-and-auth.md:59`;
- the CHECK constraint at `v2_baseline.exs:259–260`.

Production never requeues, and 0038 forbids automatic re-admission "without an explicit amendment". The target keeps the rule's data and makes the choice explicit (D3):

- **Default:** no automatic requeue. An `End(failed | expired)` moves the request to `held_for_human`, the state the design already names, instead of the undesigned `failed`.
- **If the owner keeps I2 physical retries:** `End(expired)` on a request with `current_generation < max_physical_attempts` returns it to `pending`, and the next `Admit` takes `generation + 1`.

Either way, keep the `generation` column, its CHECK and its unique index (`v2_baseline.exs:299`). Only remove it from the wire fence.

### 4.4 Derived predicates, each defined once

| Predicate | Definition | Replaces |
| --- | --- | --- |
| `live(R)` | `R` not ended ∧ lease live | 17 copies of `["claimed","running","stopping"]` (S3-4) |
| `occupied(W)` | ∃ writer `R` admitted on `W` without `run_stops(R)` | `writer_active?`, `writer_active_any_instance?`, heartbeat-ignored claim |
| `pause_satisfied(T)` | ¬∃ writer run of task `T` without `run_stops` | `tasks.pausing_until_stop_of_run_id/_launch_id`, `pause_target!` (`List.first`), `pause_blocked?`, the `pause_blocked` macro |
| `resume_allowed(T)` | `pause_satisfied(T)` ∧ ¬∃ live writer run of `T` ∧ no unresolved intents | the three-way OR at `gdd.ex:286–303` |
| `drained` | ¬∃ live run ∧ ¬∃ occupied worktree ∧ ¬∃ open switch, relay or intent; plus the daemon journal attestation | inventory residual lists; runbook SQL (S3-4) |

Each predicate ships as one Ecto query function plus one SQL view, so the inventory, the runbook and the tests read the same definition.

**These predicates are total only if every writer run eventually gets a `run_stops` row.** Today that is false for three sets:

- pre-upgrade history that 0039 deliberately left out (`0039:11,16`);
- interactive zombies;
- runs whose instance is gone, for which `invalidate_instance_children!` only shortens leases (`accounts.ex:483–513`).

The `legacy_retired` migration and the `Forfeit` transition (§4.3) close those sets. Without them, `occupied` and `pause_satisfied` would read "occupied" forever on every worktree with history. `Expire` alone does not help: it ends a run but writes no stop.

### 4.5 Delivery

- **Journal before send.**
  - Every daemon→Control mutation (`Admit`, `Start`, `Publish`/`Hold`, `End`, `Stop`, switch receipts) is a row in the sequenced outbox (#474) before the first send.
  - Replay is by sequence.
  - The ACK is a 2xx whose body equals the stored result.
  - `Admit` and `Publish` join the outbox. Today they are the two unjournaled transitions [P-E, P-F].
- **One response contract per error.** Each wire error code has one retry disposition and one daemon action, defined in the spec table and not at call sites.
  - Delete the `claim_error/1` catch-all (`worktrees.ex:240`) and the any-409 tolerance (`workroom.go:622–627`).
  - Add distinct codes for "no occupancy to release" and "binding mismatch".
- **Reconciliation.**
  - Control reads the heartbeat's per-worktree claim report.
  - When the report diverges from `occupied(W)`, Control records a reconcile request for that run, which drives the daemon to replay its journal.
  - The divergence is never treated as stop evidence.
  - The report needs the heartbeat to keep running. So D3's decoupling of renewal from `pollAutomationTick` applies to the heartbeat too: run GDD stages on their own goroutine.

### 4.6 Every path is a sequence of the same transitions

| Path | Sequence | What changes versus today |
| --- | --- | --- |
| Interactive turn | `Reserve` → `Admit` → `Start` → `Publish` → (process exits) `Stop` → `End` | The daemon sends `End` after publish. `Reserve` comes before `Admit` (removes G-ORD) |
| Bind | driver `Bind` in the portal, once per task | New: the only way a task gets a host, besides Relay. Interactive and GDD writers on unbound tasks are refused with `binding_required` (D2/D7) |
| GDD writer stage | `Reserve` → `Admit` (bound task only) → `Start` → effects + per-run `Renew` → `Stop` → `End` | The local lock exists. `worktree_path` is resolved from `local_worktree_id`, not `display_path`. The stage runs off the heartbeat goroutine |
| Operator CLI `symmetryd launch` / `claim` / `release` | None: deleted (D1 stage 1). Operator recovery stays `symmetryd recover` | Deletes the second launch minter (P-L), the relaunch generator (P-A, G-B2), and later `POST /worktree-claims` (D1 stage 2) |
| Agent Switch | `Initiate` → source `RequestEnd(switch)` → source `Stop(proof)` = `ended(stopped)` → `Complete` → target `Reserve` → `Admit` … | The source run ends at its stop. It cannot reclaim (P-D, P-K) |
| Pause & Take Over | for each live writer run: `RequestEnd(pause)`. Resume when `resume_allowed` | No stored target. The unbound wedge disappears, because every writer has occupancy |
| Snapshot Relay rebind | requires ¬`occupied(W_source)`. Changes the binding | unchanged |
| Lost ACK, any step | Replay with the same key returns the stored result | `Admit`, `Publish` and `Start` gain keys |
| Daemon restart | Replay the outbox and release journal. Reconcile from the heartbeat. A `started` lock row whose tree the OS proves gone (Windows Job Object closed; on POSIX only with a proof, `0038:7`) becomes `Stop`. Otherwise it waits for `Expire` and operator `Forfeit` | Leases are renewed only by supervisors of trees the OS proves alive |
| Instance revoked or lost | `Forfeit(instance)` → `run_stops(source = forfeit)` + `End(forfeited)` for each writer run | New. Today revocation only shortens leases, and occupancy stays forever |
| Lease loss | `Expire` (reaper) → request `held_for_human` (or requeue under I2, D3). `Stop` arrives later from the journal | Interactive zombies end within lease + grace |
| Drain / cutover | Wait for `drained` | No hand-written terminals in the rehearsal |

### 4.7 One authority per fact

| Fact | Authority | Everyone else |
| --- | --- | --- |
| Run exists, run outcome, lease | Control | reads |
| Process tree stopped | Daemon proof → Control `run_stops(run_id)` | reads |
| Occupancy | Control (`Admit` / `Stop`) | The daemon lock is a reservation and a journal, reconciled by heartbeat |
| Lease renewal | Control, on the supervising daemon goroutine's per-run `Renew` | — |
| Task ↔ worktree binding | Control. Set only by the driver's explicit `Bind`; changed only by Relay | — |
| Incarnation identity | Daemon (`claim_id`) | Control stores it uniquely |

### 4.8 Owner design rules, applied

- **Library first:**
  - UUIDv7 from PG 18 `uuidv7()`, Ecto 3.15 `Ecto.UUID` (`version: 7` supported), and Go `google/uuid` `NewV7`;
  - Oban Cron for the reaper;
  - `Ecto.Enum` plus PG `CHECK` for `runs.state` and `execution_requests.state` (today plain strings, `runs/run.ex:21`, `runs/execution_request.ex:23`);
  - StreamData for transition-table conformance.
- **No regex or hand-written string parsing in guards.** These sites go:
  - the `"session-" <> run_id` comparison (`switches.ex:401,405`);
  - the `"launch-"/"rcpt-"` defaults;
  - the outbox kind `SplitN` parsing (`replay.go:55–61`, replaced by typed columns);
  - `seed_payload->>'switch_id'` joins (replaced by a `switch_id` column on the request);
  - canonical-JSON fence equality (replaced by typed columns).
- **Fewer lines.** Identity plumbing that goes away, measured as `rg -c` lines:
  - `launch_id`: 56 Control + 209 daemon + 9 spec;
  - `receipt_id`: 34 + 173 + 8;
  - `runtime_epoch`: 61 + 173 + 10.

  Also removed: the pause-target code and its two columns; the legacy replay chain after 0044; the release proof's dual-spelling validator (`writer_lock.ex:757–789`); three per-path no-launch settlement helpers (`workroom.go:269–298`, `workroom_runtime.go:747–830`, `launch.go:130–157`) folded into one `NoLaunchStop`.

  Also removed: the operator CLI commands `symmetryd launch`, `claim` and `release`, and the `POST /worktree-claims` route.

  The net effect is a reduction **[inference]**. The added code is:
  - the reaper job;
  - `Reserve`-before-`Admit` on two paths;
  - the per-run `Renew` route (on top of the existing `record_progress`) and moving GDD stages off the heartbeat goroutine;
  - the portal `Bind` action;
  - `Forfeit` and the `legacy_retired` migration;
  - the outbox entries for `Admit`/`Publish`.
- **One source of truth per fact:** the §4.7 table, plus the §4.4 predicates.

### 4.9 Relation to the review's §3.3

The review proposed `run_stops(run_id PRIMARY KEY)`. That proposal is correct *in this target*, where a run is one incarnation. It was infeasible against the shipped protocol, which is exactly what 0039 stop 2 found. #472's `(run_id, launch_id)` key is the correct adaptation to today's identities. Under D1 it collapses back to one row per run.

---

## 5. Impact on in-flight and remaining goals

### 5.1 The 0039 narrowing (#472): keep the code, amend the contract

#472 landed on `main` at `5c5ae321`.

**Keep these.** Under today's identities they are correct and needed:

- the immutable `run_stops` fact;
- exact replay from immutable evidence;
- the stopped-launch re-acquire guard (`writer_lock.ex:317`);
- the barrier derived from the fact;
- the evidence-only backfill.

The goal text turns two defects into contract. Amend it as follows. These are documentation changes only.

- **0039 Contract, "A new launch under the same live run can claim and release with its own launch ID"** (`0039:9`).
  - Re-label this as *current behavior, slated for removal by the run-incarnation goal*, not as a guarantee.
  - Reason: under D1 a new process is a new run. The only generators are operator CLI commands no product path calls, and Control seams on SQL-bound tasks (S1-4).
- **0039 Contract and Done-when, "preserve the existing fail-closed guard … do not treat terminal settlement as stop evidence"** (`0039:10,16`; test `gdd_takeover_test.exs:820`).
  - Re-label this as a *known permanent wedge [P-B]*.
  - Name the fix: D2's explicit `Bind` plus `binding_required` at admission, with D7 as the interim.
  - Keep the test, but treat it as pinning the defect: rename it to say so, so that the next goal flips it instead of preserving it.
- **0039 must-fail, "Drop A's ACK, then release successor launch B under the same run"** (`0039:17`).
  - Record that the daemon's acquire path cannot produce this sequence [G-B3]. The switch-import lock delete (`state/relay.go:488–497`) is unprobed.
  - The test drives Control directly, which is fine for a Control-only goal, but it must not be cited as a daemon behavior.

**Verdict on the narrowing: land as is (it has landed), amend the text, and do not extend it.** No code change is needed in #472. The one code change that follows from it is D1 stage 1 (§7): close the relaunch at the source, so that the per-launch key stops mattering.

### 5.2 Remaining goals

| Goal | Status | Impact | Recommendation |
| --- | --- | --- | --- |
| **0040 (M5)** one wire StopProof | provisional | Its Done-when makes `launch_id` and a separate UUIDv7 `receipt_id` required everywhere. That cements the two-identity incarnation (S1-4). | **Rewrite before activation.**<br>• One `StopProof` model (keep).<br>• Fields: `run_id, claim_id, os_mechanism, wait_stopped` only.<br>• Delete `launch_id`, `receipt_id`, `owner_session_id`, `generation`, `runtime_epoch` from stop proofs at the same wire bump as D1.<br>• Must-fail: a proof naming an unknown `claim_id` is rejected. |
| **0041 (M6)** outbox sequence | completed (#474) | Prerequisite for §4.5. | Extend in a new goal: journal `Admit` and `Publish` through the same outbox. |
| **0042 (M7)** release-seam model | **model merged in #475; README still lists the goal as `ready`** | The model's domain is "one daemon, one worktree, two launches of the same run". `grant` precedes `start` with an implicit wait. This verifies a seam the target deletes, and it misses G-ORD and the unbound wedge. Precisely, the liveness gap is this:<br>• `markReady` has only the guard `journal == "proof"` (`release_seam.qnt:74–77`), so evidence can never fail;<br>• `markReady` is absent from `fairDelivery` (`:163–166`), so it is never required to happen;<br>• both liveness properties are conditioned on `stopped` or `ready` (`:168–173`).<br>So the model never claims that a stopped process's journal becomes ready, which is exactly where G-E2E gets stuck. | **Freeze it (D0). Do not grow it.** Leave the merged model as the record of the current seam. When the run-end and occupancy goals land, replace its domain:<br>• two runs and one worktree;<br>• `Reserve` precedes `Admit`;<br>• `End`, `Expire` and `Forfeit` are actions;<br>• evidence can fail;<br>• liveness: every admitted run is eventually `ended` and every occupied worktree is eventually free, under fair delivery, fair reaper and fair operator forfeit. |
| **0043 (M8)** retire bridge | provisional | Unaffected. The hand-written terminals in the rehearsal (`cutover-rehearsal.ts:501–531`) show the drain needs run end; they go away once 0047 (§5.3) lands. | Keep. Add: the retained rehearsal must not write terminals or rows by SQL. |
| **0044** historical stops | provisional | Under D1, the fact is per run. Pre-upgrade history can have several launches per run, and colliding receipts. | Treat history as an **evidence set**, not one fact:<br>• `run_stops_legacy(run_id, launch_id, receipt_id, source, proof)` is append-only and never chooses a winner (D8);<br>• replay of a pre-upgrade receipt matches any row in the set;<br>• writer runs with no evidence at all get the `legacy_retired` fact (§4.3), so the derived predicates (D4) stay total;<br>• then delete `last_stop_proof`, `stop_receipt_sha256` and the legacy chain as planned. |
| **0045** default-deny drain | provisional | The drain can never report drained while zombie runs exist [P-C, P-K]. | Add a prerequisite: the run-end goal (§5.3). Otherwise the default-deny drain is unreachable in production and still needs hand terminals. |
| **0034a–c** | completed (#473/#476/#477) | All fixture-driven: 16 runs, 12 admissions, **0** worktrees or claims. Multi-turn runs that the daemon never produces. | Keep. Add one admission-path test per invariant when D1/D2 land. |
| **0034d** driver seat & GDD intents | **merged in #478** after the evidence revision; README still lists it as `ready` | Its stop/pause test (`workrooms_driver_stage_intents_test.exs:501–567`) binds the task by SQL and pins launches `a`, `b` and `d` of one run. That encodes S1-4's relaunch as protocol. The intent and driver-CAS tests are sound and unaffected. | Keep. When D1 stage 1 lands, rewrite that one test to two runs with one launch each. That is one test, not the goal. Record in the goal text that its writer cases run on SQL-bound tasks. |
| **0034e** snapshot relay | ready | Rebind requires a bound task, and the product cannot create one. Tests will bind by fixture. | **Hold** until D2's `Bind` exists. Then the relay is the only rebind path, and it is tested through real admission. |

### 5.3 New goals, in order

The README says the next unsuffixed goal number is `0046`. The numbers below are proposals.

1. **0046: Written protocol spec and conformance seam** (docs plus one test; no behavior change).
   - Write §6 into the repo.
   - Add `x-idempotency-key` and `x-transition` extensions to every daemon route in TypeSpec.
   - Add one ExUnit conformance test that walks the transition table through public seams, with one row per transition, so that a route with no table row fails the gate.
2. **0047: Explicit binding, and one launch per run** (Control, portal and daemon CLI; no wire bump; D2, D7, D1 stage 1). This can run in parallel with 0046.
   - **Bind:** a portal `Bind` action for the driver, choosing one of the driver's instances and registered worktrees.
   - **Refuse unbound writers:** `binding_required` for interactive *and* GDD writer admission and for `resume_gdd` on unbound tasks.
   - **One launch per run:**
     - `acquire!` refuses any run that already has a `run_stops` row, not only the same launch (`writer_lock.ex:317`);
     - delete the local re-acquire path that erases receipts (`state/harness.go:697–703`);
     - delete the operator CLI commands `symmetryd launch`, `claim` and `release` (`serve.go:29–37`, `main.go`).
   - **Must-fail:** these flip:
     - G-E2E: the turn is refused, not wedged;
     - G-CWD;
     - P-N;
     - P-B for new tasks;
     - P-A, P-G and P-L.
     0039 stops 2 and 4 become impossible by construction.
3. **0048: Every run ends** (Control and daemon; no wire bump; D3, D9).
   - The daemon sends `End` after an interactive publish and after a switch-source stop. Switch stop ends the source run.
   - Per-run `Renew` from the supervising goroutine (route on top of `record_progress`, with lease extension). Move GDD stage execution off the heartbeat goroutine.
   - The Oban reaper. `Forfeit(instance)`. Request end states (`done`, `held_for_human`, and requeue only if D3 keeps I2 retries). `Ecto.Enum` + CHECK on both state columns. Nothing moves `stopping` back to `running`.
   - Must-fail: P-C, P-C2, P-K and P-M flip, plus a GDD stage longer than one lease.
4. **0049: Occupancy and admission delivery** (wire bump; D1 stage 2, D6).
   - The daemon mints `claim_id`, journals it, then `Reserve`, then `Admit(local_worktree_id)`.
   - Delete `POST /worktree-claims`, `launch_id`, `receipt_id`, `runtime_epoch`, and the defaults.
   - `Admit` and `Publish` are journaled and replayable.
   - Must-fail: P-D, P-E, P-F, P-H and G-ORD flip.
5. **0040 (rewritten)** lands inside or right after 0049, at the same wire bump.
6. **0042 replacement model** after 0049, against the spec's tables.

### 5.4 The release-seam model (0042)

- The merged `release_seam.qnt` is internally consistent and its negative controls are real. Its purpose is to check that *the shipped* release/ACK seam is safe for two launches of one run. Under the target, that seam does not exist.
- Do not add launch or receipt detail to it, and do not let it become the reference for 0040.
- Three of its assumptions should be stated as known divergences from production in `0042`'s "Purpose and bounds":
  - `grant` happens before `start`, but production can abandon the run [G-ORD];
  - `markReady` cannot fail and is not fair, so liveness never covers a stopped process whose evidence never becomes ready. The unbound path is exactly that case [G-E2E];
  - two launches of one run exist only on operator CLI and SQL-bound paths (S1-4).

---

## 6. Protocol spec: where it lives and what it contains

**Location:** `contracts/protocol.md`, next to `contracts/spec/*.tsp`, with a link from `contracts/README.md`, `docs/design/README.md` and `docs/goals/README.md`.

**Rationale:**

- `contracts/` is the one place AGENTS.md calls "the only binding protocol".
- The spec states the *semantics* of the models that live beside it.
- `docs/protocol-v1.md` stays as history.

**Rules for the spec:**

- Any goal that touches a cross-boundary fact must cite the spec section it changes.
- A change to the spec needs the same independent review as a wire change (AGENTS.md "Necessary contract changes").

### 6.1 Outline

1. **Scope and authority.** Lists which facts cross the boundary and which side owns each (the §4.7 table).
2. **Identities.** For every identity: minter, format and library, scope, uniqueness constraint (as DDL), reuse rule, and the wire field names that carry it. Defaults and sentinels are forbidden.
3. **State machines.** One table per entity (run, request, stop fact, occupancy, switch, relay, intent), written as transition rows: `from · transition · actor · route · idempotency key · preconditions · effects · to`. Each table gets a diagram.
4. **Derived predicates.** `live`, `occupied`, `pause_satisfied`, `resume_allowed` and `drained`, each with its single Elixir function and SQL view name.
5. **Delivery.** For each route:
   - journal-before-send;
   - key;
   - replay result;
   - every error code with its retry disposition and the required daemon action;
   - ordering rules.
   Explicitly listed: `Reserve` before `Admit`; `Stop` before the local lock is freed; renewal never revives.
6. **Paths.** Every product path written as a transition sequence (the §4.6 table): bind, interactive, GDD, switch, pause, relay, restart, lease loss, instance loss, drain. Each path names the product entry point that reaches it. A path reachable only by SQL or an unused CLI is marked as not part of the protocol.
7. **Invariants.** I1–I4 restated over the tables, plus:
   - **E1 (end):** every admitted run reaches `ended`.
   - **E2 (free):** every occupied worktree is eventually free, under fair delivery, reaper and operator forfeit.
8. **Conformance.** The test, model and gate that keep code equal to the tables.
   - A TypeSpec route without `x-transition` fails `--group contracts`.
   - A transition row with no route (like today's `record_progress`) also fails.
   - Conformance tests enter through admission on a task bound by the product's `Bind`, never by SQL.
9. **Change log.** One line per protocol change, with the PR and goal.

### 6.2 Key table drafts

**Identity table** (§2 of the spec): see §4.2. Each row adds the DDL constraint, for example `ALTER TABLE runs ADD CONSTRAINT runs_claim_id_key UNIQUE (claim_id)`.

**Run transitions** (§3 of the spec): see §4.3. Example of the required row format:

| From | Transition | Actor · route | Key | Preconditions (locked) | Effects | To | Errors (retry) |
| --- | --- | --- | --- | --- | --- | --- | --- |
| — | Admit | daemon · `POST /workrooms/{w}/admit` `{claim_id, request_id?, local_worktree_id?}` | `claim_id` | request pending · instance active · not draining · writer ⇒ task bound to this instance and worktree, worktree free | run + lease; request admitted; writer ⇒ `worktree_claims` | admitted | `no_runnable_request` (never) · `worktree_claimed` (after_refresh) · `binding_required` (never) · `binding_mismatch` (never) · `cutover_drain_active` (after_refresh) |
| admitted | Admit (replay) | same | `claim_id` | same instance | none; re-issue `run_token` | admitted | — |
| admitted/running | Renew | daemon supervisor · `POST /runs/{r}/progress` (new route on `Runs.record_progress`) | `(run_id, observed_room_seq)` | lease live; not ended | `expires_at := now + ttl` | unchanged | `lease_expired` (never; the supervisor stops the tree) |
| admitted/running | End | daemon · `PUT /runs/{r}/terminal/{t}` | `(run_id, transition_id)` | lease live or in grace | outcome; request `done` or `held_for_human` | ended | `terminal_already_settled` (never) · `terminal_grace_expired` (never) |
| non-ended | Expire | Control · Oban cron | `run_id` | `expires_at + 480 s < now` | as End(expired) | ended | — |
| non-ended writer | Forfeit | operator, or instance revoke | `(instance_id, revoke_epoch)` | instance revoked or declared lost | `run_stops(source = forfeit)` + End(forfeited) | ended | — |

**Delivery table** (§5 of the spec):

| Route | Journal | Key | Replay returns | Lost-ACK proof |
| --- | --- | --- | --- | --- |
| admit | outbox `admit:{claim_id}` | `claim_id` | stored receipt + fresh token | P-E flips |
| turns | outbox `start:{run}:{turn}` | `(run_id, turn_id)` | stored seed receipt; closed turn ⇒ `turn_closed` | P-J flips |
| room-messages | outbox `publish:{run}:{turn}` | `(run_id, turn_id)` | stored `{seq}` | P-F flips |
| terminal | outbox (exists) | `(run_id, transition_id)` | stored receipt | exists |
| release / stop-proof | journal (exists) | `run_id` | stored fact | exists |

**Derived predicate table** (§4 of the spec): see §4.4.

---

## 7. Owner decisions

| # | Decision | Options | Recommendation | Why |
| --- | --- | --- | --- | --- |
| **D0** | Freeze protocol-touching goals until a written spec exists | (a) freeze 0040, 0042 (still `ready` in the README), 0034e and new run/claim work until 0046 lands; (b) continue | **(a)** | Every recent goal rediscovered an unwritten rule. 0046 is documentation and one test, so the freeze is short. 0047 (binding and one launch per run) is the exception: it can run alongside, because it removes paths instead of adding rules. |
| **D1** | Run : incarnation cardinality and the incarnation minter | (a) **1 run = 1 incarnation, in two stages.** Stage 1, no wire bump: `acquire!` refuses any run with a `run_stops` row; delete the receipt-erasing re-acquire; delete the `launch`/`claim`/`release` CLI. Stage 2, at the next authorized bump: daemon-minted `claim_id` (UUIDv7) is the journaled admission key; delete `launch_id`/`receipt_id`/`runtime_epoch`. (b) keep run:launch 1:N and make `launch_id` required in the fence and terminal (0040 path). (c) status quo | **(a), staged** | Stage 1 removes 0039 stops 2 and 4 by construction now, with only deletions and one guard. Stage 2 then restores v1's daemon-minted claim intent at a bump the project would take anyway for 0040. Under (b), every fact and barrier keeps a 2-part key, and run end still names no process. |
| **D2** | Where occupancy and binding come from | (a) Control binds an unbound task on the first writer admission; (b) **an explicit, driver-consented portal `Bind`; admission refuses unbound writers with `binding_required` on both interactive and GDD paths**; (c) status quo (unbound writers have no Control occupancy) | **(b)** | (a) is a host race. Unbound GDD stages are listed to every instance of every team member (`gdd/grants.ex:160–174`), and interactive admission needs only room membership (`admission.ex:71`). So the first daemon to poll would take the task onto its machine without the driver's consent. The design makes host change a consented action (`collaboration-and-context.md` §6). (b) costs one portal action, and removes the unbound wedge, G-CWD and P-H. |
| **D3** | Liveness: lease renewal, expiry, and I2 retries | (a) heartbeat renews the leases of locally live runs; (b) **per-run `Renew` from the supervising goroutine, on a routed `record_progress` with lease extension, plus the Oban reaper and `Forfeit`**; (c) status quo (10-minute hard cap; zombies). **Retries:** (i) **no automatic requeue; exhausted or expired requests go to `held_for_human`**; (ii) keep I2's `max_physical_attempts = 2` requeue | **(b) + (i)**, escalated | (a) would starve during GDD stages: `pollAutomationTick` runs stages synchronously on the heartbeat goroutine (`report.go:727–734`), and the heartbeat's claim report covers only local locks. v1 required an independent liveness lifecycle (`protocol-v1.md:230–231`). (i) amends a fixed design rule (I2, `collaboration-and-context.md:63,155`), so it needs explicit approval. Either way, `generation` stays as a column. |
| **D4** | Pause barrier representation | (a) **derived `pause_satisfied(T)`, scoped to runs admitted after the cutover, with `legacy_retired` and `Forfeit` facts making it total; drop the `pausing_until_stop_of_*` columns**; (b) keep the stored `(run, launch)` target (0039) | **(a)** after D1/D2/D3 | With every writer bound, every run ending and every lost instance forfeitable, the stored target has nothing left to add. It is the field that has stranded twice (#448, P-B). Without the scope and the two facts, a derived barrier would wedge every worktree that has history. |
| **D5** | Spec location and enforcement | (a) **`contracts/protocol.md` + `x-idempotency-key`/`x-transition` TypeSpec extensions + one conformance test**; (b) `docs/design/protocol.md` (prose only) | **(a)** | Keeps semantics beside the binding wire, so the gate can enforce coverage. |
| **D6** | Echo and constant fence fields | (a) **drop `runtime_epoch`, `generation`, and the incarnation echoes from mutating models at the D1 stage-2 wire bump; keep the `generation` column, its CHECK and its unique index**; (b) keep for compatibility | **(a)** | One bump instead of two. v2 already retires older daemons with `protocol_version_mismatch`. The column keeps I2's data either way. |
| **D7** | Interim, before `Bind` ships | (a) **refuse `resume_gdd`, GDD writer stage admission *and* interactive writer admission on unbound tasks (`binding_required`); keep 0039's fail-closed pause**; (b) keep today's behavior | **(a)** | A small change. It turns the G-E2E wedge into a visible error, and removes G-CWD and the P-B wedge for new work. Until `Bind` ships, the cost is that interactive writers are refused on every task, which is honest: today they work once per worktree. |
| **D8** | 0044 historical collisions | (a) **append-only evidence set per `(run_id, launch_id, receipt_id, source)`; replay matches any member; never pick a winner**; (b) choose one proof by rule | **(a)** | No authority rule can tell two authenticated proofs apart. An evidence set keeps replay behavior and needs no owner tie-break. |
| **D9** | Interactive run granularity | (a) **one run per turn: the daemon ends the run after publish (the process exits per turn today)**; (b) long-lived run with many turns, requiring renewal and an explicit end | **(a)** | Matches what the daemon does (one `StartTurn` per admission, `workroom.go:382`). (b) is a feature, not a fix. Choose it only with D3 and the "verified continuation" rule written into the spec. |

**Escalation note (AGENTS.md "Do not change a fixed design decision silently").** D1, D2, D3, D4, D6 and D9 amend design text. This report does not change those designs. It documents the conflicts below and proposes the smallest amendments. Each amendment needs owner approval.

| Design text | Conflict with the code |
| --- | --- |
| `collaboration-and-context.md` §3.2 "claim retained … until same-owner WaitStopped or verified continuation" | No continuation transition exists. Relaunch is unverified. |
| §7 state table | No run end, no binding, no lease renewal. |
| §3.1 item 4 and I2: `max_physical_attempts = 2`, exhausted → `held_for_human` (`:63,155`); `architecture-and-auth.md:59` | Production never requeues, and requests have no end state. D3(i) would make "no automatic retry" explicit and reuse `held_for_human` as the request end state. |
| `protocol-v1.md:230–231`: renewal as an independent liveness lifecycle | v2 has no renewal. D3(b) restores the v1 rule. |
| §6: host change is a consented, candidate-bound action | D2(b) adds a second consented host action, `Bind`, for unbound tasks. |
| `GLOSSARY.md` "Run" / "Supervised Run" | Two meanings for one id. |

---

## 8. The protocol as implemented (reconstruction)

This section reconstructs, from code, what each side actually does. Sections 1–3 cite it, §4 replaces it, and §6 turns the same tables into the proposed spec.

### 8.1 Entities and identities

| Identity | Minted by (file:line) | Scope / lifetime | Unique in | Reused or reassigned? | Notes |
| --- | --- | --- | --- | --- | --- |
| `instance_id` | Control, at enrollment (PG `uuidv7()` default, `v2_baseline.exs:85`; upsert by `(owner_user_id, machine_fingerprint)`, `accounts.ex:398–430`) | One enrolled machine, for its whole life | Global | Re-enrollment keeps the id (`accounts.ex:445–448`) and rotates the token | Stable. Not the v1 "daemon instance per start" (`protocol-v1.md:19`) |
| `local_worktree_id` | Daemon: `sha256(git_dir_fs_id ‖ toplevel_fs_id)` (`worktreeid.go:69`) | One physical checkout on one host | Per instance (`worktrees_instance_local_identity`) | Never | Content-addressed, so it cannot be minted twice |
| `worktree_id` (Control) | Control: `uuidv7()` on registration (`v2_baseline.exs:152`, `worktrees.ex:261–281`) | One registered checkout | Global | Never | The `(instance_id, local_worktree_id)` mapping is 1:1 |
| `task_id` | Control (`tasks.ex:117`) | One task | Global | Never | `host_instance_id` and `worktree_id` binding is mutable. Only Snapshot Relay writes it (`snapshot_relay.ex:826–832`); product creation never does |
| `execution_request_id` | Control (`admission.ex:510`; idempotent by `(workroom, cause_event_seq, target_profile, reconcile_attempt)`, `v2_baseline.exs:253–257`) | One logical wake/stage/steer intent | Global | `state` is mutable and has no terminal value | `current_generation` bounds physical attempts, but nothing requeues (`admission.ex:485–498`) |
| `run_id` | Control, at admission (`admission.ex:131`) | Supposed to be one attempt. Is actually attempt **and** all its incarnations **and** the occupancy owner | Global | **Never reused, but reassigned meaning:** many launches, many turns, the switch source after completion | Ends only via terminal (`runs.ex:108–140`) |
| `claim_id` | Control, at admission (`admission.ex:132`) | Same as the run | Global | Written only at admission (`:162,184`) | **An alias of `run_id`.** v1's daemon-minted claim intent (`protocol-v1.md:25,313–317`) was lost |
| `generation` | Control (`admission.ex:485–498`) | Physical attempt number per request (≤ `max_physical_attempts` = 2) | Per request (`unique_index(:runs, [:execution_request_id, :generation])`) | Production never retries, so it is always 1 **[code]** | Bounded by a CHECK constraint (`v2_baseline.exs:259–261`) |
| `runtime_epoch` | Constant `0` (`admission.ex:186,477`) | n/a | n/a | n/a | Nothing writes it (review F3) |
| `run_token` / `lease_token` | Control (`admission.ex:133`; hash stored `:185`) | Lease lifetime | Global | Rotated by quarantine (`quarantine.ex:697–703`) and revocation (`accounts.ex:500–512`) | Its only copy is in the admit response [P-E] |
| `lease.expires_at` | Control, admission + 600 s (`admission.ex:30,135`) | Fixed | per run | Never extended. Only shortened | No renewal or reaper exists [P-C2] |
| `launch_id` | **Both sides.**<br>• Daemon: 5 sites (S1-4), one of them dead.<br>• Control: defaults `admission.ex:42–47` (unreachable from the shipped daemon, whose admit callers always send one) and `writer_lock.ex:250` | Should be one OS process tree. Is actually "whatever value the claim holds" | Unique per `(run_id, launch_id)` in `run_stops` (PK) and in daemon `local_worktree_locks` per worktree | **Reused:** a daemon retry re-enters with the same value (`state/harness.go:719–741`). **Reassigned:** the claim can move to a new launch of the same run [P-A], through the operator CLI or Control seams on SQL-bound tasks | Prefix-string format (`"launch-" + hex`). Not in the Run Fence or the terminal |
| `receipt_id` | Both sides: 9 daemon sites, either a second random value or `"rcpt-" + launch`. Control: `"rcpt-" + run` | One local stop journal row | No constraint | Same as launch | Redundant with launch. No reader needs it except equality checks |
| `owner_session_id` | Control: seeded session or `"session-" <> run_id` (`admission.ex:137–141`). Daemon: default `"session-" + run` (S1-4). Bound later by `bind_run_session!` (`writer_lock.ex:734–741`) | Native harness session | none | Reassigned when observed | Mixed concept: native session id and run-derived sentinel |
| `turn_id` | Daemon: `"turn-" + random` (`workroom.go:219`) | One turn of one run | Per run only while active (`runs.active_turn_id`) | **Reusable after close** [P-J] | Uniqueness exists only on `held_drafts(run_id, turn_id)` and `approval_requests(run_id, turn_id)` |
| `transition_id` | Daemon (`workroom.go:400` derives `"prelaunch-" + sha256(run‖turn)`; GDD `gddDeferredTerminalID` or `"gdd-term-" + random`, `gdd_automation.go:465–468`) | One terminal | Per run (`runs.terminal_transition_id`) | Exact replay → stored receipt; different → `terminal_already_settled` | **The only daemon→Control transition with a sound idempotency key** |
| `switch_id` | Control (`switches.ex:135`) | One handoff | Global | Never | Its wake request is found by `seed_payload->>'switch_id'` (S3-7) |
| `run_stops (run_id, launch_id)` | Control on first accepted stop (`run_stops.ex:73–87`) | Immutable | PK | Never | Correct under the current identities. Note it implies many launches per run |

**Two identities are missing:**

1. **An incarnation identity that the Run Fence, the terminal and the occupancy all name.**
2. **An admission-intent key** (v1's `claim_id`) that the daemon mints before it sends, so it can retry admission after a lost ACK.

### 8.2 Lifecycles

#### Control `runs.state` (actual, from all seven write sites)

```mermaid
stateDiagram-v2
  [*] --> claimed: admit_next (admission.ex:156)
  claimed --> running: start_turn (steering.ex:133)
  running --> running: publish / NO_REPLY / held (messages.ex:352,417,452)
  claimed --> stopping: pause_take_over (driver.ex:234)
  running --> stopping: pause_take_over
  stopping --> running: start_turn or publish (no state guard) [P-M, latent]
  claimed --> succeeded_failed_stopped: settle_terminal (runs.ex:111)
  running --> succeeded_failed_stopped: settle_terminal
  stopping --> succeeded_failed_stopped: settle_terminal
  note right of running
    No transition on lease expiry, terminal-grace expiry,
    switch completion, stop proof, release, or instance revoke.
    Interactive turns and switch sources never reach a terminal state [P-C, P-K].
  end note
```

**The `stopping → running` edge.** Neither `start_turn` (`steering.ex:76,133`) nor publish (`messages.ex:357,422,457`) checks for `stopping`, and both write `running`.

- **`start_turn` [P-M]:** latent. The daemon sends one `StartTurn` per admission (`workroom.go:382`).
- **Publish after pause:** blocked in practice. Pause appends a `driver_changed` room event (`driver.ex:216–229`), so the aborted turn's reply fails the `stale_room_seq` check (`messages.ex:341–342`) before any state write. The daemon then holds the draft (`workroom.go:743–760`), and `hold_stale_reply` does not write `state` (`messages.ex:601–607`).
- **[inference]** A publish could still undo `stopping` only if something advanced `observed_room_seq` to the new `room_seq` after the pause. Steer settlement does advance it (`steering.ex:289`), but only up to a steer's `covered_room_seq`.

#### Control `execution_requests.state`

- `pending → running` at admission.
- `pending → superseded` when pause supersedes a GDD stage (`driver.ex:205–212`).
- Steer trackers move `→ applied` on an acknowledged steer. On an unapplied steer they move back to `pending` as `wake` or `steer_unknown` (`steering.ex:280–356`). Those transitions change `disposition`, and leave `state` at `pending`.
- **No transition fires when a run ends.**
  - A request whose run failed stays `running` forever.
  - `admit_next` never selects it again (`admission.ex:342–345`).
  - So `generation = 2` is unreachable outside tests (0034b uses `requeue_request!`).

#### Control `worktree_claims` (per `(instance_id, worktree_id)`)

States are the combinations of `owner_run_id`, `fenced_until_stop_of_run_id` and `active_switch_id`:

```text
free ──bind (admission, bound task only | CLI claim | relaunch of same run)──▶ owned(run, owner_fence{launch, receipt, ...})
owned ──release!(stop proof == owner_fence) ──▶ free                       + run_stops(run, launch)
owned ──switch initiate──▶ fenced(switch_id, from_run)                      (switches.ex:530–546)
fenced ──record_stop_proof──▶ switch-fenced, owner cleared                  + run_stops (runs.ex:398–406)
fenced ──complete──▶ free                                                   (switches.ex:617–696; run unchanged)
free ──acquire!(same run, new launch)──▶ owned(run, new fence)              [P-A, P-D, P-G]
```

- No transition is driven by run termination, lease expiry or the heartbeat.
- **Release does not require the run to be live, and termination does not require release.** The two are independent [P-A].

#### Daemon `local_worktree_locks` (per `worktree_id`)

```text
(none) ──AcquireWorktreeLock(started)              [interactive: workroom.go:248]
(none) ──ReconcileAdmittingWorktreeLock(admitting) [CLI claim/launch: report.go:365–381]
admitting ──claim OK──▶ starting ──▶ started (CAS, report.go:424; launch.go)
started ──RecordWorktreeRelease──▶ stopped         (worktree_releases.go:81–85)
stopped ──AcknowledgeWorktreeRelease(exact launch, receipt)──▶ (row deleted)  (worktree_releases.go:403–409)
any ──ReleaseLocalWorktreeLock(switch)──▶ deleted  (relay.go:488–497)
```

- **The GDD path never enters this machine** [G-CWD].
- **A `stopped` row with no ACK blocks every other run forever** [G-B1, G-E2E].

#### Daemon `worktree_releases` (PK `(worktree_id, owner_run_id)`)

```text
evidence_pending(ready=0) ──diff pushed──▶ ready(ready=1) ──Control 2xx──▶ acknowledged
```

- If the diff push or Control keeps rejecting, the row stays ready but unacknowledged forever. Heartbeat replay runs every 30 s with a 5 s budget (`serve.go:77`, `report.go:563,761–762`).
- A re-acquire of the same run deletes the row (`state/harness.go:697–703`) [G-B2].

#### Pause barrier (`tasks.pausing_until_stop_of_run_id / _launch_id`)

- **Set by pause:**
  - to `(owner_run_id, owner_fence.launch_id)` when a claim exists;
  - otherwise to `List.first(active writers)` with launch `nil` (`writer_lock.ex:563–579`).
- **Satisfied** only when a `run_stops` row with that exact `(run_id, launch_id)` exists (`run_stops.ex:94–97`).
  - When the launch is `nil`, it is never satisfied [P-B].
- **Cleared** only by a successful `resume_gdd` (`gdd.ex:177–178`).
  - And `resume_gdd` additionally requires no active writer run in the room (`gdd.ex:286–303`).
  - So it is also blocked by every zombie [P-C, P-K].

### 8.3 Messages that cross the boundary

**HTTP inventory.** The manifest lists 44 daemon-produced routes:

- 34 are marked `natural_key` and 10 are `read_only`.
- 35 use `instance_token_privileged`, 7 use `run_or_instance_token`, and 2 (enroll) use none.

The run/occupancy subset, which is the subject of this report:

| Route | Model (required → optional) | Idempotency key actually used | Lost-ACK retry outcome |
| --- | --- | --- | --- |
| `POST /workrooms/{id}/admit` | `WorkroomAdmitRequest`: all optional (`request_id?`, `target_agent_profile?`, `launch_id?`, `receipt_id?`) | `execution_requests.state == 'pending'` (mutable) | `no_runnable_request`. Run and claim stranded [P-E] |
| `POST /runs/{id}/turns` | `StartTurnRequest` (`RunFenceFields`, `turn_id`, …) | `(active_turn_id, steer_mode)` while active | Replay while active. **After close, reopens** [P-J] |
| `POST /runs/{id}/room-messages` | `RoomMessageRequest` (fence, `turn_id`, body) | `active_turn_id` (mutable) | `turn_not_active` [P-F] |
| `POST /runs/{id}/room-held-drafts` | held draft | `held_drafts (run_id, turn_id)` unique row | Replay ✓ (`messages.ex:512–523`) |
| `PUT /runs/{id}/terminal/{transition_id}` | `TerminalTransition` (no launch) | `transition_id` + body digest; `Idempotency-Key` header | Replay ✓ |
| `PUT /tasks/{id}/diff` | `DiffProjectionRequest` (fence, `launch_id`, `receipt_id`) | Claim owner fence | Last-writer wins under fence |
| `POST /instances/{id}/worktree-claims` | `WorktreeClaim` (launch required; receipt optional) | Claim row `same_fence?` | Replay while still owner. Otherwise `worktree_claimed` |
| `POST /instances/{id}/worktree-claims/release` | `WorktreeRelease` (launch required; proof launch+receipt required) | `run_stops (run, launch)` digest + legacy chain | Replay ✓ (post-#472) |
| `PUT /receipts/stop-proof/{switch_id}` | `SwitchReceipt` (proof fields optional) | Handoff `stop_receipt_sha256` + `run_stops` | Replay ✓ |
| `PUT /receipts/switch-completion/{switch_id}` | `SwitchCompletion` (proof fields optional) | Handoff `completion_body_sha256` | Replay ✓. Run unchanged |
| `POST /instances/{id}/heartbeat` | `WorktreeHeartbeat` (per-worktree `claim` reported) | none | Claim report ignored (S2-7) |

**Channels.** `workroom:*` carries `run:chunk`, `run:command_ack`, `pull_commands` and `pull_events` from the daemon (key: `client_command_id`). It also carries `run:command` and `run:turn_started/ended` to the daemon. `session:*` and `fleet:*` are presence only. No channel message changes run, claim or lease state except `run:command_ack` settling steer commands.

### 8.4 Delivery semantics

| Fact | Authoritative side (as implemented) | Who else believes they own it |
| --- | --- | --- |
| Run exists, run fence, lease | Control | n/a |
| Run is live | **Nobody.** Control's `runs.state` is never driven to an end on most paths. The daemon knows its process tree is gone but never reports it except via release | Pause, switch, resume and drain all read `runs.state` |
| Process tree stopped | Daemon (OS proof), then Control `run_stops` | Switch handoff `stop_proof`, legacy `last_stop_proof` (both still read for replay, `writer_lock.ex:792–829`) |
| Worktree occupancy | **Split.** Control `worktree_claims` (bound tasks only) and daemon `local_worktree_locks` (interactive and CLI only) | Heartbeat claim report (ignored) |
| Incarnation identity | Whichever side minted first. The other side defaults or echoes | n/a |
| Task → worktree binding | Control (`tasks.worktree_id`), writable only by relay or SQL | Daemon assumes the identity it resolves from the path it was given |

**Retry and ACK rules actually in force:**

- **Daemon outbox** (terminal, effects, switch receipts): durable, sequence-ordered since #474, replayed by `symmetryd serve` and `recover`.
- **Release journal:** durable, replayed by heartbeat.
- **Admission, StartTurn and publish are not journaled.** A crash or lost ACK there loses the transition (P-E, P-F).
- **Ordering assumptions** (each is implicit, none is written down):
  1. Control binds the claim before the daemon takes its lock (admission). The CLI path does the reverse. [G-ORD]
  2. The daemon keeps its lock until it sees the exact release ACK; Control has already cleared its claim (`release_seam.qnt` models this as `settleAck`).
  3. The diff evidence push must succeed before release. Otherwise release is never attempted [G-E2E].
  4. A pause that lands after release but before re-acquire picks a different target than one that lands before release (the #448 defect 2 class).
  5. The terminal must arrive within `lease + 480 s`, measured from admission and not from the last activity [P-C2].

---

## 9. Independent challenge and how each correction was resolved

**Setup.** A read-only `consultant` subagent challenged the full draft against the repository and the probe sources:

- Model: `m365/claude-opus-5.5:high`, the consultant agent's configured model. A per-call override to the bare `m365/claude-opus-5.5` ID was refused by the harness preflight, so the configured effort variant of the same model ran.
- Duration: about 45 minutes.
- It ran nothing and edited nothing.

Every correction below was then checked against code at `5c5ae321`, and against `origin/main` `35a030ca` for anything newer. The report above already includes the accepted corrections.

**Verdict of the challenge.** The core verdict, "no explicit execution lifecycle", holds. The consultant could find none of the following:

- a production path that settles interactive runs;
- a renewal route;
- a product bind path;
- heartbeat claim reconciliation;
- a requeue path;
- a resident loop that admits interactive turns.

Its main correction was the ranking. The defects the product hits come from binding and occupancy never shipping, and from runs never ending. Incarnation conflation is real but latent.

| # | Challenge | Resolution | Evidence checked | Where it changed the report |
| --- | --- | --- | --- | --- |
| F1 | The verdict puts the wrong flaw first. The product cannot bind a task, so binding and occupancy is the real root. The incarnation generators are CLI-only or SQL-bound | **Accepted** | Exactly one `tasks` update in `control/lib` sets the binding (`snapshot_relay.ex:826`), and it needs an existing binding (`:58`). The three `Tasks.create!` callers pass none. e2e binds by SQL (`stack.ts:347`). `symmetryd launch`/`claim`/`release` have no caller in runbooks, e2e or `.harness`. | §1 rewritten. S1 renumbered: occupancy/binding is S1-1, run end S1-2, delivery S1-3, incarnation S1-4 (latent). §3.2 item 5. |
| F2 | D3(a) heartbeat renewal would starve during GDD stages | **Accepted** | `report.go:727–734` runs `pollAutomationTick` after the heartbeat on the same goroutine, and stages run synchronously (`gdd_automation.go:386–387,418`). The claim report lists local locks only (`report.go:842–845`). v1 wanted an independent lifecycle (`protocol-v1.md:230–231`). **One refinement:** `record_progress` does not extend the lease today. It writes only `advisory_progress_seq` (`runs.ex:290–299`), so the renewal needs a lease write as well as a route. | D3 is now (b). §4.3 lease rules, §6.2 `Renew` row, §5.3 goal 0048. |
| F3 | Derived `occupied`/`pause_satisfied` would wedge every worktree with history | **Accepted** | 0039 leaves non-evidenced history out of `run_stops` (`0039:11,16`). Revocation only shortens leases (`accounts.ex:483–513`). | §4.3 `legacy_retired` fact and `Forfeit` transition. §4.4 totality note. D4 scoped. 0044 row. |
| F4 | D2(a) "bind on first admit" is a cross-member host race | **Accepted** | Unbound stages are listed to every instance owned by any team member (`gdd/grants.ex:160–174`). Interactive admission checks only room membership (`admission.ex:71`). | D2 is now (b): explicit driver `Bind`, `binding_required` on both writer paths. §4.1 rule 3, §4.3 binding table, D7 extended to interactive writers. |
| F5 | P-M is unreachable. The reachable path is "the aborted turn's own reply publishes `running`" | **Partly accepted.** P-M is latent (sole `StartTurn` caller, `workroom.go:382`). **The proposed replacement path was refuted.** | Pause appends `driver_changed` (`driver.ex:216–229`), which advances `room_seq` (`event_log.ex:41–53`). So the reply's publish rolls back with `stale_room_seq` (`messages.ex:341–342`) before the `state: "running"` writes at `:357,422,457`. The daemon then calls `hold_stale_reply` (`workroom.go:743–760`), which writes no `state` (`messages.ex:601–607`). | S2-5 and §8.2 state that P-M is latent and that the abort-reply path is blocked. The residual case is marked inference. |
| F6 | "The resident relaunch … is the only way this command can succeed" overstates reach | **Accepted** | `claim` requires `--launch` (`report.go:292`). `launch.go:94` always mints fresh. `acquire!` requires a live lease (`writer_lock.ex:307`). | S1-4 P-L "Reach" bullets. |
| F7 | "B releases while A's ACK is lost cannot come from one daemon" is too strong | **Accepted** | `ReleaseLocalWorktreeLock` deletes by worktree and switch fence (`state/relay.go:488–497`), and is called from switch and relay import. Not probed. | S1-4 G-B3 reworded. §5.1 must-fail note. |
| F8 | "No automatic requeue" silently drops a fixed design rule (I2 `max_physical_attempts`, `held_for_human`) | **Accepted** | `collaboration-and-context.md:63,155`; `architecture-and-auth.md:59`; CHECK `v2_baseline.exs:259–260`; unique index `:299`. | §4.3 escalation paragraph. Request state machine ends in `held_for_human`. D3 adds the (i)/(ii) choice. D6 keeps the column. Escalation table. |
| F9 | Missing finding: the model-checked, conformance-tested `record_progress` has no route | **Accepted** | No route in `router.ex` or `contracts/spec`. Callers are only `execution_fence_test.exs:223`, `enrollment_test.exs:165`, `run_fence_conformance_test.exs:164` and `workrooms_round3_fixes_test.exs:447`. | S1-2. §3.2 artifact table. §6.1 conformance rule. |
| F10 | A second I1 hole: a bound GDD writer and an unbound interactive writer on one checkout | **Accepted as inference** (not probed) | No `AcquireWorktreeLock` in `gdd_*.go`; `admission.ex:79` skips the claim for unbound tasks; `workroom.go:247–265` takes the local lock. | S1-1, S2-3. |
| F11 | Counts and attributions | **Mostly accepted, one rejected** | Accepted:<br>• 5 `launch_id` mints and 9 `receipt_id` mints, not "eight launch sites";<br>• `workroom.go:225` is dead;<br>• Control's admit default is unreachable (all admit callers send `LaunchID`: `workroom.go:155`, `gdd_automation.go:401`, `workroom_handoff.go:364`);<br>• the narrow `["claimed","running"]` at `driver.ex:234` and `gdd/grants.ex:236`;<br>• S2-6: `releaseWriter` returns before `AcknowledgeWorktreeRelease` (`report.go:506–512`);<br>• the release-collapse citation is P-H, not G-E2E;<br>• the tag count was recounted with the exact command: 494 lines in 64 files.<br>**Rejected:** "`List.first` is at about line 579". It is at `writer_lock.ex:577`. The other branch (`Enum.find`) is at `:568`, and both are now cited. | S1-3, S1-4, S2-4, S2-6, S3-1, S3-4, S3-8, §8.1. |
| F12 | A simpler interim: enforce one launch per run with no wire bump | **Accepted** | Interim parts: the guard at `writer_lock.ex:317`, the receipt-erasing re-acquire at `state/harness.go:697–703`, and the CLI handlers at `serve.go:29–37`. All are deletions plus one guard. | D1 is now staged. §5.3 goal 0047. |
| F13 | Probe construction and reach notes | **Accepted** | P-A, P-D, P-G and P-K use fixtures and SQL-bound tasks. P-E's retry is hypothetical. P-J and P-M are latent. G-CWD needs `SYMMETRY_GDD_IMPLEMENT_CMD` (`gdd_automation.go:132–134`). G-ORD's zero calls are confirmed in code (`workroom.go:180–181,260–263`). | Appendix A "Product reach" column. S1-1, S1-2 and S1-3 reach notes. |
| F14 | The release-seam model's real gap: `markReady` cannot fail and is not fair; 0042 should be frozen | **Accepted** | `release_seam.qnt:74–77`, `:163–166`, `:168–173` on `origin/main`. The README lists 0042 as `ready`. | 0042 row in §5.2, §5.4, D0. |

**What the challenge confirmed as correct:**

- the absence of a terminal after an interactive publish or a switch-source stop;
- the single 600 s lease write, and the absence of a reaper;
- the ignored heartbeat claim;
- admission keyed on `pending` and publish keyed on `active_turn_id`;
- the `claim_error/1` catch-all;
- pre-#472 `acquire!` and `release!` behavior;
- the CLI and GDD lock orders;
- the `"session-"` comparison;
- the JSON-path switch wake join;
- the three-way OR in `resume_gdd`;
- the shape of the release-seam model;
- the `(worktree_id, owner_run_id)` journal key and its erasure on re-acquire;
- one `StartTurn` and one process per admission;
- target compatibility with `seeded_target_session_id`, held-draft reconcile and steer targeting;
- keeping #472's code and amending the 0039 text.

**What changed after the challenge, beyond its list.** #478 (0034d) merged after the evidence revision. Its stop/pause test binds the task by SQL and pins three launches of one run (`workrooms_driver_stage_intents_test.exs:46–54,501–567`). That is a fresh instance of the §3.2 pattern, recorded in §3.1 and §5.2.

---

## Appendix A. Probes (all executed; all pass on the evidence revision)

**Environment**

- A private archive of `5c5ae321` (`control/`, `contracts/`, `daemon/`) in a temporary directory. It is outside the repo and deleted after the run.
- Docker network `symproto-net`, running:
  - `postgres:18.6-alpine` (`symproto-pg`, PostgreSQL 18.6);
  - `symmetry-elixir-test:1.20.4` (`symproto-beam`), with Mix deps copied from the read-only `symmetry-mix-cache` volume.
- Go 1.27.5 on Windows.

**Commands**

```text
docker exec -w /workspace/control symproto-beam mix test test/zz_protocol_probe_test.exs   # 15 tests, 0 failures
go test ./internal/state -run TestZzProbe -count=1 -v                                     # 3 PASS
go test ./cmd/symmetryd  -run TestZzProbe -count=1 -v                                     # 3 PASS (G-E2E 7–9 s)
```

The Control suite file is `control/test/zz_protocol_probe_test.exs`. Every Control probe enters through the public seams named below and runs on real PostgreSQL 18.

### A.1 Control probes

| Id | Claim pinned | Seams | Product reach |
| --- | --- | --- | --- |
| P-A | One run, two launches, one fence. The terminal is accepted while launch B holds the claim. `run_stops` has 2 rows. | `WriterLock.release!/acquire!`, `Runs.settle_terminal` | SQL-bound task + operator CLI relaunch (latent) |
| P-B | Unbound GDD writer pause → terminal → `resume_gdd` `unproven_stop`, permanently. The drain lists it under `pausing_tasks`. | `Driver.pause_take_over`, `Runs.settle_terminal`, `Gdd.resume_gdd`, `Cutover.inventory` | Product: GDD on an unbound task |
| P-C | Two interactive turns publish. The runs stay `running`. Resume is blocked. The drain lists `active_runs`. The negative control (one terminal) resumes. | `Admission.admit_next`, `Steering.start_turn`, `Messages.publish_reply` | Product |
| P-C2 | At `lease + 1 s` publish fails with `lease_expired`. At `lease + 481 s` the terminal fails with `terminal_grace_expired`. The run stays `running`; the lease is unchanged. | `Clock.put_test_time` | Product |
| P-D | Completed switch: the source run is still `running`. It re-claims with a new launch, so the target's wake admission gets `worktree_claimed`. | `Switches.initiate/complete`, `Runs.record_stop_proof` | SQL-bound only (switch needs a binding) |
| P-E | Admission ACK lost. The exact retry gets `no_runnable_request`. The run stays `claimed` and holds the claim. The next admission gets `worktree_claimed`. | `Admission.admit_next` | Product on bound tasks; the stranding needs no retry |
| P-F | Publish ACK lost. The exact retry gets `turn_not_active`. | `Messages.publish_reply` | Product |
| P-G | A `stopping` (paused) run releases, then re-acquires with a new launch. Resume is blocked. | `Driver`, `WriterLock` | SQL-bound task + relaunch (latent) |
| P-H | Unbound writer: HTTP claim gets 409 `worktree_claim_conflict`; HTTP release gets 409 `worktree_claim_conflict / after_refresh`. | HTTP `ConnCase` | Product (unbound is the product's only state) |
| P-I | Unbound task: the diff projection gets `host_instance_mismatch`. | `SnapshotRelay.report_diff_projection` | Product |
| P-J | After publish, `start_turn` with the same `turn_id` succeeds and the turn is active again. A re-publish gets `stale_room_seq`. | `Steering.start_turn` | Latent: one `StartTurn` per admission |
| P-K | Completed switch: the claim is free, but the source run is still `running`. `resume_gdd` gets `unproven_stop`; the drain lists `active_runs`. | `Switches`, `Gdd`, `Cutover` | SQL-bound only (switch needs a binding) |
| P-L | `admit` with `launch-admit`, then a claim with a CLI-minted `launch-cli`, gets `worktree_claimed`. | `Admission`, `WriterLock.acquire!` | Operator CLI on a SQL-bound task (latent) |
| P-M | A `stopping` run can `start_turn`, and its state returns to `running`. | `Driver`, `Steering` | Latent: one `StartTurn` per admission |
| P-N | An unbound task resumes GDD. The pending stage list offers a writer `implement` stage with `worktree_path: nil`. | `Gdd.resume_gdd`, `Gdd.list_stage_requests_for_instance` | Product |

### A.2 Go probes

| Id | Claim pinned | Code | Product reach |
| --- | --- | --- | --- |
| G-B1 | A stopped local lock with an unacknowledged release blocks another run with `ErrWorktreeClaimed`. The receipt stays pending. | `state.Store` | Product (follows from G-E2E) |
| G-B2 | Same-run relaunch is accepted locally, and the prior launch's stop receipt is erased. | `AcquireWorktreeLock` (`harness.go:697–703`) | Operator CLI relaunch (latent) |
| G-B3 | Same-run launch B is refused with `ErrLaunchAlreadyActive` until launch A's release is acknowledged. | `harness.go:744–753` | Normal acquire path |
| G-E2E | Real `executeAdmittedTurn`, unbound interactive writer, fake Control answering exactly as `main` does.<br>• Control calls: `turns`, `diff` ×2, `publish`. No terminal, no release.<br>• The local lock stays `stopped`.<br>• The next writer gets `ErrWorktreeBusy`. | `cmd/symmetryd` | Product: the main interactive writer path |
| G-ORD | Real `executeAdmittedTurn`, bound writer, local lock busy with a prior stopped run.<br>• Returns `ErrWorktreeBusy` with **zero** Control calls.<br>• The Control claim stays with the abandoned run. | `cmd/symmetryd` | Product on bound tasks |
| G-CWD | Real `runAdmittedGddStage` with `worktree_path=nil`.<br>• The writer command runs in the daemon's working directory.<br>• Local locks: 0.<br>• It then fails with "requires a worktree path". | `cmd/symmetryd` | Product when `SYMMETRY_GDD_IMPLEMENT_CMD` is set |

## Appendix B. Read-only commands of note

- `git show`, `git log -S`, `git diff --stat 5c5ae321 origin/main`, and `git grep` over `origin/main`, to:
  - confirm unchanged lifecycle code;
  - read pre-#472 `writer_lock.ex`;
  - read goal texts, #448, #446 and #447 statistics, and `release_seam.qnt`.
- `rg` inventories:
  - writers of `runs.state`, `execution_requests.state` and `leases`;
  - `SubmitTerminal` callers;
  - launch minting sites;
  - sentinel prefixes;
  - the 17 active-state literals;
  - about 494 review-tag lines (exact command in S3-8);
  - `Tasks.create!` callers;
  - every update of `host_instance_id`/`worktree_id` on `tasks`.
- `contracts/generated/protocol-manifest.json`, parsed: 44 daemon routes, idempotency classes, and credentials.

## Appendix C. Consultant challenge

See §9 (it sits before the appendices so that its corrections are read with the findings).
