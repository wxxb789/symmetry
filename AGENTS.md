# Symmetry contributor contract

Symmetry is an engineering-work control plane. Keep its core small, explicit,
and recoverable. PostgreSQL owns durable control state; Elixir owns transition
policy; Go owns machine-local execution; the frontend owns presentation.

## Read only what the change needs

- Start with [design decisions](docs/design/README.md), [quality gates](docs/design/quality.md),
  and the selected file in [docs/goals](docs/goals/README.md). These describe the approved
  target, not features already implemented. The v2 wire contracts (`contracts/spec/*.tsp`
  compiling to OpenAPI 3.1 + JSON Schema Draft 2020-12 in Goal `0024`, replacing hand-authored
  `contracts/v2/` Draft 7) are the only binding protocol.
- Pre-1.0 there is no compatibility of any kind ([ADR-0006](docs/adr/0006-pre-1-0-no-compatibility.md)):
  no legacy paths, data or schema migrations, or wire/API shims. Change the schema baseline and
  re-create the database; change all tiers together and delete the old shape.
- Read the applicable directory AGENTS.md. Skills in `.agents/skills/` apply
  by task: `symmetry-durable-transition`, `symmetry-harness-adapter`,
  `symmetry-frontend-contract`, `symmetry-simplification-review`,
  `symmetry-acceptance-workflow`.
- Historical goals under `docs/goals/archive/` are evidence, not competing
  instructions. Do not load all historical plans into every task.

## Non-negotiable boundaries

- A model may propose work or summarize evidence; it cannot grant itself
  authority, change an acceptance contract, or declare unverified completion.
- Do not change a fixed design decision silently. If code or upstream evidence
  disproves feasibility, document the exact conflict and smallest proposed
  amendment. Continue unaffected authorized work. Routine implementation
  choices within the design do not need another approval.
- Preserve fences, idempotency, transaction boundaries, credential locality,
  and existing provider-owned fields. A notification is never business truth.
- Run success, accepted work, and achieved goal are distinct. Evidence binds
  the exact subject revision; old evidence cannot validate new code.
- Do not reduce tests, types, validation, permissions, or acceptance conditions
  to make an implementation pass. Necessary contract changes require explicit
  rationale and review independent of the implementing model.
- Reuse an existing library or local pattern when it reduces total owned
  complexity. Do not add wrapper-only layers, speculative extension systems,
  duplicate caches, or a second scheduler/state authority.

## Parallel agents

Leverage available subagents and multi-agent execution whenever independent,
bounded workstreams can shorten delivery and improve quality. Parallelize
investigation, implementation, and independent review rather than serializing
work for convenience. Give concurrent writers disjoint files or isolated
workspaces and one owner for shared interfaces. Keep one integration owner for
combined checks, conflicts, and completion. Use independent read-only review
at security, authority, and recovery milestones. Parallelism never weakens
acceptance or evidence requirements.

## Ephemeral worktrees and scratch files

- Put temporary linked worktrees under `<repo-parent>/.wt/symmetry/<slug>` (or use the harness's native worktree tool); never create `wt-*`, `scratch-*`, or `tmp-*` directories at `<repo-parent>` or a drive root.
- Put temporary clones, gate/repro logs, and scratch scripts in OS `$TEMP` (`mktemp -d` / `t.TempDir()`) rather than sibling or drive-root folders.
- Remove ephemeral worktrees and scratch directories when a task or PR finishes (`git worktree remove` + `git worktree prune`).

## Working and verifying

Use bounded changes with a complete behavior contract. Read relevant code and
tests before editing. Preserve unrelated changes. Model choice does not change
acceptance standards. Follow [quality policy](docs/design/quality.md) for risk
routing, actual commands, evidence, and escalation; missing checks remain
missing, never assumed passed. Do not require every expensive suite for a
documentation-only or unrelated local change.

Before completion, perform a scoped simplification review: remove an abstraction
only when required behavior and clarity survive; repeat affected checks.
Report what changed, the exact checks executed, their outcomes, and unresolved
limitations. A green test suite is necessary evidence, not proof of all quality.

- The repository gate is `bun run .harness/check.ts` (optionally `--group <name>`);
  CI runs the same groups. See `.harness/README.md` for groups and platform limits.

- Done items move out of [docs/TODO.md](docs/TODO.md) into
  [docs/archive/CLOSED-TODO.md](docs/archive/CLOSED-TODO.md) (distinct from
  `docs/goals/archive/`): TODO holds only undone or in-progress work, and entries in
  `docs/archive/CLOSED-TODO.md` older than six months may be deleted.
