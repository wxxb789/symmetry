# Goal 0043 (M8) — Retire One-Time Bridge Machinery

Status: completed in [#497](https://github.com/wxxb789/symmetry/pull/497)

**Refinement (2026-12-28, owner decision e5154, Orca item 190):** There is no running older
deployment to migrate (fresh install). The [0035a](0035a-legacy-fleet-control-drain-and-inventory.md)
and [0035b](0035b-legacy-fleet-attestation-cutover-gate-and-rehearsal.md) compatibility bridge,
the handwritten WAL parser, and the upgrade rehearsal are deleted directly. This replaces the
previous prerequisite of evidenced legacy cutover completion. Keep immutable stop evidence
(`run_stops`, `run_stops_legacy`) and its tests; deleting the rehearsal must not remove coverage of
current behavior. This refinement is mechanical and sized for at most one day. No deployment, tag,
or release is authorized by this file.

## Done when

1. The one-time bridge is absent from code and contracts:
   - `git ls-files -- daemon/internal/cutover daemon/cmd/symmetryd/cutover.go daemon/cmd/symmetryd/cutover_test.go control/lib/symmetry_control/cutover.ex control/lib/symmetry_control/cutover control/lib/symmetry_control_web/controllers/cutover_controller.ex control/test/cutover_admission_blocks_test.exs control/test/cutover_concurrency_test.exs control/test/cutover_drain_test.exs control/test/cutover_http_test.exs control/test/cutover_inventory_residuals_test.exs control/test/cutover_inventory_test.exs control/test/cutover_runbook_sql_test.exs contracts/spec/http/cutover.tsp contracts/spec/models/http-cutover.tsp 'contracts/fixtures/schema/cutover-*' 'e2e/cutover-rehearsal*' .harness/tests/rehearsal-acceptance.test.ts` prints no path.
   - `daemon/internal/cutover/wal.go` (handwritten WAL grammar) is gone; no read-only WAL
     inspection parser remains in the daemon.
   - `symmetryd cutover` falls through to the existing unknown-subcommand error; `/api/v2/cutover/*`
     is absent from the router and protocol manifest; no `cutover_drain_*` error code remains in
     `contracts/generated/errors.json` or daemon contract constants; `SymmetryControl.Cutover` and
     `SymmetryControl.Cutover.Inventory` modules and their domain guards are gone.
   - Fresh PostgreSQL 18 migrations leave no `cutover_drain_state` table and no
     `worktrees.registration_version` column; the five `0049c` shared SQL views
     (`protocol_live_runs`, `protocol_occupied_worktrees`, `protocol_pause_satisfied_tasks`,
     `protocol_resume_allowed_tasks`, `protocol_drain_residuals`) remain.
   - `docs/runbooks/deployment.md`, `kubernetes.md`, and `symmetryd-onboarding.md` carry no
     legacy-fleet cutover bridge procedure or warning; `contracts/protocol.md` records the bridge
     retirement and removes the `drain`, `fetch-cutover-inventory`, and rehearsal references.
2. Retained stop-evidence and current behavior stay covered:
   - `run_stops`, `run_stops_legacy`, `run_no_launch_stops`, `run_admin_stops`, and
     `run_legacy_retirements` and their resolution predicates remain;
     `control/test/wire_cutover_0049b_test.exs`, `control/test/run_stops_backfill_test.exs`, and
     `control/test/derived_pause_drain_upgrade_0049c_test.exs` pass with historical rows
     byte-identical and exact replay preserving successor ownership.
   - `control/test/derived_pause_drain_0049c_test.exs` keeps covering the five shared SQL views and
     `SymmetryControl.Predicates` after removing `Cutover.Inventory` assertions; daemon
     release/replay and recovery tests still cover retained local locks and pending release/outbox
     rows after restart.
3. Must-fail (isolated mutants on the final tree; exact failures recorded in the PR):
   - Reintroducing a removed bridge surface (for example a `/api/v2/cutover/drain` router entry
     without the manifest/spec, or a `cutover` daemon subcommand) fails
     `control/test/protocol_test.exs` or the mechanical absence check.
   - Removing `run_stops_legacy` from `protocol_run_resolutions` or dropping historical
     `run_stops`/`run_stops_legacy` evidence fails
     `derived_pause_drain_upgrade_0049c_test.exs` / `wire_cutover_0049b_test.exs`.
4. Judging commands on the exact final head: `bun run .harness/check.ts --group control --json`,
   `--group daemon --json`, `--group contracts --json`, and `--group hygiene --json` exit `0`;
   remote CI is green on the exact head. Stop and report if removal would delete coverage of a
   shipped behavior beyond the retired bridge or requires a decision outside this file.
