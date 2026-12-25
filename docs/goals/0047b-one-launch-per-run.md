# Goal 0047b — One Launch Per Run on the Existing Wire

Status: provisional — revalidate before activation
Cycle Budget: 4-8h (max 24h full cycle)

**Prerequisite:** [0047a](0047a-explicit-worktree-binding.md) and [0039](0039-immutable-run-stops.md) accepted; D0 permits this `0047` slice before `0046` lands.
**Core Design:** [D1 stage 1](../adr/0005-control-daemon-execution-lifecycle.md).

## Purpose and scope

Make a stopped Run ineligible to acquire again, even with a different legacy launch or receipt.
Remove the daemon's receipt-erasing same-Run reacquisition and the operator CLI `launch`, `claim`,
and `release`, including their IPC paths. Keep `recover`, current wire fields, historical replay, and
the 0039 stop facts. A Control-only guard would still leave a second launch minter and a daemon
journal-erasure path; the removals are part of the same observable invariant. D1 stage 2 owns the
old claim route and field retirement.

## Done when

- After an accepted Stop, a new Run on the same worktree can acquire it; the old Run cannot,
  including while `stopping` or following a switch. Exact prior stop replays preserve the successor
  and journal. The old CLI commands have no dispatch path; supported admission and `recover` work.
- Must-fail (P-A, P-G, P-L, G-B2/G-B3): restoring a same-Run reacquire guard bypass or a local
  receipt-erasing reacquire breaks the negative checks after Stop/ACK; differing launch or receipt
  does not create another occupancy. Demonstrate old CLI entry points cannot mint a launch.
  Rewrite the SQL-bound `0034d` stop/pause case to two Runs with one launch each and update
  affected 0039 prospective tests without changing historical migration/collision fixtures.
- `bun run .harness/check.ts --group control --json` and `--group daemon --json` exit `0` on the
  exact head; assert authoritative claim and journal state, not only error output. If the protocol
  spec is present, update its as-shipped rows; otherwise `0046` records this stage as shipped.
  Stop on missing authority, a required new wire version, an invalid premise, or 24h active;
  report external wait separately.
