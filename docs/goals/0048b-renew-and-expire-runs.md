# Goal 0048b — Renew Supervised Runs and Reap Expired Runs

Status: provisional — revalidate before activation
Cycle Budget: 8-16h (justified: renewal and the grace reaper must land with their race proof; max 24h full cycle)

**Prerequisite:** [0048a](0048a-settle-interactive-and-switch-runs.md) accepted.
**Core Design:** [D3](../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Renew/Expire transitions.

## Purpose and scope

The live run's supervisor renews its lease via the fenced `record_progress` route, independently
of heartbeat and GDD polling. GDD stage execution does not block heartbeat. Use the Oban reaper
to End non-ended runs strictly after `lease_expires_at + 8 minutes`, using the same locked
settlement boundary; do not revive expired leases or reopen ended Runs. New terminals retain the
existing grace boundary, and exact replay and instance-token recovery remain valid. Expire holds
the Request for a human; it is neither Stop nor permission for automatic re-admission. No wire
version bump. Reaping without renewal would terminate long-running stages that are still useful;
renewal alone would not settle dead machines. Prove both at the same clock/lock boundary.

## Done when

- A supervised GDD stage runs longer than one lease using a controlled clock or shortened test
  TTL, renews and settles with its own fence, while heartbeat continues. Heartbeat alone extends
  nothing. At lease expiry Renew fails; within terminal grace an authorized terminal still wins;
  beyond grace the reaper wins once and leaves writer occupancy untouched. Race Renew/Expire and
  terminal/Expire through Control and assert durable results, no automatic requeue, and exact
  terminal replay where a terminal committed.
- Must-fail (P-C2 plus long GDD stage): disable actual lease extension, starve the supervisor by
  blocking a stage, or omit the reaper; the corresponding liveness assertions fail. An elapsed
  lease must not masquerade as Stop, a valid renewal, or an available worktree.
- `bun run .harness/check.ts --group control --json`, `--group daemon --json` and
  `--group contracts --json` exit `0` on the exact head. Stop on an unproved boundary, missing
  owner input, or 24h active; report external wait separately.
