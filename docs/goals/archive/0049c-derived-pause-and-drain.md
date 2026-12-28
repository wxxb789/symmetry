# Goal 0049c — Derive Pause, Occupancy and Drain from Durable Facts

Status: completed in [#494](https://github.com/wxxb789/symmetry/pull/494)
Cycle Budget: 8-16h (max 24h full cycle; one PR, no lettered split)

**Refinement (2026-12-27):** Prerequisites `0049b` + `0040` and `0044` are on main. The owner
confirms a fresh install with no running older deployment; no deployment, tag, or release is
authorized. Keep `protocol_version` `2.2.0`; the heartbeat acknowledgement gains only an additive
optional reconcile list, which does not bump the version. The refinement adds one `legacy_retired`
fact table for pre-cutover evidence-less history and one Control reconcile-request table; it does
not reopen D8 or I4, does not change `StopProof`/`NoLaunchStop`, and needs no decision outside
D0–D9 or e5080. Scope is bounded to derived predicates/views, removing the stored pause columns
and selection, the PG 18 upgrade path, heartbeat reconciliation/journal replay, and restart
stop-proof guardedness. Frozen design text (`contracts/protocol.md` §4/§7,
`docs/runbooks/deployment.md` Step 3) and `docs/goals/README.md` are updated in the same PR.

**Prerequisite:** [0049b + 0040](0049b-writer-occupancy-and-admission.md) and [0044](0044-reconcile-historical-run-stops.md) accepted.
**Core Design:** [D4/D8](../../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Derived Predicates and Reconciliation.

## Purpose and scope

Read `live`, `occupied`, `pause_satisfied`, `resume_allowed` and `drained` from their shared
definitions in Control and SQL views. Derive pause from unstopped writer Runs admitted after the
stage-2 cutover; remove both `pausing_until_stop_of_*` fields and their target selection. Account
for pre-cutover writers without any retained evidence with `legacy_retired`, never as physical
proof or replay evidence. Require reconciled/drained history before using retirement; a real
in-flight writer is not disposable history. Preserve D8's complete evidence set and I4.

Compare heartbeat ownership reports to authoritative occupancy and request journal replay on
divergence. Heartbeat is never a stop fact. A daemon restart can submit Stop only when an OS
proof establishes that its tree is gone; abrupt POSIX death alone is not a proof. Preserve
journal attestation and open switch/relay/intent checks in drain. This cuts the Control projections
and recovery together once the underlying wire and stop facts are stable; no new bump or formal model.

## Done when

1. `control/test/derived_pause_drain_0049c_test.exs` proves over public production paths on
   PostgreSQL 18 with committed rows:
   - Pause before or after a real Stop reaches the same predicate/authority result; with two
     admitted writers of one Task over time, the older accepted Stop never satisfies an unstopped
     successor. `Driver.pause_take_over/3` reports the derived `pausing` value and stores no target;
     `Gdd.resume_gdd/3` allows resume only when `pause_satisfied`, no live writer and no unresolved
     GDD/PR effect intent hold, and refuses with `:unproven_stop` or `:unresolved_intents`.
   - Terminal End and Expire without Stop do not clear the pause barrier or drain occupancy; an
     admitted Forfeit clears derived occupancy through its administrative stop but never satisfies
     WaitStopped, switch I4/release replay, or creates a `run_stops` row. `NoLaunchStop` behaves the
     same for occupancy and switch I4.
   - The five SQL views `protocol_live_runs`, `protocol_occupied_worktrees`,
     `protocol_pause_satisfied_tasks`, `protocol_resume_allowed_tasks`, and
     `protocol_drain_residuals` agree with `SymmetryControl.Predicates`, `Cutover.Inventory`,
     `Driver`/`Gdd` authority and the runbook SQL on fixtures with pre-cutover history,
     post-cutover work, pending Forfeit/NoLaunchStop resolution and open switch/relay/intent
     residuals; an outstanding daemon local ACK keeps the fleet undrained even when Control
     residuals are empty.
   - Heartbeat reconciliation: divergent reported `(claim.state, owner_run_id)` records a durable
     `worktree_reconcile_requests` row and returns a typed `reconcile` entry in the heartbeat ack;
     agreement clears it. Heartbeat never clears a claim, writes stop evidence, releases occupancy
     or counts a terminal Run as Stop. A pending-local-ACK case (Control unoccupied, daemon still
     reports writer) requests reconciliation without clearing local/Control state.
   - Both `tasks.pausing_until_stop_of_run_id` and `tasks.pausing_until_stop_of_launch_id` are
     absent from the schema and `git grep -n -e 'pause_target!' -e pausing_until_stop_of_launch_id -- control/lib`
     exits `1`; no stored marker or target selection drives pause/resume or inventory decisions
     (the inventory's legacy wire key carries only a derived representative blocking run id).
2. `control/test/derived_pause_drain_upgrade_0049c_test.exs` upgrades a fresh PG 18 database from
   before `0049c` through the full migration chain and proves:
   - Pre-cutover (`runs.admission_worktree_id IS NULL`) evidenced history in `run_stops` or
     `run_stops_legacy` is preserved intact, is not written as `legacy_retired`, and satisfies
     derived pause/drain without creating new proof.
   - Pre-cutover no-evidence terminal/expired writer history without live lease, active claim,
     open switch or unresolved intent receives exactly one immutable `legacy_retired` fact, never a
     `run_stops` row; it removes the old pause wedge and is rejected by release/switch replay. A
     live/in-flight pre-cutover writer or post-cutover writer (`admission_worktree_id` set) is never
     retired and keeps blocking pause/occupancy/drain.
   - Post-cutover work, Forfeit/NoLaunchStop evidence, and successor ownership after exact
     historical replay produce the same answers from `Cutover.Inventory`, `Predicates`, the SQL
     views and the runbook Step 3 queries; the removed pause columns are gone from the upgraded
     catalog.
3. `daemon/cmd/symmetryd/heartbeat_reconcile_0049c_test.go` and the existing daemon recovery suites
   prove with real SQLite journals, contract-validating fake Control and OS process-tree proof:
   - A lost Stop ACK followed by restart retains the stopped local lock and journal; the next
     heartbeat's reconcile request replays the exact journaled four-field `StopProof`, Control
     accepts it once, and only the exact ACK clears that lock. The heartbeat report itself clears
     no Control occupancy and writes no stop fact.
   - A restarted daemon with a launch-barrier (`started`/`launching`) lock and no durable OS stop
     proof sends neither `StopProof` nor `NoLaunchStop`; abrupt POSIX death or a divergent report is
     not proof, the local lock and Control occupancy stay retained until a real proof or Forfeit.
   - Pending local ACK/lock journal attestation (`symmetryd cutover attest`/gate) still blocks a
     drained fleet claim even when Control inventory reports `control_drained == true`.
4. Must-fail (run each isolated mutant on the final tree; record exact test names and assertions in
   the PR): P-B deriving pause from an arbitrary stored/older Run target fails the two-writer and
   no-target-store assertions; P-C counting Terminal/Expire or a divergent heartbeat as Stop fails
   the barrier/occupancy retention assertion; P-K letting Forfeit/NoLaunchStop/legacy_retired seed a
   switch or clear WaitStopped fails the I4/release-replay assertion; G-B1/omitting historical
   retirement fails the upgrade pause/resume/drain agreement assertion; G-ORD ignoring a pending
   local ACK or clearing occupancy from the heartbeat report fails the lost-ACK/restart reconcile
   and local-attestation assertions.
5. Judging commands on the exact final head: `bun run .harness/check.ts --group control --json`,
   `--group daemon --json`, and `--group contracts --json` exit `0`. Stop and report if cutover
   evidence cannot distinguish history from live work, an owner input is missing, or active work
   reaches 24h; report external wait separately.
