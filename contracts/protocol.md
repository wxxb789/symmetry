# Control–daemon execution protocol

TypeSpec owns [wire shapes](README.md); this document owns cross-boundary semantics. **Shipped**
means an operation exists on the wire, not that all its preconditions can be reached by a product
journey. **Planned** means approved target only, not implemented or conformance-tested. See
[ADR-0005](../docs/adr/0005-control-daemon-execution-lifecycle.md) for D0–D9 and e5080, and the
[archived execution lifecycle queue](../docs/goals/README.md#execution-lifecycle-queue) for the delivered sequence.
Goal 0046 does not change runtime behavior or protocol version; Goal 0047a implements the D7
interim `binding_required` refusal without a protocol version bump; Goal 0047b ships the
driver-consented initial `Bind` and product-bound writer/Relay witnesses without a version
bump; Goal 0047c ships one launch per Run on the same wire (no new launch or receipt after a stop,
daemon stop journal retained, legacy `launch`/`claim`/`release` CLI removed). The
[v1 protocol](../docs/protocol-v1.md) and [baseline probes](../docs/evidence/symmetry-protocol-analysis-2026-12-25.md)
are historical evidence, not contracts for the current revision.

## 1. Authorities and boundaries

| Fact | Authority | Boundary |
| --- | --- | --- |
| Enrollment, Task binding, driver revision, request, Run, fence, lease, logical outcome, room sequence, command/intent state | Control PostgreSQL 18 | Mutate under the owning domain transaction. Not granted by a model, a daemon/portal projection or a Phoenix notification. |
| Physical worktree identity, process lifetime and `WaitStopped`, native session, locally issued effects, pending delivery | Resident `symmetryd` / OS; durable daemon SQLite `state.db` for journaled facts | An OS stop becomes a Control fact only after fenced acceptance. A dead socket, elapsed lease, `WaitTurn`, missing PID, or completed logical Run is not proof of stop. |
| Writer occupancy | Shipped: both Control `worktree_claims` and daemon `local_worktree_locks`, not a single atomic grant. Target: Control is authoritative for admitted occupancy; daemon holds a prior local reservation and releases it on the exact Stop ACK. | Scope is the physical checkout on one instance, not the path, Task or Workroom. A heartbeat does not authorize work or clear an owner. |
| Remote Git/PR result | Provider | Persist readback, not an inference from timeout, successful process exit, or an accepted local intent. |

The portal owns presentation and human consent; it is not a second protocol state machine.
Control revalidates user, token and parent-instance authority at use time. Run mutations use the
[`Execution.Fence`](../control/lib/symmetry_control/execution/fence.ex) lock order (Task → Workroom
→ Run → request → lease) and defer notifications until commit. Admission has no existing Run:
it locks Task/room/request and, for bound writers, the worktree then claim before the instance
check and insertion; initial Bind locks task → room → worktree → instance, while heartbeat takes
the instance `FOR KEY SHARE` then locks worktrees `FOR UPDATE`, so the two serialize without a
lock-order cycle (`0047b`/`0047c` regression). Relay locks affected physical worktree rows in
sorted order. The
[auth design](../docs/design/architecture-and-auth.md) owns credential classes and expiry rules.

## 2. Identity and wire carriers

| Identity | Shipped minter and format | Scope, storage/uniqueness and reuse | Wire carriers / target |
| --- | --- | --- | --- |
| `instance_id` | Control enrollment; PG `uuidv7()` | `instances.id` PK; enrollment coalesces `(owner_user_id, machine_fingerprint)`. Stable on credential rotation, not a daemon start identifier. | Enroll response, instance paths, actor from bearer. |
| `local_worktree_id` | Daemon Go `crypto/sha256`, hashing filesystem identities of git dir and top level (not pathname) | `worktrees(instance_id, local_worktree_id)` unique; stable across path aliases on the same host. Refuse when the FS identity cannot be proved. | Registration path, heartbeat and Admit response; target Admit also names the reserved local ID. |
| `worktree_id` | Control PG `uuidv7()` on registration | `worktrees.id` PK; persistent mapping to local ID. | Admit, claims, relay and switch. |
| `task_id`, `workroom_id` | Control `Ecto.UUID.generate/0` (UUIDv4) in `Tasks.create!` and room creation | PK per table, not interchangeable; Task number separately unique within project. Relay rebinds the Task, never reassigns its ID. | Paths, Admit/relay context. |
| `execution_request_id`, `generation` | Control `Ecto.UUID.generate/0`; Control increments request generation at admission | Request PK; dedup `(workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt)`. `(execution_request_id, generation)` unique on `runs` and request generation is checked against its attempt bound. No shipped automatic retry. | `request_id` selector, `execution_request_id` in response. Since `2.2.0` (`0049b`) the database keeps the generation constraint but no mutating wire field carries `generation`. |
| `run_id`, `claim_id` | `run_id`: Control `Ecto.UUID.generate/0` at admission. `claim_id`: daemon UUIDv7 (`google/uuid.NewV7`) minted before Reserve/Admit | `runs.id` PK; `runs.claim_id` globally unique since `2.2.0`; immutable per incarnation and the admission replay key while `claimed`. `0047c`: a Run with any accepted stop fact cannot acquire again. `claim_id` is copied into the lease and owner fence. | Admit request/response, Run path/receipt and fence fields. Exact same-body/same-instance Admit replay while `claimed` returns the same Run/claim and rotates the token; different body or instance conflicts without mutation; replay after Start never mints a second incarnation. |
| `run_token` | Control `Token.random` (`:crypto` 32 bytes, `sym_run_` + URL-safe base64) | `leases.run_id` PK; store token hash, not cleartext. Terminal grace and token validity are distinct. No renewal or epoch increments. | Run bearer (lease token) and Admit response only. Exact eligible Admit replay while `claimed` issues a fresh token and invalidates the previous one; no `runtime_epoch` exists on the wire. |
| `launch_id`, `receipt_id`, `runtime_epoch` | Retired at `2.2.0` (`0049b` + `0040`); no minter or default remains | Historical `run_stops` rows may retain non-unique legacy launch/receipt values as retained evidence (`0044`), but new logic never compares or synthesizes them. The daemon journals the exact `claim_id` and `StopProof` identity instead. | Absent from every mutating request, receipt, proof and terminal artifact. One-stop-per-new-Run and exact proof identity replace launch comparison. |
| `turn_id`, `observed_native_session_id` | Daemon `turn-` + random bytes in hex; native harness returns opaque ID | `runs.active_turn_id` is mutable; `turn_receipts(run_id, turn_id)` is the immutable per-turn start/result ledger, and `held_drafts` has unique `(run_id, turn_id)`. A closed turn cannot be reopened. Native session can carry context across Runs, not grant ownership; no synthetic `owner_session_id` is created or echoed. | Start, publish/hold, approvals, steer, preview and switch; `0048a`/`0049a` one Run per turn with immutable start and result identity. |
| `transition_id` | Daemon deterministic prelaunch hash or stage terminal ID (`gdd-term-` + random or deferred deterministic ID) | Stored once on the Run with canonical-body SHA-256; exact replay only, different body conflicts. | Terminal path/body and optional matching `Idempotency-Key` header. |
| `switch_id`, `transfer_id` | Control `Ecto.UUID.generate/0` | PK of `agent_switch_handoffs` and `worktree_relay_transfers`; never reused, replay the same ID. | Handoff/read/Stop/complete/resumed; relay stage ACK, consent and target operations. |
| `intent_id`, `action_key` | Control intent UUID and canonical action-key digest; distinct PR-review action-key derivation | `gdd_stage_intents.id` PK; `action_key` globally unique and binds Task ID, frozen Task generation, stage, subject, destination and policy. PR review has a separate request/receipt ledger. | Create/read/admit/reconcile intent; `action_key` in effect/PR receipt path. Never means permission to repeat the remote effect. |
| `command_id`, `command_seq`, `approval_id` | Control `Ecto.UUID.generate/0` for command plus monotonic per-Run sequence; daemon UUID for approval | Commands keyed by ID and `(run_id, command_seq)`; approval ID is unique and must match its Run/turn. | Notification/pull/delivery ACK, steer settlement, approval request. `client_command_id` is scoped to the actor/operation in Control command receipts, not interchangeable with `command_id`. |

Shipped mutating fence since `2.2.0`: `(run_id, claim_id, lease_token, instance_id)`. RunFence bodies
carry only `claim_id` (plus path `run_id` and bearer credentials). HTTP takes Run from the path,
claim from the body and owner/token from verified credentials. Certain recovery routes accept the
owning `instance_token`. The socket is not an alternative mutation authority. Database generation
constraints remain; `generation` and `runtime_epoch` are absent from the mutating wire.

## 3. Transition tables

`Operation` is the generated OpenAPI operation ID or `topic/event` in the Phoenix manifest.
`daemon` rows are shipped wire operations, including routed operator-CLI operations; the checker
uses `x-transition` and `x-idempotency-key` in both directions. `control` includes browser actions
and internal Control actions (not daemon operations); `local`, `operator`, `sql-only`, `retired`,
and `planned` are deliberately not daemon-wire rows. A durable key can guard a state change without
guaranteeing an immutable response: read the Replay column. `no-durable-key` means do not infer
durable replay from a mutable fence, timestamp, or a generated server ID. `read-only` means no
durable mutation by that operation. `—` means not applicable.

### 3.1 Run, turn and lease

```text
shipped: ∅ ─Admit─> claimed ─Start─> running ─End─> succeeded/failed/stopped
                      └─Pause/Switch─> stopping ─End─> succeeded/failed/stopped
         Publish/Hold closes the turn; the daemon then sends End. Switch Stop ends the
         source in its own transaction. Supervisor Renew extends a live lease; Expire
         ends a Run failed strictly after lease expiry plus grace. Stop releases
         occupancy, not Run state.
target:  ∅ ─Admit─> admitted ─Start─> running ─RequestEnd─> ending ─End─> ended
         End may settle from any non-ended state; Expire and Forfeit can also end it.
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| admit-run | daemon | Workrooms_admitNextRun | claim_id | stored-admission | None → `claimed`, pending request → `running`, 600s lease. Daemon journals the exact scrubbed Admit body, reserves the registered local worktree, then Admits with its UUIDv7 `claim_id` and `local_worktree_id`; bound writer takes Control claim atomically. Unbound writer refuses `binding_required` before a Run/lease/claim/process; mismatched local worktree refuses `binding_mismatch`; read-only admits without a worktree binding. Exact same-body/same-instance replay while `claimed` returns the same Run/claim and a fresh token (old token invalidated); different body/instance conflicts `idempotency_conflict`; replay after Start refuses `run_already_active` without rotating the running token. |
| refuse-unbound-writer | control | — | — | — | Guard shared by writer `admit-run` and `resume-gdd`: an unbound Task → `binding_required` before any Run, lease, Control claim, daemon lock, process, mode change or stage enqueue (`0047a`, D7). Read-only work keeps its behavior. |
| start-turn | daemon | Runs_startTurn | run_id,turn_id | open-receipt-closed-refused | `claimed` → `running`; verify live fence, claim when applicable, redaction and seed cut; persist one immutable `(run_id, turn_id)` open receipt. A `stopping` Run is refused with `run_not_active`. Exact same-body replay of the still-open turn returns the stored seed receipt while the lease is live; a closed turn can never reopen and returns `turn_closed` (P-J). The daemon journals the exact body before first send. |
| publish-reply | daemon | Runs_publishRoomMessage | run_id,turn_id | stored-result | Active with contiguous observed room cut → closed; publish one message (or silent `NO_REPLY` when warranted), spend epoch budget on valid wakeups, and persist the immutable result plus request digest before clearing the active turn. Run state is unchanged (`stopping` never becomes `running`); the daemon journals the exact body before first send and sends End after Publish, Held Draft or silent settlement. Exact same-body replay returns the stored `{silent, seq, event, wakeups, room_seq}` without emitting another event or spending a hop, including after close/grace with the owning instance token; a different body returns `idempotency_conflict` and mutates nothing. |
| hold-draft | daemon | Runs_holdRoomDraft | run_id,turn_id | existing-draft | Stale active turn → closed with sequenced Held Draft; persist the immutable result and request digest, and schedule bounded read-only reconciliation or hold for human. Exact same-body replay returns the stored result without another event/reconcile request; a different body returns `idempotency_conflict`. Does not mark the Run terminal; the daemon journals the exact body before first send and sends End after the held settlement. |
| request-approval | daemon | Runs_requestApproval | approval_id | existing-approval | Active fenced turn → pending approval; replay checks matching subject/payload. |
| settle-terminal | daemon | Runs_settleTerminal | run_id,transition_id | canonical-body | `claimed/running/stopping` → terminal; live lease or +480s grace for a new terminal. Persist digest and receipt, clear active turn, expire approvals, and settle the owning execution request unless already `superseded` (`succeeded`/`stopped` → `done`; `failed` → `held_for_human`); same authenticated body can replay past grace. Does not release occupancy. |
| stop-request | control | — | task_id,client_command_id | command-receipt | Pause/Take Over stores target and marks writer Runs `stopping`; appends abort commands and supersedes pending GDD requests. Switch fences the source claim separately. |
| renew-run | daemon | Runs_recordProgress | run_id,observed_room_seq | unverified | `0048b`: the Run supervisor, not heartbeat, renews only live and non-ended authority; extends `lease_expires_at := now + 600 s`; renewal at exact expiry succeeds, strictly past expiry rejects with `lease_expired` and never revives. |
| end-interactive-and-switch-source | control | — | run_id,transition_id | canonical-body | `0048a`: the daemon journals and sends End after interactive reply settlement (published, held or silent), `stopped` when an abort (pause/switch) was delivered, or `failed` for a failed/unstarted attempt; accepted switch Stop atomically ends the source Run and its request in the same transaction. No terminal can reopen a Run. The End call still traverses `settle-terminal`; no separate wire route exists. |
| expire-run | control | — | run_id | canonical-body | `0048b`: Oban reaper ends a non-ended Run strictly beyond `lease_expires_at + 480 s` through the locked terminal boundary (`expire-<run_id>`, Run `failed`, Request `held_for_human`); no Stop, occupancy retained, no automatic requeue. |
| forfeit-instance | control | — | instance_id,revoke_epoch | ledger-receipt | `0048c`: authorized revoke/loss recovery advances `instances.revoke_epoch` once and settles unfinished Runs as `forfeited` through an idempotent `(instance_id, revoke_epoch)` ledger, writes one immutable administrative stop per unstopped writer, expires approvals, holds active Requests for a human without requeue, and clears only matching claim occupancy (including active-switch fences). It never fabricates `run_stops` or `WaitStopped`, preserves real stops and terminals, and cannot seed a switch. Repeating the authorized HTTP revoke on an already-revoked instance replays settlement and returns `204`. |

### 3.2 Execution request and command delivery

```text
shipped: wake pending ─Admit─> running ─End(succeeded|stopped)─> done
                                      └─End(failed)─> held_for_human
         stage pending ─Pause─> superseded
         steer pending ─Applied─> applied / ─Unapplied─> wake pending or steer_unknown
target:  pending ─Admit─> admitted ─End─> done or held_for_human (no automatic requeue)
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| enqueue-or-steer | control | — | workroom_id,user_id,client_msg_id | command-receipt | Human `post_message` starts an epoch; selects one wake XOR steer per initial target and commits event plus request/command. System epochs have zero agent hops. |
| settle-steer-applied | daemon | Runs_steerApplied | run_id,command_id | matching-outcome | Matching native receipt → applied; advance contiguous sequence only on the matching active turn, never on delivery ACK. |
| settle-steer-unapplied | daemon | Runs_steerUnapplied | run_id,command_id | matching-outcome | Proven non-application → wake once after settlement; unknown → `steer_unknown` and no wake. |
| ack-command-delivery | daemon | workroom:*/run:command_ack | run_id,command_id,command_seq | command-state | Under live fence, mark delivered or settle a non-steer command. Steer outcome over WS is refused. |
| pull-commands | daemon | workroom:*/pull_commands | read-only | fresh-read | Get ordered durable commands for the authorized Run/instance; push is a notification. |
| pull-events | daemon | workroom:*/pull_events | read-only | fresh-read | Get a room cut/delta; sequence and redaction determine whether it can apply. |
| workroom-join | daemon | workroom:*/phx_join | no-durable-key | new-socket | Authorize scope/version; return authoritative room cut, including active turns. |
| forward-preview | daemon | workroom:*/run:chunk | no-durable-key | socket-watermark | Tentative per-socket preview for authorized active `(run_id, claim_id, turn_id, chunk_seq)`; not a durable event or command receipt. |
| settle-execution-request | control | — | run_id | canonical-body | `0048a`: End settles the owning request unless already `superseded` (`succeeded`/`stopped` → `done`; `failed` → `held_for_human`); `0048b`/`0048c` extend the same settlement to Expire and Forfeit. |

### 3.3 Stop facts and occupancy

```text
Control: free ─bound Admit─> owned ─Release + accepted StopProof/NoLaunchStop─> free
                                      └─Switch─> fenced ─Stop─> fenced ─Complete─> free
Daemon:  free ─journal + reserve + Admit─> claimed ─Start─> running ─proof─> stopped ─exact ACK─> free
Target:  reserve locally ─Admit + claim─> occupied ─one authenticated Stop─> free on Control
         stopped Run cannot reacquire; exact ACK deletes only its stopped lock, never the stop
         journal; End and Expire do not imply Stop
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| register-worktree | daemon | Instances_registerWorktree | instance_id,local_worktree_id | stable-id | Register/update physical checkout mapping for owning instance; do not bind a Task. |
| claim-worktree | retired | — | — | — | Retired at `2.2.0` (`0049b`): `POST /instances/{id}/worktree-claims` is removed; bound writer admission is the only acquisition authority and same-Run reacquisition after Stop/ACK is refused. |
| release-worktree | daemon | Instances_releaseWorktree | run_id,claim_id | canonical-stop | Verify owning original/recovery authority and the four-field `StopProof` (`run_id`, `claim_id`, `os_mechanism`, `wait_stopped: true`). Insert at most one immutable `run_stops` fact per new Run and release matching owner; unknown/wrong claim `stop_proof_mismatch`, missing claim `worktree_claim_not_found`, foreign owner `worktree_claim_not_owned`, active switch `switch_in_progress`, invalid proof `unproven_stop`. Exact replay cannot clear a successor; no generic 409 tolerance. Bound-only. |
| no-launch-stop | daemon | Instances_noLaunchStop | run_id,claim_id | canonical-body | e5080 (`0040`): fenced transition for a verified never-started admitted Run with the matching claim; original or recovery stop authority even after End or lease/grace expiry. Records a separate immutable no-launch fact (no `run_stops`/`WaitStopped` row), clears only matching un-fenced occupancy, exact replay returns the stored ACK without reopening the Run or clearing a successor, and never satisfies switch I4. Refuses started Runs and wrong claims without mutation. Bound-only. |
| record-switch-stop | daemon | Gdd_recordStopProof | switch_id | canonical-body | Source `WaitStopped` + `StopProof` accepted → `stop_proven`, persist handoff digest and immutable `(run_id, claim_id)` fact, release matching owner while switch fence stays, and atomically end the source Run `stopped` with the canonical `switch-stop-<switch_id>` terminal when no source End exists (preserving an already ended Run's terminal), clearing active turn and settling its request unless superseded. Unknown claim refused without mutation. Exact replay returns the stored proof without mutating a successor or terminal. Bound-only. |
| project-diff | daemon | Tasks_updateDiffProjection | no-durable-key | fenced-overwrite | Matching host and owner may refresh projections. This is evidence, not a Stop or a p2p ACK. |
| local-release-ack | local | — | worktree_id,owner_run_id,claim_id | matching-ack | Local stop journal survives restart and exact Control ACK; evidence gate makes it ready; the matching Control ACK removes only its stopped lock, never the journal. `0047c`: reacquiring a Run with a durable stop receipt fails with `ErrRunAlreadyStopped`; 0049b additionally binds each stopped lock to its `claim_id` so an old ACK cannot clear a successor. |
| bind-fixture | sql-only | — | — | — | Pre-Bind tests can seed a binding. This is not a product transition and does not qualify as evidence in this suite. |
| legacy-claim-cli | retired | — | — | — | `0047c` removed `symmetryd launch/claim/release` CLI and resident IPC dispatch and the receipt-erasing local reacquire; no operator launch minter remains except `workroom admit`. `symmetryd recover` and exact historical replay stay supported. |
| bind-task | control | — | task_id,expected_driver_revision | matching-binding | Current driver with matching `driver_revision` binds an unbound Task to a registered worktree on an active enrolled instance they own; sets `host_instance_id` and `worktree_id` together. Stale revision, non-driver, foreign instance, unregistered worktree, or a second Bind to another target changes nothing (`0047b`). Relay alone rebinds. |
| reconcile-historical-stops | control | — | run_id,launch_id,receipt_id,source | exact-evidence | `0044` retains complete Control-authenticated historical proofs in an append-only set without selecting a winner. Exact release replay can match any retained variant without changing a claim; a Run that still owns or fences the claim uses its current fence to release. A switch-stop ACK requires its own recorded full body or digest, never proof and fidelity alone. `0049c` separately retires pre-cutover no-evidence history without manufacturing proof. |

### 3.4 Agent Switch

```text
pending ─drain / proof─> stop_proven ─completion─> completed ─target turn─> resumed evidence
   └───────────────completion(aborted)──────────> aborted
An accepted source Stop ends the source Run in the same transaction. Completion requires
that committed source End before it clears the fence and admits the target; the target still
needs its own Admit and Start.
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| initiate-switch | control | — | task_id,client_command_id | command-receipt | Driver revision CAS, bound host, source writer and no competing switch; lock claim, mark source Run `stopping`, enqueue abort and expire approvals. Portal `POST /api/v2/tasks/{task_id}/switch`. |
| get-switch-handoff | daemon | Workrooms_showSwitchHandoff | read-only | fresh-read | Read durable handoff and seeding coordinates for participating instance. |
| complete-switch | daemon | Workrooms_completeSwitch | switch_id | canonical-body | Matching persisted stop, committed source End (`terminal_transition_id`), seeding/evidence and fence → `completed`; clear switch fence and queue target wake. Failure → `aborted` subject to guard; an unproven or unterminated source refuses with `stop_not_proven` and neither branch reopens the source. |
| record-switch-resumed | daemon | Workrooms_recordSwitchResumed | switch_id,target_run_id,target_turn_id | matching-receipt | Matching target Run/turn/fence provides resumed evidence; cannot invent a target launch or grant authority. |

### 3.5 Snapshot Relay

```text
staged ─driver consent─> consented ─target reservation─> reserved ─verified readback─> transferred
  └─────────expiry / abort───────────────────────────────┘  └─reconcile─> rolling_back ─proof─> aborted
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| stage-relay | daemon | Tasks_stageRelayTransfer | no-durable-key | creates-transfer | Bound source, no active owner/switch; stage exact immutable Git candidate and manifest; retry can allocate another transfer. |
| consent-relay | control | — | transfer_id | same-consent | Driver authorizes exact candidate, digest, target and expiry; not permission to regenerate the preview. |
| get-relay-transfer | daemon | Workrooms_showRelayTransfer | read-only | fresh-read | Read current transfer state as an authorized participant. |
| reserve-relay | daemon | Workrooms_reserveRelayTransfer | transfer_id,target_worktree_id | current-reservation | Valid consent, matching target checkout, no occupancy or conflicting reservation → reserve both worktree coordinates. |
| complete-relay | daemon | Workrooms_completeRelayTransfer | transfer_id | matching-readback | Reserved → transferred on exact verified target checkout, candidate OID and manifest digest; rebind Task atomically and fence former host. |
| reconcile-relay | daemon | Workrooms_reconcileRelayTransfer | transfer_id | current-state | Read transferred/aborted result or move reservation to `rolling_back`; complete rollback before dropping its fence. |

### 3.6 GDD and PR-review intents

```text
GDD: pending ─admit─> dispatch_admitted ─validated receipt/reconcile─> final
      └─pause─> superseded        └─pause or unknown─> potentially_issued/unknown_needs_readback ─readback─> final
PR review has a separate poster-owned request and receipt state machine; no shared "success" flag.
```

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| resume-gdd | control | — | task_id,client_command_id | command-receipt | Driver/mode CAS, pausing barrier and unresolved effects checks; an unbound Task is refused with `binding_required` before any mode change or stage enqueue (`0047a`). Bound Task freezes policy/contract/bundle and enqueues the first stage. |
| list-gdd-requests | daemon | Gdd_pendingGddStageRequests | read-only | fresh-read | List stage requests runnable for this instance. An unbound writer stage is not offered as runnable (`0047a`); read-only stages stay listed. A list result is not admission. |
| freeze-gdd-subject | daemon | Gdd_freezeGddSubject | run_id | matching-oid | Check live stage fence and pin commit OID; cannot replace a frozen subject for that Run. |
| create-gdd-intent | daemon | Gdd_createGddIntent | task_id,action_key | matching-intent | Verify frozen coordinates, materialize pending intent or replay equivalent stored intent. |
| list-gdd-intents | daemon | Gdd_pendingGddIntents | read-only | fresh-read | Daemon default lists recoverable publish intents scoped to the admitted instance; `all=true` also lists eligible pending intents. Discovery is not send authority. |
| admit-gdd-intent | daemon | Gdd_admitGddIntent | intent_id,instance_id,run_id | readback-only | Pending → dispatch admitted on authoritative fences/destination. Exact owner replay allows readback, not duplicate send. |
| record-gdd-effect | daemon | Gdd_recordEffectReceipt | task_id,action_key | matching-outcome | Validate admitted effect, subject, outcome and receipt; settle and advance GDD only through the durable owning transition. |
| reconcile-gdd-intent | daemon | Gdd_reconcileGddIntent | intent_id | matching-readback | Supply authorized provider readback to settle potentially issued effects; unknown must remain unresolved. |
| list-pr-reviews | daemon | Gdd_pendingPrReviews | read-only | fresh-read | Discover work scoped to the authorized dedicated poster. |
| admit-pr-review | daemon | Gdd_admitPrReview | request_id,instance_id | readback-only | Authorize exact poster and frozen provider subject; take one send admission. |
| record-pr-review | daemon | Gdd_recordPrReviewReceipt | action_key | matching-outcome | Validate provider receipt or conservative unknown against admitted request; do not publish again on replay. |

### 3.7 Other daemon operations

| Transition ID | Surface | Operation | Durable key | Replay | From → to; guard and effect |
| --- | --- | --- | --- | --- | --- |
| auth-discovery | daemon | Auth_authConfig | read-only | fresh-read | Browser and daemon fetch Entra and protocol configuration. |
| enroll-instance | daemon | Auth_enrollInstance | proof_sha256 | enrollment-receipt | Delegated Entra proof authorizes owner/machine enrollment; receipt stores the proof digest and protected response for exact replay within its validity. |
| re-enroll-instance | daemon | Auth_reEnrollInstance | proof_sha256 | enrollment-receipt | Verify existing owner/machine; rotate credential, retain ID and record enrollment receipt. |
| heartbeat | daemon | Instances_worktreeHeartbeat | no-durable-key | fresh-sample | Refresh instance/worktree observations; reported claims do not reconcile Control ownership. |
| fetch-team-credential | daemon | Instances_showCredential | read-only | fresh-read | Check current scoped authority and fetch an allowed credential by name. |
| mint-recall-token | daemon | Auth_createRecallToken | no-durable-key | mints-token | Issue separate scoped recall token tied to its parent; retry is not same-token replay. |
| ingest-archive | daemon | Archive_ingestArchive | instance_id,batch_id | canonical-body | Scrubbed archive batches deduplicate by scoped batch ID and compare submitted digest; mismatched body cannot replay. |
| get-harness-bundle | daemon | Harness_currentHarnessBundle | read-only | fresh-read | Read current or authorized pinned harness bundle. |
| list-harness-approvals | daemon | Harness_harnessApprovals | read-only | fresh-read | Read team artifact approvals. |
| read-harness-drift | daemon | Harness_harnessDrift | read-only | fresh-read | Read instance-projected harness drift. |
| submit-harness-proposal | daemon | Harness_submitHarnessProposal | instance_id,proposal_id | current-preview | Create pending proposal; changed preview invalidates old consent except during admitted apply. Identical pending/consented preview returns current status. |
| observe-or-admit-harness-apply | daemon | Harness_harnessProposalStatus | instance_id,proposal_id,proposal_sha256,attempt_id | current-admission | Status-only GET reads; with `admit=true` it persists the attempt for the exact consented digest. Legacy `x-idempotency: read_only` does not describe the mutating branch. |
| settle-harness-apply | daemon | Harness_harnessProposalApplied | instance_id,proposal_id,proposal_sha256,attempt_id | applied-state | Admit → applied with matching attempt; already-applied readback checks the preview digest. |
| release-harness-apply | daemon | Harness_harnessProposalReleaseAdmission | instance_id,proposal_id,proposal_sha256,attempt_id | current-admission | Clear only owning in-flight apply admission after no local write; no-op if already released while still consented. |
| fleet-join | daemon | fleet:*/phx_join | no-durable-key | new-socket | Authorize team presence and establish socket. |
| session-join | daemon | session:*/phx_join | no-durable-key | new-socket | Authorize credential-bound socket. Accepts an instance credential; no caller in the shipped Go daemon. |
| session-checkin | daemon | session:*/checkin | no-durable-key | fresh-sample | Acknowledge live session presence; not lease renewal. No caller in the shipped Go daemon. |
| retired-transport | retired | — | — | — | `/api/v1/*` gives `410 protocol_retired`; inbound `run:turn_started`, `run:diff_update` and browser channel command twins retired in `0032`. Outbound `run:turn_started` is still a notification. |

## 4. Derived predicates and reconciliation

Since `0049c`, every predicate ships as one Control reader (`SymmetryControl.Predicates`) over one
PostgreSQL view created by `20261230000000_derived_pause_and_drain.exs`. `Gdd.resume_gdd/3` and
`Driver.pause_take_over/3` read the same views; the stored `tasks.pausing_until_stop_of_*` columns
and target selection are removed.

| Predicate | Shipped definition and SQL view |
| --- | --- |
| `live` | Non-ended Run (`claimed`, `running`, `stopping`) with a live lease (`expires_at >= now()`), `protocol_live_runs`. Expiry is not Stop and retains writer occupancy. |
| `occupied` | An admitted writer Run without a resolution fact (`run_stops`, `run_stops_legacy`, `run_no_launch_stops`, `run_admin_stops`, or `run_legacy_retirements`) on its admitted worktree, current claim worktree, or pre-cutover bound Task worktree, `protocol_occupied_worktrees`. |
| `pause_satisfied` | No unresolved writer Run for the Task (effective Task from the execution request or workroom), `protocol_pause_satisfied_tasks`. |
| `resume_allowed` | `pause_satisfied`, no live writer Run for the Task, no occupied Task worktree, and no unresolved GDD or PR effect (`dispatch_admitted`, `running`, `potentially_issued`, `unknown_needs_readback`), `protocol_resume_allowed_tasks`; driver, mode and binding authorization stay independent. |
| `drained` | `protocol_drain_residuals` counts live Runs, distinct occupied worktrees, open claims, pausing Tasks, active switch handoffs, active relay transfers, unsettled GDD intents and unsettled PR reviews, and exposes the Control-side `control_drained` answer. |

Heartbeat reconciliation compares each registered worktree's reported `(claim.state, owner_run_id)`
with `protocol_occupied_worktrees`. Divergence records one `worktree_reconcile_requests` row per
`(instance_id, worktree_id)` with reason `control_occupied_daemon_unclaimed`,
`daemon_claimed_control_unoccupied` or `owner_mismatch` and returns an additive optional `reconcile`
list in `WorktreeHeartbeatAck`; agreement resolves the request. The report never clears a claim,
writes stop proof or clears occupancy; the daemon replays its journal on a reconcile request.
`Forfeit`, `NoLaunchStop` and `legacy_retired` resolve derived occupancy/pause/drain but are never
`WaitStopped` proof, release replay evidence or switch I4 seed. Lease expiry, historical missing
proof and silence authorize no switch seeding.

## 5. Delivery and failure actions

For every operation, look up method/path or topic, credential and models by `Operation` in the
[manifest](generated/protocol-manifest.json). Use the single [error catalog](generated/errors.json)
for code and retry disposition; below are lifecycle-specific actions, not a second status-code
catalog. A reply before commit is not an ACK; committed state before ACK is possible on every path.
A transport failure alone cannot distinguish pre-commit from post-commit.

| Operations | First-send storage and acknowledgement | On failure or loss |
| --- | --- | --- |
| `bind-task` | Idempotent by `client_command_id` and natural matching-binding replay; one initial binding writes `host_instance_id` + `worktree_id`, bumps room state version, and notifies `room_state`. | `binding_exists` and `driver_revision_mismatch` are `after_refresh` state conflicts that change nothing; non-driver, foreign/revoked instance, and unregistered checkout refusals change nothing. Never bind via SQL; Relay alone rebinds. |
| `admit-run` | `0049b`: daemon journals the exact scrubbed Admit body with a UUIDv7 `claim_id` before local Reserve and first send; Control stores `runs.claim_id` uniquely and replays exact same-body/same-instance admissions while `claimed` with a rotated token. | `no_runnable_request` means no runnable selection, not proof an earlier Admit did not commit. Replay the stored body/key after ACK loss or restart; different body/instance is `idempotency_conflict`, replay after Start is `run_already_active` and never rotates a running token. |
| `start-turn`, `publish-reply`, `hold-draft` | `0049a`: daemon outbox row journaled with the exact scrubbed body before first send; Control stores immutable `(run_id, turn_id)` receipts. Open Start replays its stored seed; closed Start returns `turn_closed`; exact Publish/Hold replay returns the stored result, and a different body returns `idempotency_conflict` without mutation. | Replay the same stored body in outbox sequence with the owning instance token after ACK loss/restart; remove the row only after accepted or replayed Control response. On `stale_room_seq`, retire the refused Publish row and journal Hold for a stale reply, not blind publication. Refresh seed/redaction on the applicable error; do not treat a rejected preview or reply as permission to relaunch. |
| `settle-terminal`, `record-gdd-effect`, `record-pr-review`, switch stop/completion | Durable daemon outbox before first send when using the journaled product path; replay same operation/body in monotonically assigned outbox sequence (0041), not wall time or lexical ID. An accepted/replayed settlement ACK removes only the matching journal entry. Switch stop/completion carry the four-field `StopProof`; `NoLaunchStop` is a separate outbox body/model. | Ownership/token/grace loss does not grant a new terminal; exact authorized stored terminal replay is allowed after grace. `idempotency_conflict` and a different terminal cannot be retried as new outcomes. External-effect ambiguity requires readback, not a second send, even if intent admission replies again. |
| `release-worktree`, `project-diff`, `no-launch-stop` | Local stop journal before release; interactive evidence projection and diff failure never suppress Stop or release. Heartbeat/recovery replays ready release with the exact four-field `StopProof` (`run_id`, `claim_id`, `os_mechanism`, `wait_stopped`) or the exact `NoLaunchStop` body after restart. Control's stop commit and the local ACK/delete are separate; only the exact ACK clears its own stopped lock. | Ownership/fence mismatch never frees a successor. `2.2.0` removes the any-409 tolerance and maps `stop_proof_mismatch`, `worktree_claim_not_found`, `worktree_claim_not_owned`, `switch_in_progress`, `idempotency_conflict`, and `unproven_stop` distinctly; an unclassified response leaves the journal blocked for reconcile. Never infer a durable ACK from a transport failure. |
| Switch and relay preparation, reservation, completion, reconciliation | Read exact handoff and transfer state. Relay imports match the immutable candidate; reservation protects both checkouts. Switch local install requires exact `switch_id` marker (or Constructed Context fallback), not a CWD/time heuristic. | Failed/lost transfer after reservation must reconcile and complete rollback if requested; no fresh candidate under old consent. Without valid source Stop, a switch remains blocked, even after a timeout. |
| `ack-command-delivery`, steer settlement, channel reads/preview | Commands ordered by `command_seq`; delivery ACK is distinct from the daemon's persisted turn-bound steer application/non-application evidence replayed by HTTP. Preview and socket refs are not journals. | Rejoin and pull after loss; gap/redaction resets the room cut. Only verified non-application may convert a steer to wake; unknown holds. Drop tentative previews after settlement; never use them to advance the watermark. |
| Enrollment, registration, discovery/read, heartbeat, harness, recall, archive, approval | Use each row's key/status; archive batch and enrollment proof can read back a matching receipt. Registration/heartbeat refresh state; proposals use preview/attempt ownership; recall issuance has no same-token replay. | `never`: stop that request; `after_refresh`: read authoritative state before deciding whether still applicable; `backoff`: retry same eligible operation with backoff; `reconcile`: read back the uncertain effect/state before any new action. No ambiguous response authorizes a new external write. |

**Visible Publish receipt (fixed in `0049a`):** Control's ordinary agent message previously stored
`payload.turn_ref` (even `null`), which the closed `RoomEventMessagePayload` schema rejects in the
HTTP receipt and live `room:event` frames after the event committed. `0049a` omits that forbidden
member, so an ordinary visible reply commits and returns a schema-valid receipt; the daemon's
journaled exact replay recovers the same committed result across ACK loss or restart.

Target sequence for writers (`0049b` + `0040`): journal Admit → Reserve → Admit → execute → journal
Stop (`StopProof` or separate `NoLaunchStop`) → accept Stop → exact matching local ACK releases
reservation/lock. `0049a` journals Start/Publish/Hold. Admit is journaled with its UUIDv7 `claim_id`
before first send; diff failure never suppresses Stop.
Renew from the supervisor, never revive after expiry and never use a heartbeat as Renew or Stop.
Control owns accepted state; the daemon owns retry custody until a matching ACK.

## 6. Product paths and loss

| Entry | Shipped sequence and reach | Approved change |
| --- | --- | --- |
| Portal Task creation / promotion | Creates unbound Task/Workroom and never chooses a host at admission. An enrolled daemon may register worktrees without binding any Task. `0047a` refuses unbound writer admission and `resume_gdd` with `binding_required`; `0047b` adds driver-consented initial Bind (`POST /api/v2/tasks/{task_id}/bind`) selecting an owned enrolled instance and a registered worktree; read-only work remains admissible. Snapshot Relay alone rebinds. | `0049b` reserves locally before writer Admit. |
| Portal room post → daemon `workroom` | Post → wake/steer → journal Admit + local Reserve → Admit → Start → Publish/Hold → End; Stop attempt. `0047a` refuses an unbound writer Admit with `binding_required` before any Run, claim, local lock or process, so only read-only Runs are admissible on unbound Tasks. After `0047b` Bind, writer admission takes the Control claim on the bound worktree and the existing turn path is product-reachable; `0047c` refuses a stopped Run's reacquisition and leaves the stop journal intact; `0048a` journals and sends End after published, held or silent settlement, `stopped` after a delivered abort, and `failed` after failed/unstarted attempts (End does not free occupancy; empty command is refused before Admit); `0049a` journals Start/Publish/Hold before first send and returns their immutable Control result on exact replay; `0049b` journals Admit with UUIDv7 `claim_id` before local reservation and replays lost-ACK admissions. | `0049b` reservation/admission and 0040 `StopProof` complete this cut. Native session continuity is independent of Run continuity. |
| Portal `resume_gdd` → resident polling | `0047a` refuses `resume_gdd` on an unbound Task with `binding_required` before a mode change or stage enqueue and lists no unbound writer stage; read-only stages keep their behavior. After `0047b` Bind: freeze tuple → list stage → resolve `local_worktree_id` → journal Admit + local Reserve → Admit → freeze/verify stage subject → create/admit effect → execute or readback → effect and terminal outbox. `0049b` resolves the writer workdir from the reserved physical identity, never `display_path` or CWD. `0048b` renews long stage leases from the supervising goroutine while heartbeat continues, and the Oban grace reaper settles overdue Runs as `failed` with the request held for a human. | Bound writer Resume, physical reservation and local-ID stage listing are shipped in `0049b`; later lifecycle changes follow the queue. |
| Portal Pause & Take Over / Take Driver | Driver CAS, fence stage intents, abort, store launch-bound pause target. `resume_gdd` requires more than takeover or successful terminal. | `0049c` derive barriers; terminal and stop stay independent. |
| Portal Switch Agent | Initiate → durable abort → `WaitStopped` → stop receipt (atomically ends source Run/Request) → seed/install/fallback → completion → target Admit/Start → resumed receipt. `0047b` Bind makes a product-bound source reachable; `0048a` walks the product-bound HTTP switch stop/end/completion and fixture suites cover resumed identity and fences. | Later lifecycle changes follow the queue. |
| In-place relay / Snapshot Relay | Driver transfer needs no Git movement. Snapshot Relay stages exact candidate → consent → reserve → verified import → rebind. `0047b` Bind supplies the source binding; the product-bound stage/consent/get/reserve/complete path and former-host refusal are witnessed without SQL binding. | No lifecycle change beyond `0049b` reservation order; Relay alone remains the rebind path. |
| Daemon disconnect/restart or lost ACK | `serve`/`recover` replay sequenced outbox under surviving instance credential; heartbeat replays ready releases; recover exact Admit, Start/Publish/Hold/stop/terminal without the memory-only Run token. Started SQLite rows do not prove OS stop; `0049b` journals Admit and local reservation before first send and replays the same `claim_id`. | `0049b` journals Admit after local reservation and keeps the stopped lock/journal until exact ACK; fail-unstarted attempts journal separate `NoLaunchStop`; `0049c` reconcile reports, retain claim without proof. Abrupt POSIX death remains insufficient. |
| Expired lease, revoked or lost instance | Lease blocks new activity; after grace rejects new terminal. `0048b` adds per-supervisor Renew and an Oban grace reaper that ends overdue Runs as failed and holds the request for a human, with no Stop, requeue or occupancy release. `0048c` adds authorized revoke/loss Forfeit: unfinished Runs end as forfeited, active Requests are held for a human, unstopped writers receive one immutable administrative stop, and matching claim occupancy clears without writing `run_stops`/`WaitStopped` or seeding a switch; real stops and committed terminals stay intact. | `0048c` authorized Forfeit; no automatic requeue or fabricated stop proof. |
| Operator cutover / drain | Retired in `0043`: the fresh-install product ships no legacy-fleet cutover bridge, drain endpoint, or daemon attestation; derived residual views remain. | No planned activation; [0045](../docs/goals/archive/0045-default-deny-drain-with-operator-recovery.md) was withdrawn by owner decision e5169. |

## 7. Invariants and liveness targets

- **I1, exclusion:** at most one live writer process tree per `(instance_id, worktree_id)` across
  aliases and rooms; every writer path journals and locally reserves the registered physical
  `local_worktree_id` before Admit, and only same-occupancy accepted Stop (`StopProof` or verified
  `NoLaunchStop`) releases the claim. `0047a` refuses unbound writer admission with
  `binding_required`; `0047b` Bind makes bound writer execution product-reachable while Relay
  remains the only rebind; `0047c` removes the legacy CLI launch minter and refuses same-Run
  reacquisition after a stop fact; `0049b` removes the legacy claim route and makes local
  reservation the single pre-Admit authority on interactive, GDD and switch-target paths.
- **I2, bounded execution:** one initial wake XOR steer per target; only proven non-application
  converts once. For epoch `E`, logical turns ≤ `(initial_targets + max_agent_hops) ×
  (1 + max_reconcile_attempts)`, with `max_reconcile_attempts = 2`; old epoch cannot spend new credits.
  Keep the physical generation constraint, not automatic retry. End with failure, expiry, or
  forfeiture moves the target request to `held_for_human`, not another attempt.
- **I3, freshness:** a published agent message at sequence S requires an authoritative contiguous
  cut through S−1, from Start or matching applied steer receipts, not merely a command pushed/ACKed.
- **I4, switch:** no target writer starts before durable source `WaitStopped`; `NoLaunchStop`,
  `Forfeit`, logical End and timeouts are insufficient. `0048a` records source End atomically with
  accepted `WaitStopped`, and completion refuses without that committed End.
- **E1, eventual End (target):** after Admit, fair supervisor delivery or a fair reaper eventually
  settles each Run (for kept-live Runs assume the workload eventually completes or gets stopped).
- **E2, eventual free (target):** given fair Stop delivery/ACK replay, fair reaping and authorized
  Forfeit when required for a lost/revoked instance, occupancy eventually clears. A still-running
  healthy workload, withheld operator recovery, or absent physical proof is not a liveness witness.

## 8. Conformance and change rules

`bun run .harness/check.ts --group contracts --json` compiles TypeSpec, checks protocol artifacts and
reconciles daemon operations against these Markdown tables in both directions. The same group
checks generated topology against the compiled Phoenix routes and channel handlers. A dormant
Elixir helper cannot certify a wire transition. The generated transition table carries the Replay
classification into [`ExecutionProtocolConformanceTest`](../control/test/execution_protocol_conformance_test.exs).

`bun run .harness/check.ts --group control --json` runs the PostgreSQL 18 conformance suite.
Requests enter through real Workroom request creation and admission, not a SQL-created Run,
lease, or binding; assertions read the committed tables and wire responses. P-E uses the real
read-only admission-loss case, not a synthetic bound writer. P-J sends the same Start after Publish
via the public mutation owner (`409 turn_closed`); `0049a` `turn_receipts_0049a_test.exs` walks
the product-bound durable Start/Publish/Hold receipts.
After `0047a`, unbound writer admission and `resume_gdd` are refused with `binding_required`; the
suite witnesses that refusal and keeps read-only execution rows walked. `0047b` adds the real
driver-consented Bind admission path; product-bound writer, GDD, and Relay witnesses enter through
that path without SQL-created bindings.

| Shipped execution rows | Conformance witness or explicit limit |
| --- | --- |
| `bind-task` | Bind case (`0047b`): real driver session binds a Task to a registered worktree on an owned instance over HTTP; stale driver revision, non-driver, another user's instance, unregistered/mismatching checkout, and a second Bind to another target leave the binding unchanged; exact repeat replays unchanged. `bind_heartbeat_lock_order_test.exs` (`0047c`) adds a two-connection bind/heartbeat deadlock regression under task → room → worktree → instance order. |
| `admit-run`, `start-turn`, `publish-reply` | P-E, P-J, visible Publish and silent `NO_REPLY` cases: actual admission, schema-valid visible receipt without `turn_ref`, one event/closed turn, exact Start/Publish replay with stored attributes, different-body conflict, and `turn_closed` after close. `0047b` walks bound writer Admit, Start, and reply publication after Bind; `0048a` `settle_runs_0048a_test.exs` proves Start and publish never move `stopping` back to `running`; `0049a` `turn_receipts_0049a_test.exs` proves durable bound-admission Start/Publish/Hold receipts and instance-token replay; `0049b` `writer_occupancy_0049b_test.exs` proves claim_id Admit binding, exact replay/token rotation and post-Start refusal. |
| `hold-draft` | Stale reply case: refusal, one Held Draft, exact replay (including after close with the instance token) and admission of its real read-only reconcile request; a different-body replay conflicts without mutation. |
| `request-approval`, `settle-terminal` | Terminal/approval case: live rejection at expiry, new terminal in grace, approval expiry, authenticated recovery and conflict past grace, no Stop; `0048a` asserts the terminal receipt settles the Request to `done`, and `settle_runs_0048a_test.exs` covers failed → `held_for_human`, superseded preservation, clear active turn and stored terminal replay past grace. |
| `renew-run` | `0048b` `expire_runs_0048b_test.exs` proves a routed progress request extends `lease_expires_at` by 600s from the step clock at the exact expiry boundary, rejects strictly after expiry with `lease_expired`, survives concurrent expiry/terminal races, and never revives a terminal Run; `run_fence_conformance_test.exs` and HTTP conformance walk the routed operation against the frozen lease bound and receipt. |
| `expire-run` | `0048b` `expire_runs_0048b_test.exs` proves the reaper ends a non-ended Run exactly once strictly after `lease_expires_at + 480 s`, marks it `failed` with deterministic `expire-<run_id>`, holds the owning Request for a human without creating a Stop or releasing writer occupancy, skips Runs within grace or already terminal, and serializes against Renew and End through the locked boundary. |
| `refuse-unbound-writer` | Unbound-refusal case: real unbound interactive and GDD writer Admit and `resume_gdd` return `binding_required` before a Run, lease, Control claim, daemon lock, process, mode change or stage enqueue; `list-gdd-requests` offers no writer stage. Read-only work keeps its behavior. |
| `enqueue-or-steer`, `workroom-join`, `pull-commands`, `pull-events`, `forward-preview` | Unbound-refusal and read-only channel case (`0047a`): a real public post enqueues a pending wake that Admit refuses with `binding_required` before a Run or claim; a real read-only Run joins, pulls events and empty commands, and forwards a preview. `0047b` adds an admitted writer case for freshness/steer: (I3) watermark advances only on the verified in-turn receipt and a post becomes one steer, not a second wake. |
| `ack-command-delivery`, `settle-steer-applied`, `settle-steer-unapplied` | `0047b` admitted-writer steer case dispatches then applies the command with a contiguous in-turn receipt; existing steer settlement suites cover unknown/non-application on fixture Runs. |
| `register-worktree`, `heartbeat`, `release-worktree`, `no-launch-stop`, `project-diff` | Unbound-worktree case: real registration and heartbeat do not create a binding, owner or renewal; an unbound writer Admit refuses with `binding_required` without creating a Run, lease or claim; the read-only incarnation proves release (`worktree_claim_not_found`), no-launch-stop and diff (`host_instance_mismatch`) refuse without changing durable state. `0047b` walks real bound registration, Admit-taken claim, release, and diff after Bind. `0047c` keeps the stop journal and stops reacquisition; `0049b`/`0040` `writer_occupancy_0049b_test.exs` and `stop_proof_0040_test.exs` prove four-field `StopProof` identity, single stop per new Run, distinct release errors and `NoLaunchStop` refusal/settlement outside I4. |
| `initiate-switch`, `get-switch-handoff`, `record-switch-stop`, `complete-switch`, `record-switch-resumed` | `0048a` product-bound switch case (`switch_stop_conformance_test.exs`): Bind → writer Admit → HTTP switch initiate (`stopping`) → completion refusal before stop proof → HTTP stop proof atomically ends source Run/Request, clears claim and expires approvals → HTTP completion queues target wake → exact replay; fixture-backed suite covers handoff/completion/resumed identity and fences. |
| `stage-relay`, `consent-relay`, `get-relay-transfer`, `reserve-relay`, `complete-relay`, `reconcile-relay` | `0047b` product-bound Relay case stages from the Bind source, driver-consents, target reserves and completes on verified readback, then refuses former-host writer actions; `0034e` covers exhaustive candidate/manifest/destination/expiry/rollback mutations. |
| `resume-gdd`, `list-gdd-requests` | Unbound refusal case (`0047a`): real `resume_gdd` returns `binding_required` over HTTP and the public seam, leaving mode generation, driver revision, events and execution requests unchanged; `list-gdd-requests` offers no writer stage. `0047b` binds the Task and then walks `resume_gdd`, bound writer listing with its worktree path, and real writer GDD admission. |
| `freeze-gdd-subject`, `create-gdd-intent`, `list-gdd-intents`, `admit-gdd-intent`, `record-gdd-effect`, `reconcile-gdd-intent` | `0047b` Bind makes the GDD entry product-reachable; existing executable intent suites use admitted/fixture Runs, and positive publication readback still needs provider evidence. |
| `list-pr-reviews`, `admit-pr-review`, `record-pr-review` | Separate Mode 3 poster ledger, not a Workroom Run. Existing [webhook-to-poster HTTP suite](../control/test/pr_review_http_test.exs) exercises all three operations through real webhook intake and stored review, with loopback provider/reviewer boundaries. |
| `stop-request` | Control path; existing [pause](../control/test/gdd_takeover_test.exs) and [stop-proof](../control/test/stop_proof_0040_test.exs) regression suites, not claimed as product-bound results here. |
| `forfeit-instance` | `0048c` `forfeit_instance_0048c_test.exs` proves authorized revoke/loss settlement with committed tables: unfinished Runs become `forfeited` with canonical `forfeit-<run_id>`, active Requests become `held_for_human`, one `run_admin_stops` row is written per unstopped writer, matching claims clear (including active-switch fences), real stops/terminals and the Task binding are preserved, unauthorized/active calls change nothing, and Forfeit never satisfies switch completion, stop proof, release replay or reacquisition. Real PostgreSQL connection races in `forfeit_instance_0048c_concurrency_test.exs` cover Expire/Forfeit, End/Forfeit and concurrent revoke/forfeit replay with one terminal, one administrative stop and one ledger fact. |
| Other §3.7 credential, presence, archive and harness operations | Topology and key coverage, not Workroom execution transitions; no PG Run-lifecycle witness claimed. |

Planned rows are unverified. Formal Run Fence and historical release models cover their bounded
seams, not this inventory or E1/E2.

Future cross-boundary goals cite the affected section here and update the table, TypeSpec and
evidence together. Semantic changes need the same independent review as wire changes.

## 9. Protocol changelog

| Goal / PR | Semantic delta |
| --- | --- |
| `0032` / [#429](https://github.com/wxxb789/symmetry/pull/429) | Canonical HTTP steer outcomes and diff, Control-owned turn notification, removed duplicate inbound WS paths. |
| `0039` / [#472](https://github.com/wxxb789/symmetry/pull/472) | Immutable per-launch stop fact and launch-bound pause. |
| `0041` / [#474](https://github.com/wxxb789/symmetry/pull/474) | Monotonic outbox sequence and forward-only replay. |
| [0046](../docs/goals/archive/0046-written-protocol-and-conformance.md) / [#481](https://github.com/wxxb789/symmetry/pull/481) | Written semantics and coverage; no runtime or version change. |
| [0047a](../docs/goals/archive/0047a-reject-unbound-writers.md) / [#482](https://github.com/wxxb789/symmetry/pull/482) | D7 interim `binding_required` refusal for unbound writer admission and `resume_gdd`; unbound writer stages are not listed; no version bump. |
| [0047b](../docs/goals/archive/0047b-explicit-worktree-binding.md) / [#484](https://github.com/wxxb789/symmetry/pull/484) | Driver-consented initial Bind (`POST /api/v2/tasks/{task_id}/bind`, `binding_exists`, portal worktree picker) and product-bound writer/Relay witnesses; no version bump. |
| [0047c](../docs/goals/archive/0047c-one-launch-per-run.md) / [#487](https://github.com/wxxb789/symmetry/pull/487) | One launch per Run: Control refuses reacquisition after any stop fact, daemon retains its stop journal and refuses stopped-Run reacquire, and legacy `symmetryd launch/claim/release` CLI/IPC paths are removed; no version bump. |
| [0048b](../docs/goals/archive/0048b-renew-and-expire-runs.md) / [#490](https://github.com/wxxb789/symmetry/pull/490) | Routed `recordProgress` (`POST /api/v2/runs/{run_id}/progress`, `renew-run`) renews a live lease by 600s; daemon renews from the supervising goroutine, not heartbeat; Oban expiry reaper ends Runs strictly after `lease_expires_at + 480 s` as failed with the owning Request held for a human; no wire version bump. |
| [0048c](../docs/goals/archive/0048c-forfeit-lost-instance.md) / [#491](https://github.com/wxxb789/symmetry/pull/491) | Authorized revoke/declared-loss Forfeit ships the `forfeit-instance` control transition: advances `revoke_epoch` once, ends unfinished Runs as `forfeited` with `forfeit-<run_id>`, holds active Requests for a human, expires approvals, writes one immutable `run_admin_stops` row per unstopped writer, and clears only matching claim occupancy without writing `run_stops`/WaitStopped, seeding a switch, or overwriting real stops/committed terminals; no wire version bump. |
| [0049a](../docs/goals/archive/0049a-replay-turn-start-and-publish.md) / [#492](https://github.com/wxxb789/symmetry/pull/492) | Durable `(run_id, turn_id)` Start/Publish/Hold receipts in Control plus pre-send daemon outbox journaling and exact replay; Start after close returns additive `turn_closed`; ordinary visible Publish omits the forbidden `turn_ref`; no protocol version, occupancy or lease change. |
| [0049b](../docs/goals/archive/0049b-writer-occupancy-and-admission.md) + [0040](../docs/goals/archive/0040-one-wire-stop-proof.md) / [#493](https://github.com/wxxb789/symmetry/pull/493) | Protocol `2.2.0`: daemon-journaled UUIDv7 `claim_id` plus local reservation before every writer Admit; unique `runs.claim_id` with exact replay/token rotation; `claim_id`-only Run Fence and retired `launch_id`/`receipt_id`/`runtime_epoch`/`generation` wire echoes and legacy claim route; one four-field `StopProof`, one stop per new Run, separate verified `NoLaunchStop` (never I4), distinct release errors without any-409 tolerance. Fresh-install cutover; no drain procedure. |
| [0049c](../docs/goals/archive/0049c-derived-pause-and-drain.md) / [#494](https://github.com/wxxb789/symmetry/pull/494) | Derived pause/occupancy/drain SQL views and `SymmetryControl.Predicates`; pre-cutover evidence-less history retired once as `legacy_retired`; stored pause-target columns removed; additive optional `reconcile` list on `WorktreeHeartbeatAck` records divergence and drives daemon journal replay without treating heartbeat, Forfeit, `NoLaunchStop`, expiry or retirement as WaitStopped/I4 proof; no version bump. |
| [0043](../docs/goals/archive/0043-retire-cutover-bridge.md) / [#497](https://github.com/wxxb789/symmetry/pull/497) | Retired the one-time legacy-fleet cutover bridge on a fresh install: removed `/api/v2/cutover/*` drain and inventory endpoints, `SymmetryControl.Cutover` and domain guards, `cutover_drain_*` error codes, daemon `cutover attest/gate` and handwritten WAL parser, bridge schema, runbook procedure, and upgrade rehearsal. Immutable stop evidence (`run_stops`, `run_stops_legacy`) and the `0049c` derived views remain; no version bump. |
