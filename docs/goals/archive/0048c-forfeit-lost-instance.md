# Goal 0048c — Forfeit Occupancy on a Revoked or Lost Instance

Status: completed in [#491](https://github.com/wxxb789/symmetry/pull/491)
Cycle Budget: 8-12h (justified: revocation/loss settlement, optional claim cleanup and the
Expire/End races must agree on one locked boundary; max 24h full cycle)

**Prerequisite:** [0048b](0048b-renew-and-expire-runs.md) accepted.
**Core Design:** [D3/D4](../../adr/0005-control-daemon-execution-lifecycle.md) and
`contracts/protocol.md` `forfeit-instance`/`settle-execution-request` transitions.

**Refinement (2026-12-27):** Confirmed one-day scope; no split into lettered goals.
`0048a` terminal/request settlement, `0048b` supervisor Renew and the Oban grace reaper, and
`0044` immutable `run_stops`/`run_stops_legacy` are on main. No wire operation or protocol
version is added: `forfeit-instance` becomes a shipped `control` transition
(`instance_id,revoke_epoch`, replay `ledger-receipt`) called by authorized
`Accounts.revoke_instance/2` and `Forfeit.forfeit_instance/3` (`declared_lost: true` is the
explicit active-instance loss declaration). Inside D3/D4, revocation advances
`instances.revoke_epoch` once and settles through one idempotent
`(instance_id, revoke_epoch)` ledger; unfinished Runs end as `forfeited` with canonical
`forfeit-<run_id>`, active Requests become `held_for_human`, pending approvals expire, and
unstopped writers receive one immutable `run_admin_stops` fact. Matching claim fields clear
only for that instance's run/switch; real stops (`run_stops`, `run_stops_legacy`) and
committed terminals are never overwritten, and Forfeit never fabricates `run_stops` or
`WaitStopped` and cannot seed a switch. The lock order stays Task → Room → Worktree →
Instance → Run → Request → Lease → Claim (no cycle with the canonical Task → Worktree →
Instance order). Revocation records the pending ledger intent and its Oban `ForfeitWorker`
recovery job in the same transaction as `revoke_epoch`; settlement locks that ledger row,
is idempotent, and re-enrollment completes a pending settlement before rotating tokens
while refusing under the instance lock if a pending revocation appears concurrently.
Expiry retains occupancy; `0049b` + `0040` still own NoLaunchStop, the
slim D1 stage-2 fence/reservation order, and switch proofs; `0049c` owns derived pause/drain
and `legacy_retired`. The early pre-`failUnstarted` writer-claim strand on an active instance
is not covered by Forfeit (only revoked/lost instances clear it) or Expire (intentionally
retained), so it stays with `0049b` NoLaunchStop instead of fabricating a stop fact here.
Per D4, a stored `tasks.pausing_until_stop_of_run_id/launch_id` pause target remains
fail-closed after Forfeit: Forfeit is not physical stop evidence and never writes
`run_stops`, so satisfied pause targets stay with `0049c` derived pause/drain instead of
being cleared or satisfied here.

Carry-forward loose ends from the 0048a/0048b reviews land in a separate commit in this PR:
the near-deadline lease retry delay is capped by the normal remaining/3 renewal interval;
lease-renewal exit logs and surfaces fatal/deadline errors through the handle's `Stop` and
failure channel; concurrent worktree release (automation `releaseWriter` vs heartbeat
`replayWorktreeReleases`) is proven idempotent; and a prelaunch abort delivered during the
untrusted child's `WaitSeedConsumed` handshake settles as `stopped` instead of `failed`.

## Purpose and scope

Authorized operator loss/revoke can settle an instance's remaining Runs and relinquish its
unstopped writers' occupancy without fabricating physical evidence. Use existing authorized
instance custody and revocation fences, with idempotency bound to the instance and revoke epoch.
Write an immutable administrative stop for each affected writer and End as forfeited if not already
ended; preserve existing terminal receipts and real stops. Timeout, normal lease expiry or heartbeat
divergence are not authority to forfeit. No switch seeding based on a forfeiture or new role model.
This independent operator path does not require the wire cutover or derived pause projection.

## Done when

- Control authority and readback are proven by `control/test/forfeit_instance_0048c_test.exs`
  with committed tables:
  - Authorized `Accounts.revoke_instance/2` and
    `Forfeit.forfeit_instance/3` with `declared_lost: true` advance `revoke_epoch` once,
    persist the ledger authority/counters/declared flag, and read back revoked state, forfeits,
    administrative stops, live-run residuals and occupied worktrees. Unended Runs end as
    `forfeited` with canonical `forfeit-<run_id>` body/digest and cleared active turn; active
    Requests become `held_for_human` and are refused re-admission; pending approvals expire;
    the Task binding is unchanged; old instance, recall and run credentials reject authority
    and cannot progress, End, admit, reacquire, release or record switch stop; other instances
    and successor occupancy stay unchanged.
  - One immutable `run_admin_stops` row is written per unstopped writer (none for read-only or
    already genuinely stopped Runs); matching claim fields clear only for that instance's
    run/switch, including an `active_switch_id` left after an accepted real stop proof.
    Existing `run_stops`, `run_stops_legacy`, real Stop Proofs and committed terminals are
    preserved byte-for-byte; no `run_stops` row is fabricated and no forfeiture satisfies
    WaitStopped (switch completion, stop proof/release replay and reacquisition reject it).
  - Active instances without a loss declaration return `:instance_not_revoked`; unauthorized
    or unknown callers return `:not_found`; stale or unauthorized ledger replay returns
    `:stale_revoke_epoch`/`:not_found`; exact replay returns the one ledger fact without
    mutation. A committed pending ledger intent is settled by `ForfeitWorker` after a crash
    before immediate settlement, and re-enrollment completes a pending settlement before
    touching the instance while refusing a concurrent pending revocation under the instance
    lock. A stored `tasks.pausing_until_stop_of_run_id/launch_id` pause
    target remains blocked after Forfeit with no `run_stops` row; satisfying it is the
    `0049c` derived pause/drain residual, not fabricated evidence here.
- `control/test/forfeit_instance_0048c_concurrency_test.exs` races on real PostgreSQL
  connections: Expire/Forfeit and End/Forfeit each serialize to one consistent terminal
  (preserving an already committed Expire/End terminal or settling Forfeit once), one
  administrative stop, one claim outcome and one Request terminal state; concurrent identical
  revoke/forfeit commands produce one ledger row and one administrative stop.
- Carry-forward tests pass: `daemon/cmd/symmetryd/lease_renewal_test.go` proves the retry wait
  is capped by the remaining/3 interval near the deadline and that fatal/deadline exits log and
  surface through `Stop`/`Failures`; `worktree_release_concurrency_test.go` proves concurrent
  `releaseWriter` and `replayWorktreeReleases` deliver identical release bodies and acknowledge
  one receipt/lock idempotently; `workroom_terminal_test.go` proves an abort to an untrusted
  child during `WaitSeedConsumed` settles `end-<hash>` as `stopped` with no publish and an
  empty outbox, and that lease renewal stops at the terminal boundary so a post-End Renew
  rejection cannot turn an accepted turn into an error. The early pre-`failUnstarted`
  active-instance strand stays out of scope with
  `0049b`; Forfeit's test covers clearing a stranded unstopped claim only after revoke/loss.
- Must-fail (P-C2/P-K residual-occupancy class, extended to instance loss; run each mutation
  on the final tree and record exact failing test names/assertions in the PR):
  - Skip claim release and administrative stop in `Forfeit.maybe_admin_stop/3` (expiry-like
    fallback): `forfeit_instance_0048c_test.exs` fails the stuck-occupancy assertion
    (`readback["occupied_worktrees"] == []`) and administrative-stop assertions.
  - Insert a fake `WaitStopped` `run_stops` row for forfeited writers: the same suite fails
    `refute RunStops.stopped?(run.run_id)` and `refute Repo.exists?(run_stops)` in the
    switch/fence/readback cases, rejecting the forged proof.
  - Bypass the active-instance guard: the active-instance test fails
    `assert {:error, :instance_not_revoked}` with an accepted forfeit; bypass ownership in
    `revoke_instance_state`/`forfeit_epoch` plus `verify_instance!`: the unauthorized caller
    assertion `assert {:error, :not_found}` fails with an accepted forfeit.
  - Remove the terminal guard in `settle_run`/`forfeit_terminal`: the Expire race test fails
    `assert after_forfeit == expired` because a committed `expire-<run_id>` terminal is
    overwritten by `forfeit-<run_id>`.
- `contracts/protocol.md` carries the shipped `forfeit-instance` control row and generated
  `contracts/generated/protocol-transitions.json`; `bun run .harness/check.ts --group control --json`,
  `--group daemon --json` and `--group contracts --json` exit `0` on the exact head; zero
  P0–P2 independent review findings and no unresolved threads. Stop on an unproved boundary,
  missing owner input, required wire change, invalid premise, or 24h active; report external
  wait separately.
