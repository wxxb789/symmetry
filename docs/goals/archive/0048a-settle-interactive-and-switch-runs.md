# Goal 0048a — Settle Interactive and Switch-Source Runs

Status: completed in [#488](https://github.com/wxxb789/symmetry/pull/488)
Cycle Budget: 8-12h (justified: Run/Request settlement and switch stop transaction must agree across daemon recovery and Control; max 24h full cycle)

**Prerequisite:** [0046](0046-written-protocol-and-conformance.md) and [0047c](0047c-one-launch-per-run.md) accepted, with the merged Bind conformance case.
**Core Design:** [D3/D9](../../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Run, Request and switch transitions.

**Refinement (2026-12-26):** Confirmed one-day scope; no split into lettered goals.
`0046`, `0047c` and Bind conformance are completed, and D3(i)/D9(a) plus e5080 fix
the request end states (`done`/`held_for_human`), no-requeue rule, one interactive
Run per turn and atomic switch-source stop. The existing wire already carries
terminal replay, grace and instance-token recovery, so no wire change or open
owner decision is required. Expiry and lost-instance settlement stay in
`0048b`/`0048c`; D1 stage 2 (`0049b` + `0040`) still owns retiring
`claim-worktree`, `launch_id`/`receipt_id` and historical replay. Done-when is
checked by the named tests and exact-head harness gates below.

## Purpose and scope

One interactive Run per turn. Report durable End after reply settlement (published, held, or
silent); settle failures and admitted-but-never-started attempts. An authenticated switch-source
Stop settles that Run in the same transaction. Pause/switch/abort cannot move `stopping` back to
`running`. Preserve exact terminal replay, grace and instance-token recovery on the existing wire.
Request end states are `done` and `held_for_human`; preserve an already superseded request and
expire pending approvals. Type Run and Request states with `Ecto.Enum` plus PostgreSQL CHECKs;
do not automatically requeue. Expiry and lost-instance settlement follow in `0048b/c`; neither
worktree reservation nor StopProof changes here. Independent completion is observable through
normal product turns, before needing timed or administrative settlement.

## Done when

- `control/test/settle_runs_0048a_test.exs` proves with committed tables that End settles a
  `claimed/running` Run to `succeeded`, `failed` or `stopped` and settles its Request
  (`succeeded`/`stopped` → `done`; `failed` → `held_for_human`, not admissible again; an already
  `superseded` Request stays `superseded`), clears the active turn and replays the stored
  terminal after lease grace with the instance token. A switch stop atomically writes the source
  Run `stopped` with canonical `switch-stop-<switch_id>` and Request `done` when no source End
  exists (a source `stopped` End that lands before the stop proof preserves that exact terminal
  and the `done` Request through completion and stored replay), expires the pending approval,
  clears the claim and only then admits the target; replay preserves the stored result, and with
  no residual occupancy or intents the cutover inventory reports no residual entry for the ended
  Run, claim or switch and `resume_gdd` advances. End without Stop keeps a writer claim owned.
  Pause leaves a Run `stopping`; Start returns `:run_not_active` and a visible Publish never moves
  it back to `running`.
- Carried protocol/state coverage: `control/test/schema_constraints_test.exs` rejects unknown Run
  and Request states at the PostgreSQL CHECKs; `execution_protocol_conformance_test.exs` proves
  the terminal receipt and `done` Request over public HTTP and keeps stopped-Run reacquire
  refusal; `switch_stop_conformance_test.exs` walks a product-bound Bind → writer Admit → switch
  initiate → completion refusal before stop proof → HTTP stop proof ending the source
  Run/Request → completion queuing the target wake → exact replays;
  `one_launch_per_run_test.exs`, `gdd_takeover_test.exs` and
  `workrooms_invariants_property_test.exs` assert the stopped/stopping behavior and switch stop
  clearing the active turn.
- `daemon/cmd/symmetryd/workroom_terminal_test.go` proves through `executeAdmittedTurn` that
  published, held-draft and silent interactive outcomes journal and send End with the run token and
  exact scrubbed canonical bytes (`succeeded`), an aborted (pause/switch) interactive turn sends
  `stopped`, a failed process sends `failed`, and after a dropped ACK and store reopen
  `replay.Runner` resends the exact stored body with the instance token and removes the outbox row
  only on accepted replay; neither restart nor a second runner sends a second publish, Start or
  End. A pending terminal row that loses to the switch-stop End is acknowledged as resolved instead
  of blocking later outbox rows; `workroom admit` rejects an empty command before admission.
  Existing prelaunch, switch and resident cases
  (`workroom_prelaunch_test.go`, `workroom_test.go`, `workroom_r11_test.go`, `workroom_r12_test.go`,
  `resident_e2e_test.go`) prove failed/unstarted tries send End before release and leave the
  daemon-side outbox/stop journal consistent.
- Must-fail (P-C, P-K, P-M): omitting the interactive End (daemon success path) fails
  `TestInteractiveEndSurvivesDroppedACKAndRestartReplaysExactStoredResult` and
  `TestInteractiveEndStateFollowsOutcomeAndHeldOrSilentSettlement` on the missing terminal call,
  and removing Request settlement in `Runs.settle_terminal/4` fails
  `settle_runs_0048a_test.exs` and the terminal conformance case on the Request still `running`.
  Omitting the switch-stop source End fails `settle_runs_0048a_test.exs` and
  `switch_stop_conformance_test.exs` with the source Run left `stopping` and terminal `nil`
  (the settle case also retains the active turn) before Request/completion assertions.
  Re-enabling Start from `stopping` or restoring `publish_reply`'s `state: "running"` write
  fails the pause/stopping test with the Run state `running` instead of `stopping`. Run each
  proof on the final tree and record the exact failing test names and assertions in the PR.
- End without Stop still does not free occupancy, failed Runs supply no new runnable generation,
  and no new wire error or protocol version is added; `contracts/protocol.md` and generated
  transitions carry the as-shipped rows. `bun run .harness/check.ts --group control --json` and
  `--group daemon --json` exit `0` on the exact head; zero P0–P2 independent review findings and
  no unresolved threads. Stop on missing authority, a required wire change, an invalid premise,
  or 24h active; report external wait separately.
