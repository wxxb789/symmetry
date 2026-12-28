# Goal 0048b — Renew Supervised Runs and Reap Expired Runs

Status: completed in [#490](https://github.com/wxxb789/symmetry/pull/490)
Cycle Budget: 8-12h (justified: Renew and the grace reaper must land with their race proof at the same lease/settlement boundary; max 24h full cycle)

**Prerequisite:** [0048a](0048a-settle-interactive-and-switch-runs.md) accepted.
**Core Design:** [D3](../../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Renew/Expire transitions.

**Refinement (2026-12-26):** Confirmed one-day scope; no split into lettered goals.
`0048a` and D3/D9 plus e5080 fix supervisor Renew, the no-requeue request end state
(`held_for_human`) and the absence of fabricated stop evidence. The existing wire states
(`succeeded`/`failed`/`stopped`) carry Expire without a wire version bump or new error. The
remaining choices stay inside D3: the existing inclusive lease boundary (`now <= expires_at`
is live) governs Renew at the exact boundary (`now + 600s`); strictly after expiry Renew
returns `lease_expired` and never revives; the reaper settles strictly after
`lease_expires_at + 480s` through the same locked terminal boundary with deterministic
terminal `expire-<run_id>`, Run `failed`, Request `held_for_human`, no Stop/`run_stops` row,
occupancy untouched, and no automatic requeue. `0048c` owns authorized Forfeit/shortened
validity; D1 stage 2 (`0049b` + `0040`) owns reservation order, frame slimming and stop
proofs; `0044` owns historical stop-history storage. Done-when is checked by the named
tests and exact-head harness gates below.

## Purpose and scope

The live Run's supervisor renews its lease via the routed, fenced
`POST /api/v2/runs/{run_id}/progress` (`recordProgress`, transition `renew-run`) independently
of heartbeat and GDD polling. GDD stage execution does not block heartbeat. Use the Oban
reaper to End non-ended Runs strictly after `lease_expires_at + 8 minutes`, using the same
locked settlement boundary; do not revive expired leases or reopen ended Runs. New terminals
retain the existing grace boundary, and exact replay and instance-token recovery remain valid.
Expire holds the Request for a human; it is neither Stop nor permission for automatic
re-admission. No wire version bump. Reaping without renewal would terminate long-running
stages that are still useful; renewal alone would not settle dead machines. Prove both at
the same clock/lock boundary.

## Done when

- Control (`control/test/expire_runs_0048b_test.exs`) proves with committed tables that a
  routed Renew of a live non-ended Run extends `lease_expires_at` to `Clock.now() + 600s` at
  the exact expiry boundary, keeps `advisory_progress_seq` monotonic via `GREATEST`, and
  rejects strictly after expiry with `lease_expired` without extending the lease or progress;
  a heartbeat alone leaves lease expiry unchanged. A terminal accepted at exact
  `lease_expires_at + 480s` wins, exact replay still succeeds after grace, the reaper skips
  it, and a terminal beyond grace is refused as `terminal_grace_expired` until expiry
  settlement then reports `terminal_already_settled`. The reaper
  (`Runs.expire_overdue_runs/0`, `Runs.expire_run/1`, `ExpiryWorker.perform/1`) ends a
  non-ended writer Run exactly once strictly after `lease_expires_at + 480s` at
  `expire-<run_id>` with canonical digest, Run `failed`, Request `held_for_human` (not
  admissible again), no `run_stops` row, writer claim still owned, and lease expiry
  unchanged; existing ended Runs are skipped. `control/test/expire_runs_0048b_concurrency_test.exs`
  races Renew/expiry and terminal/expiry on real PostgreSQL connections with per-process
  `Clock` and asserts one consistent durable winner. `execution_protocol_conformance_test.exs`
  walks the public HTTP `recordProgress` route, receipt shape, `renew-run`/`expire-run`
  transition rows, exact-boundary renewal, expiry rejection and terminal rejection;
  `run_fence_conformance_test.exs` tracks the 600s extension while the frozen `0038` Quint
  model remains the authority for the lease/terminal boundary (extension is outside its
  model, recorded as a limitation).
- Daemon (`daemon/cmd/symmetryd/lease_renewal_test.go`) starts a real supervised GDD stage
  child blocked for ~4s through `runSyncLoop` against a fake Control with a 2s lease TTL and
  proves Renew (`POST /api/v2/runs/{run_id}/progress`, exact claim/generation/epoch/seed
  sequence) and heartbeats both continue while the stage is blocked, the stage then settles
  with its own fence and stops renewing; transient Renew failures retry and definitive
  lease/terminal errors stop. `daemon/cmd/symmetryd/workroom_helper_process_test.go` supplies
  the sleeping child mode. Existing lease-fixture tests keep 1h expiry so they issue no
  extra Renew request.
- Must-fail (P-C2 plus long GDD stage): disabling actual lease extension in Control's Renew
  transaction fails `expire_runs_0048b_test.exs` (renewed-expiry assertion),
  `execution_fence_test.exs` and `execution_protocol_conformance_test.exs`; omitting the
  reaper worker/expiry settlement fails `expire_runs_0048b_test.exs` (grace/expiry state and
  worker assertions); removing supervisor Renew or moving automation back onto the heartbeat
  goroutine fails `TestLeaseRenewalAndHeartbeatContinueDuringBlockedGddStage` (missing
  concurrent Renew or blocked heartbeats). The Control heartbeat test asserts lease expiry
  unchanged, rejecting Renew on heartbeat; an expired lease never masquerades as Stop,
  renewal or a free worktree because the expiry case asserts `run_stops` absence and
  retained writer claim.
  Run each proof on the final tree and record the exact failing test names and assertions in
  the PR.
- No new wire error or protocol version is added; `contracts/protocol.md` and generated
  transitions carry the as-shipped `renew-run`/`expire-run` rows.
  `bun run .harness/check.ts --group control --json`, `--group daemon --json` and
  `--group contracts --json` exit `0` on the exact head; zero P0–P2 independent review
  findings and no unresolved threads. Stop on an unproved boundary, missing owner input,
  required wire change, invalid premise, or 24h active; report external wait separately.
