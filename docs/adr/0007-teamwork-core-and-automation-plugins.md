# Teamwork is the core; GDD is a thin grant; automation lives in plugins

**Accepted:** 2027-01-02, owner decision. Delivery starts with
[Goal 0050](../goals/0050-decouple-gdd-and-plugins.md).

## Context

Symmetry exists so that a team manages all of its AI coding agents in one place, shares
sessions, keeps information transparent and spends less effort telling each other what happened.
The base goal is to turn vibe coding from one person's work into many people's work. The higher
goal is to automate as much as possible.

GDD is one optional way to automate, not the product's focus. On `main` it is a fixed pipeline
that has grown into the core:

- Control fixes the stage order Implement → Simplify → Cross-Agent Review → Gates → PR
  (`control/lib/symmetry_control/gdd/advance.ex:18`) and a proof rule per stage
  (`gdd/receipt_validation.ex:47-65`).
- Core paths read GDD state: receipt settlement (`runs.ex`), Run end (`execution/run_end.ex`),
  resume and refusal predicates (`predicates.ex`), the fence (`execution/fence.ex`),
  `tasks.gdd_base_branch`, and the required `gdd_stage` field of the Workroom projection.
- In the daemon, the only serve-time outbox replay runs inside the GDD tick
  (`cmd/symmetryd/gdd_automation.go:249-256`). Every enrolled instance also polls the GDD
  pending routes on each heartbeat, whether or not the team uses GDD.
- Mode 3 external PR review (about 4,100 lines of Elixir plus the daemon poster) shares the GDD
  names, the daemon client and the outbox hook.
- No product path starts GDD; the portal has no caller of `resume_gdd`.

## Decision

| # | Decision |
| --- | --- |
| D1 | **Teamwork is the core.** Core work is whatever lets several people drive, share and hand off agent work: Workrooms, sessions, archive and recall, harness sync, writer locks, agent and human handoff, and a deployment a new team can start using. Core code must not depend on any automation feature. |
| D2 | **GDD in the core is only an autonomy grant.** The driver starts GDD with a reference to an approved team skill and one instruction. Control records the grant (skill id and content digest, instruction event, hop budget) and advances `mode_generation`. While the grant holds, the generation's agents take turns through the ordinary seeded Workroom path, under the `mode_generation` fence and the hop budget. Take Over ends the grant by advancing the generation and stopping its Runs. Nothing else about GDD lives in the core. |
| D3 | **The skill owns the workflow.** Stages, order, prompts, review routing, repair loops, checks, commits, pushes and the PR are the skill's business. An agent does them with its own tools, under the same credential rules as any interactive turn. When a step needs a person, the agent asks through the existing tool-approval bridge. Symmetry does not custody GDD publication, freeze GDD subjects, or store per-stage proofs. |
| D4 | **Automation is a plugin.** A plugin is either external (skills, MCP servers, or a service that calls the public API) or in-repository under `plugins/<name>` and off by default. An in-repository plugin reaches the core only through a small set of named seams (background work, an outbox settle hook, one authenticated Control request method, registered routes, and a plugin-owned store). Core code never imports a plugin. Each plugin has a test that the core runs with it absent. |
| D5 | **Mode 2 is deleted. Mode 3 becomes the first in-repository plugin.** The fixed stage pipeline has no plugin future because skills replace it. External PR review has no skill equivalent, so it moves behind the D4 seams, off by default, with its automation trust domain. |
| D6 | **Correctness verification is a tool, not the roadmap.** The formal workflow, the Run Fence trace replay in `--group control` and the release formal gate stay. No new goal exists only to add formal models. A model or trace grows when it reproduces or guards a real defect. The provisional `0042` replacement model is deferred. |

**Amends:**

- [Design decisions](../design/README.md): the executive vision, pillar 4 and the GDD
  verification sentence.
- [Daemon harness and automation](../design/daemon-harness-and-automation.md): §3 Modes 2 and 3.
- [Collaboration and context](../design/collaboration-and-context.md): the GDD stage wording.
- [Quality policy](../design/quality.md): the role of the formal group.
- [ADR-0002](0002-resident-daemon-local-ipc.md): the `gdd` resident subcommand leaves the core.

Fences, idempotency, transaction boundaries, credential locality and readback recovery for core
transitions are unchanged ([ADR-0005](0005-control-daemon-execution-lifecycle.md)). Pre-1.0,
the schema baseline changes in place ([ADR-0006](0006-pre-1-0-no-compatibility.md)).

## Consequences

- **Deleted:** the stage order and per-stage proofs, `gdd_stage_intents`, the policy digest,
  `freeze-subject`, the stage executors and `SYMMETRY_GDD_*_CMD`, `Checkpoint`, GDD
  publication custody, the GDD projection fields and the `symmetryd gdd` stage commands. This is
  several thousand lines across Control, the daemon, contracts and the frontend.
- **Moved to the core:** the serve-time outbox replay and the helpers that GDD files host today.
  The rule that keeps `SYMMETRY_GDD_*_TOKEN` and other custody variables away from agent children
  stays in the core as a general credential rule.
- **Moved to `plugins/pr-review`:** Mode 3 Control modules, webhooks for PR review, the daemon
  poster, its contracts and the automation instance kind it needs.
- **Weaker guarantees by choice.** A GDD pull request carries no Symmetry-verified subject,
  check or readback. It is a proposal like any agent's work. Acceptance stays with human review
  and CI.
- **Agents act with the driver's reach.** A GDD agent runs as the daemon's OS user, like any
  interactive turn, and can use whatever VCS credentials that user has. The grant is a scope
  of autonomy, not a security boundary. Symmetry says so when GDD starts.
- **Revisit** D3 if a team needs Symmetry-custodied publication; that would return as a plugin.
