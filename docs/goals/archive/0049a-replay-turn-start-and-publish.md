# Goal 0049a — Durable Turn Start and Publish Receipts

Status: completed in [#492](https://github.com/wxxb789/symmetry/pull/492)
Cycle Budget: 6-10h (justified: daemon journal and matching Control receipt must ship together; max 24h full cycle)

**Prerequisite:** [0048c](0048c-forfeit-lost-instance.md) and [0041](0041-structural-drain-and-outbox-sequence.md) accepted.
**Core Design:** [D1/D9](../../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Turn and Delivery tables.

**Refinement (2026-12-27):** Confirmed one-day scope; no split into lettered goals.
`0048c`, `0041` and the `0046` protocol/conformance table are on main. D1/D9 and
`contracts/protocol.md` already carry the `(run_id, turn_id)` identities on
`startTurn`, `publishRoomMessage` and `holdRoomDraft`; this slice makes their
Control receipts and daemon outbox rows immutable without changing the wire
version, occupancy, or lease rules. `turn_closed` is an additive error-catalog
code for a Start replay after close. `0049b` still owns the early
pre-`failUnstarted` writer-claim strand, reservation order, launch/receipt ID
removal and the one wire bump; `0049c` owns derived pause/drain. Done-when is
checked by the named tests and exact-head harness gates below.

## Purpose and scope

Make Start and Publish/Hold replay independent of `active_turn_id`. Use `(run_id, turn_id)` and
the existing sequenced daemon outbox before first send. Replay the still-open Start receipt;
reject Start after close with `turn_closed`; recover the original Publish result, including room
sequence where applicable. Moving the journal or the Control receipt alone cannot survive ACK
loss. These keys already exist on the wire; move this delivery proof out of the breaking
occupancy cutover. Also drop the forbidden `event.payload.turn_ref` from an ordinary visible
Publish so the closed HTTP receipt validates and the daemon does not reject a committed success.
Do not change occupancy, lease rules, or the protocol version.

## Done when

- `control/test/turn_receipts_0049a_test.exs` proves over public HTTP on a real driver
  Bind → writer Admit admission:
  - An open Start exact replay using the run token and the owning instance token returns
    `replayed: true` with the original canonical seed, room sequence, state version and
    redaction version, does not bump `state_version` or `workrooms.updated_at`, and does not
    create a second Run/lease/turn receipt.
  - After a visible Publish (including a mention that spends a hop and creates one wake
    request), exact Publish replay with the run token and with the owning instance token after
    the turn closed returns the original `silent`, `seq`, `event`, `wakeups` and `room_seq`,
    leaves the one room event and one wake request unchanged, does not spend another hop, and
    does not emit a second `room:event`/`run:turn_ended` notification.
  - A different-body Publish replay returns `409 idempotency_conflict` and leaves the durable
    room event, room sequence, wakeups and turn receipt byte-identical. A same-body Publish
    replay after the owning lease expires still returns the stored result.
  - Start with the closed `turn_id` returns `409 turn_closed` (same or different body), leaves
    `runs.active_turn_id` nil, keeps the one message event and keeps the `turn_receipts` row
    closed; Start of a new `turn_id` on the still-running Run remains allowed.
  - Hold first acceptance stores the immutable held-draft result and closes the turn; exact
    Hold replay with the instance token after `active_turn_id` is cleared returns the original
    `seq`/`state` with `replayed: true` without a second `held_draft` event or reconcile
    request; a different-body Hold replay returns `409 idempotency_conflict` without mutation.
  - `Runs.settle_terminal/4`, switch-source Stop, Expire and Forfeit close an open turn
    receipt so a later Start replay for that turn returns `turn_closed`.
- `control/test/execution_protocol_conformance_test.exs` closes the 0046 review gap and the
  P-F/P-J branches: an ordinary visible Publish over HTTP returns `200` with a schema-valid
  receipt and a message payload without `turn_ref` (the event table has no `turn_ref` member);
  P-F exact Publish replay returns the stored result after `active_turn_id` is cleared; P-J
  Start after Publish returns `turn_closed` without reopening; the silent `NO_REPLY` and
  stale Hold cases keep their receipts and exact replays; `contracts/protocol.md` and generated
  transitions carry `start-turn`/`publish-reply` with durable key `run_id,turn_id`.
- `daemon/cmd/symmetryd/workroom_turn_receipt_test.go` proves through `executeAdmittedTurn`
  and the real `internal/control` HTTP client against a contract-validating fake Control:
  - Start, Publish and Hold are each journaled in SQLite before first send with the exact
    scrubbed bytes that are sent. When Control commits but the first ACK is unreadable, the
    daemon replays the identical bytes with the owning instance token, receives Control's
    stored result, acknowledges the outbox row, executes the child once, sends one End, and
    leaves no pending outbox row. A stale Publish retires its refused row, journals and sends
    exactly one Hold row, then sends one End.
  - After a simulated crash/restart (store close and reopen, no in-memory run token),
    `replay.Runner` drains pending Start/Publish/Hold rows with the instance token and exact
    stored payload bytes, acknowledges only after accepted/replayed responses, and a second
    runner sends nothing. A pending Start row replayed after Control returns `turn_closed` is
    retired without blocking later rows.
  - Crash before first send (row present, Control has no stored result) replays and commits
    once; crash after commit/no ACK (stored result present, no duplicate mutation) replays the
    stored result with zero new event/wakeup count; removing the outbox row sends nothing
    (missing journal), and discarding Control's stored Publish result after clearing the turn
    makes exact Publish replay fail with `409 turn_not_active` (missing stored result) while
    the outbox row remains pending.
- Must-fail (run each mutation on the final tree, record exact failing test names and
  assertions in the PR):
  - Discarding the immutable Publish receipt in Control after clearing `active_turn_id`
    (not storing `turn_receipts.publish_receipt`) fails the exact Publish replay case in
    `turn_receipts_0049a_test.exs` and `execution_protocol_conformance_test.exs` with
    `turn_not_active` instead of the stored result.
  - Allowing Start-after-Publish to reopen the turn (skipping the closed-turn check) fails the
    P-J/closed-turn assertion with `active_turn_id` reopened and a `200` instead of
    `409 turn_closed`.
  - Re-introducing `turn_ref` in Control's ordinary message payload fails the visible Publish
    conformance case on the closed `RoomEventMessagePayload` schema.
  - Removing the pre-send daemon outbox journal or its exact-body replay fails
    `workroom_turn_receipt_test.go` on the missing journal row / missing exact replay request.
- `bun run .harness/check.ts --group contracts --json`, `--group control --json`, and
  `--group daemon --json` exit `0` on exact head; zero P0–P2 independent review findings and
  no unresolved threads. `run_stops`/`run_stops_legacy`, occupancy, lease rules and the
  protocol version stay unchanged. Stop for missing authority, an unproved ordering premise,
  a required wire bump, or 24h active; report external wait separately.
