# Goal 0049a — Durable Turn Start and Publish Receipts

Status: provisional — revalidate before activation
Cycle Budget: 6-10h (justified: daemon journal and matching Control receipt must ship together; max 24h full cycle)

**Prerequisite:** [0048c](0048c-forfeit-lost-instance.md) and [0041](0041-structural-drain-and-outbox-sequence.md) accepted.
**Core Design:** [D1/D9](../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Turn and Delivery tables.

## Purpose and scope

Make Start and Publish/Hold replay independent of `active_turn_id`. Use `(run_id, turn_id)` and
the existing sequenced outbox before first send. Replay the still-open Start receipt; reject Start
after close with `turn_closed`; recover the original Publish result, including room sequence where
applicable. Moving the journal or the Control receipt alone cannot survive ACK loss. These keys
already exist on the wire; move this delivery proof out of the breaking occupancy cutover. Do not
change occupancy, lease rules, or the protocol version.

## Done when

- At a controlled crash or ACK-loss boundary, replay Start/Publish through actual daemon delivery
  and Control on a bound admission. An open Start returns its original seed; a closed turn cannot
  open again or execute twice; Publish exact replay returns the original result and does not spend
  a hop or emit another room event. A different-body replay cannot mutate the settled result.
- Must-fail (P-F, P-J): discarding the immutable Publish receipt after clearing the active turn
  makes exact replay fail; allowing Start-after-Publish reopens the turn and fails the durable
  closed-turn assertion. Crash before first send versus after commit/no ACK distinguishes missing
  journal from missing stored result. End delivery neither drops nor duplicates a reply.
- `bun run .harness/check.ts --group contracts --json`, `--group control --json`, and
  `--group daemon --json` exit `0` on exact head. Stop for missing authority, an unproved ordering
  premise, a required wire bump, or 24h active; report external wait separately.
