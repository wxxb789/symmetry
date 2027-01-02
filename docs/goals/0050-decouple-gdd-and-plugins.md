# Goal 0050 — Decouple the Core from GDD and Automation

Status: proposed (not started)
Cycle Budget: delivered as the slices below, each at most 24h and one PR, all tiers together

**Prerequisite:** [ADR-0007](../adr/0007-teamwork-core-and-automation-plugins.md) accepted (2027-01-02).
**Core Design:** ADR-0007 D1–D6.

## Purpose and scope

Make the teamwork core independent of GDD and automation. Reduce GDD in the core to the
autonomy grant, move external PR review into the first in-repository plugin, and delete the
fixed stage pipeline.

Slices, in order:

1. **0050a — the daemon core owns its own work.**
   - Move the serve-time outbox replay out of the GDD tick into the core sync loop.
   - Move the helpers that GDD files host and core code uses.
   - Stop every instance polling the GDD routes.
   - No behaviour change for interactive work.
2. **0050b — delete Mode 2.** Delete:
   - the stage pipeline and `gdd_stage_intents`, which also removes every Control core read of
     GDD state (`runs.ex`, `execution/run_end.ex`, `predicates.ex` and its SQL views,
     `workrooms/query.ex`, `portal/workspace.ex`, `webhooks.ex`);
   - the stage executors and `SYMMETRY_GDD_*_CMD`;
   - `Checkpoint`, `freeze-subject` and GDD publication custody;
   - the GDD projection fields in the contracts and the frontend.
3. **0050c — the autonomy grant.**
   - The driver-only Start grant (skill reference, digest, instruction, hop budget).
   - Seeded turns for the generation's agents.
   - Take Over and the refusal of human actions while the grant holds.
4. **0050d — plugin seams and `plugins/pr-review`.**
   - Define the ADR-0007 D4 seams.
   - Move Mode 3 behind them, off by default, with its automation trust domain.

Out of scope:

- a portal surface for Start beyond the API;
- automatic publication or any Symmetry-custodied GDD publication;
- new formal models.

## Done when

1. With every plugin disabled:
   - a test in each tier proves the core runs: Control boots, a Workroom turn runs end to end
     through the daemon, the outbox replays at serve time, and no GDD or PR-review route is
     called or registered;
   - a dependency check fails if core code imports `plugins/`.
2. A deletion grep for the stage names, `gdd_stage_intents`, `SYMMETRY_GDD_*_CMD`,
   `freeze-subject` and `Checkpoint` exits `1`. The schema baseline has no stage, policy or
   publication columns. No source file exceeds 1,000 lines.
3. Grant tests on PostgreSQL 18 with committed rows prove:
   - the driver-only refusal order, and exact replay;
   - the seed of every generation turn carries the skill reference and the instruction;
   - stale-generation replies create nothing;
   - human posts, Take Driver, Switch, Relay and Bind are refused while the grant holds;
   - Take Over stops every Run of the generation.
4. `plugins/pr-review`, when enabled, passes its kept webhook, admission, poster and takeover
   suites through the seams only.
5. The credential rule that keeps custody variables away from agent children is still tested in
   the core.
6. `contracts/protocol.md` lists the changed operations, and the protocol version is bumped.
7. On the exact final head of each slice, `bun run .harness/check.ts` groups control, daemon,
   contracts, frontend and hygiene exit `0`, and the daemon race tests pass in a Linux container.
   The formal group still passes.

Stop and report if an owner input is missing, if a fixed decision outside ADR-0007 must change,
or if a slice reaches 24h.
