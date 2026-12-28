# Goal 0047c — One Launch Per Run on the Existing Wire

Status: completed in [#487](https://github.com/wxxb789/symmetry/pull/487)
Cycle Budget: 4-8h (max 24h full cycle)

**Prerequisite:** [0047b](0047b-explicit-worktree-binding.md) and [0039](0039-immutable-run-stops.md) accepted; D0 permits this `0047` slice before `0046` lands.
**Core Design:** [D1 stage 1](../../adr/0005-control-daemon-execution-lifecycle.md).

**Refinement (2026-12-26):** Confirmed one-day stage-1 scope; no split into lettered goals. The
Control stop-fact guard, daemon local lock/journal refusal and legacy CLI/IPC removal enforce one
invariant on the existing wire; D1 stage 2 (`0049b` + `0040`) still owns retiring
`claim-worktree`, `launch_id` and `receipt_id`. Done-when is mechanically checked by the named
tests below and the exact-head harness gates.

## Purpose and scope

Make a stopped Run ineligible to acquire again, even with a different legacy launch or receipt.
Remove the daemon's receipt-erasing same-Run reacquisition and the operator CLI `launch`, `claim`,
and `release`, including their IPC paths. Keep `recover`, current wire fields, historical replay, and
the 0039 stop facts. A Control-only guard would still leave a second launch minter and a daemon
journal-erasure path; the removals are part of the same observable invariant. D1 stage 2 owns the
old claim route and field retirement.

## Done when

- `control/test/one_launch_per_run_test.exs` proves with committed `worktree_claims` and `run_stops`
  reads that after an accepted Stop while `stopping` or after a switch completes, the stopped Run's
  `WriterLock.acquire!` with the same or a different `launch_id`/`receipt_id` returns
  `:ownership_lost` and leaves the claim and stop rows unchanged; a new Run acquires the same
  worktree, the stopped Run still fails without mutating the journal after the successor acquires,
  and exact prior stop replays preserve the successor and journal. `workrooms_claims_test.exs`
  covers the same refusal at the `WriterLock` seam, and
  `execution_protocol_conformance_test.exs` proves over public HTTP: bound Admit → release with
  accepted Stop → same-Run `worktree-claims` reacquire returns 409 `worktree_claim_conflict` before
  and after a successor Run, leaves claim/version/stop rows unchanged, and exact prior release
  replay does not clear the successor.
- `daemon/internal/state/harness_test.go` proves with durable `local_worktree_locks` and
  `worktree_releases` reads that same-Run reacquisition is refused with `ErrRunAlreadyStopped`
  before ACK (keeping the stopped lock and receipt), after ACK (lock row deleted, journal retained),
  and after a successor Run acquires and stops; exact or mismatched late ACK cannot alter the
  journal. `cmd/symmetryd/resident_e2e_test.go` exercises resident `workroom admit` with a real
  child, collector, mcp-proxy and diff, then proves the durable stop receipt survives shutdown.
  `cmd/symmetryd/ipc_test.go` and `main_test.go` prove `launch`, `claim` and `release` have no CLI
  or resident dispatch path and usage documents `recover`; supported `workroom admit` and `recover`
  remain callable.
- Carry-forward closures: `control/test/workrooms_driver_stage_intents_test.exs` runs two Runs
  with one launch each instead of three launches of one Run; affected 0039 prospective tests assert
  the new refusal; `control/test/bind_heartbeat_lock_order_test.exs` proves two PostgreSQL
  connections (Bind holding task → room → worktree → instance, heartbeat holding instance
  `FOR KEY SHARE` while waiting on worktree `FOR UPDATE`) serialize without deadlock when a blocker
  releases the contested worktree lock. Historical migration/collision fixtures stay unchanged.
- Must-fail (P-A, P-G, P-L, G-B2/G-B3): restoring the Control `RunStops.stopped?/1` acquire guard
  bypass (the `launch_id`-scoped check) fails the stopped/stopping/switch reacquire assertions with
  the claim mutated; restoring daemon receipt deletion or accepting a stopped lock fails
  `harness_test.go` reacquire assertions with lock/journal state changed; reintroducing a CLI
  dispatch path for `launch`/`claim`/`release` fails the no-dispatch test. Run the proofs after the
  last edit and record exact commands and failing test names in the PR.
- `contracts/protocol.md` carries the as-shipped rows with no wire version bump and TypeSpec
  unchanged; `bun run .harness/check.ts --group control --json` and `--group daemon --json` exit
  `0` on the exact head; zero P0–P2 independent review findings and no unresolved threads. Stop on
  missing authority, a required new wire version, an invalid premise, or 24h active; report
  external wait separately.
