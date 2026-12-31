# One run per execution incarnation

**Accepted:** 2026-12-25, owner decisions D0–D9 and the NoLaunchStop wire clarification (Orca item 194).

The [protocol analysis](../evidence/symmetry-protocol-analysis-2026-12-25.md#7-owner-decisions)
found that an Execution Request, its Run, and physical worktree occupancy had no shared lifecycle.
The product could not bind tasks, interactive and switch-source runs did not end, and replays
depended on mutable state. Making the existing launch and receipt IDs mandatory would preserve
an otherwise unused multi-launch Run and complicate every fence, stop, and replay.

| Decision | Approved change and reason |
| --- | --- |
| D0 | Freeze protocol-touching goals until [0046](../goals/archive/0046-written-protocol-and-conformance.md) lands; `0047` is the one exception. Do not extend the completed `0042` model or start new `0034e`-derived protocol work during the freeze. |
| D1 | One Run is one incarnation, including an admission that never starts. Stage 1 rejects reacquisition after any stop for that Run, removes receipt-erasing local reacquisition, and removes the `launch`/`claim`/`release` CLI (not `recover`) without a version bump. Stage 2 uses a daemon-minted, journaled UUIDv7 `claim_id` as the immutable admission key; retire `launch_id` and `receipt_id`. |
| D2 | Only an explicit driver-consented portal `Bind` gives an unbound Task a registered worktree on the driver's instance; Snapshot Relay alone rebinds. Refuse unbound interactive and GDD writers with `binding_required`; first daemon to poll must not choose the host. |
| D3 | Renew each live lease from its process supervisor, via routed/fenced `record_progress`, not heartbeat. Reap after lease plus grace; use authenticated `Forfeit` for an instance revoked or declared lost, not as OS stop proof. No automatic requeue; failed, expired, or forfeited requests go to `held_for_human`. |
| D4 | After D1–D3, derive task pause satisfaction from the stop facts for writers admitted after cutover; remove stored pause targets. Reconcile pre-cutover history separately with `legacy_retired` for history without evidence and `Forfeit` for lost instances; neither fabricates physical stop evidence. |
| D5 | Specify semantics in `contracts/protocol.md` beside TypeSpec wire shapes; require `x-transition`, `x-idempotency-key`, and executable conformance. Prose alone cannot detect a missing transition. |
| D6 | At the single D1 stage-2 bump, drop `runtime_epoch`, `generation`, and redundant incarnation echoes from mutating wire models. Keep the database generation column, CHECK, and unique attempt index. |
| D7 | Even before Bind is available, refuse unbound `resume_gdd` and interactive/GDD writer admission with `binding_required`. Keep the fail-closed pause guard for existing unbound work until the derived barrier replaces it. |
| D8 | Retain colliding historical proofs in an append-only set keyed by `(run_id, launch_id, receipt_id, source)`. Exact authenticated replay can match any member. Neither arrival order nor source type establishes a winner. |
| D9 | One interactive Run per turn; the daemon sends End after reply settlement. Native session continuity does not reuse Run authority. |

**NoLaunchStop wire clarification (2026-12-25, owner decision e5080):** At the D1 stage-2/D6
cutover, the four-field `StopProof` is only for actual `WaitStopped`. Verified `NoLaunchStop`
settles an attempt that never started through a separate fenced, replayable transition. It may
release matching occupancy, but is not OS stop evidence and cannot satisfy Agent Switch I4.

**Amendment ([ADR-0006](0006-pre-1-0-no-compatibility.md), 2026-12-30):** the pre-cutover parts of
D4 (`legacy_retired` reconciliation) and D8 (the historical proof set keyed by
`(run_id, launch_id, receipt_id, source)`) are withdrawn. There is no pre-cutover data to reconcile:
the PostgreSQL baseline keys `run_stops` by `run_id` with the daemon-minted `claim_id`, one Stop
Proof per Run, and exact replay of that proof stays idempotent.

The [lifecycle design](../design/collaboration-and-context.md#7-formal-state-table--required-property-suite)
is the approved target, not a claim about the current wire. The [goal queue](../goals/README.md#execution-lifecycle-queue)
records when each boundary changes.
