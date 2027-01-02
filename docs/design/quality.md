# Symmetry v2 Quality Gates

Status: **normative contributor policy**; companion to [README.md](README.md) and root `AGENTS.md`.

Every change states what it changed, which commands ran, and their outcomes. A green suite is
necessary evidence, not proof of all quality. Missing checks stay missing; never assume a check
passed because CI is unavailable locally.

## Risk Routing

| Change surface | Required checks after the last edit |
| --- | --- |
| `control/`, migrations, auth policy | `bun run .harness/check.ts --group control` (dev compile, PostgreSQL 18 baseline, tests, prod compile, auth surface, runtime guards) |
| `daemon/` | `bun run .harness/check.ts --group daemon` |
| `contracts/spec/`, `contracts/generated/`, wire scanners, envelope types | `bun run .harness/check.ts --group contracts` (TypeSpec compile + drift check + raw scan + Draft 2020-12 parity with format assertions in Elixir `jsv`, Go `jsonschema/v6`, Bun/TS `Ajv2020` + zero-`eval` SPA validator parity) |
| `frontend/` | `bun run .harness/check.ts --group frontend`; `bun run .harness/check.ts --group storybook` (accessibility in both themes and Step 1A interactions) |
| `specs/quint/`, `specs/quint-must-fail/`, `.harness/lib/formal*.ts`, `.harness/checks/formal.ts`, `.github/workflows/formal.yml` | `bun run .harness/check.ts --group formal` (pinned Quint 0.35.0 + Temurin JDK 25, exhaustive direct TLC on the Run Fence, BFS witnesses, definition-override mutants, and exit/JSON controls); `--group hygiene` enforces the formal verdict AST check; `--group control` replays checked-in Run Fence TLC traces through the production Elixir seams on PostgreSQL 18; `--group release` when runtime images or workflows change; `release.yml` requires the formal workflow for `publish` and `containers`; `--group containers` proves built images are free of `java` and Quint; `formal.yml` stays outside per-PR `ci.yml` |
| `docker/`, `docker/solo/supervisor/`, `deploy/helm/`, `compose*.yaml`, `.github/workflows/`, `.env.production.example`, `.env.solo.example` | `bun run .harness/check.ts --group release`; `bun run .harness/check.ts --group hygiene` (Go formatting, typecheck); `bun run .harness/check.ts --group containers` when Docker is available |
| docs only | link and command accuracy; no runtime suite is implied |

Formal verification is a tool for finding defects, not a roadmap of its own
([ADR-0007](../adr/0007-teamwork-core-and-automation-plugins.md) D6). The formal group, the Run Fence trace replay in
`--group control` and the release formal gate stay. Extend a model or add a trace when it
reproduces or guards a real defect. Do not open a goal only to add formal models.

The single gate entrypoint is `bun run .harness/check.ts`; `.harness/README.md` lists the
groups, verdict rules, CI wiring and platform limits.

Database work runs against PostgreSQL 18: `mix ecto.reset` must apply the v2 baseline migration,
including the `collected_turns.search_tsv` `GENERATED ALWAYS AS (...) STORED` column and both
partial GIN indexes, without an immutability error.

The 1,000-line ceiling applies to hand-authored maintained source (`control/`, `daemon/`,
`docker/`, `contracts/`, `frontend/`, `scripts/`, Compose and CI files). Lockfiles, generated schema copies,
vendored data, and historical `docs/evidence/`, `docs/goals/archive/` and `docs/design/v1-archive/`
records are outside the cap; the maintained code they describe remains inside it.

## Mandatory Invariants

- Clients use `/api/v2/*` and the sockets on `/socket`; no retired route or legacy alias exists
  ([ADR-0006](../adr/0006-pre-1-0-no-compatibility.md)).
- Dev/test authentication bypass modules and routes do not exist in `MIX_ENV=prod` builds.
- Raw-JSON scanning precedes every schema decode: duplicate members, invalid UTF-8, and bare
  integers outside `-(2^53 - 1)..(2^53 - 1)` are rejected before Draft 2020-12 validation (format assertions enabled in all three runtimes; browser SPA never bundles `ajv` runtime).
- Zero `.js`/`.mjs`/`.cjs` files and zero `npm` CLI invocations: all non-Elixir/non-Go scripts,
  configs, emitters, harness checks, and tests are strict TypeScript executed via Bun or pnpm (`npm:` dependency aliases in `package.json` permitted; `npm`/`npx` CLI calls forbidden)
  ([ADR-0003](../adr/0003-typescript-only-bun-pnpm-tooling.md)).
- Credentials enforce expiry, `users.disabled_at IS NULL`, parent revocation, and bounded group
  revalidation at every HTTP, WebSocket, MCP, and run use.
- Terminal settlement preserves the stored `(run_id, transition_id)` plus canonical body replay,
  the `lease_expires_at + 8 minutes` grace, and `instance_token` restart recovery.

## Evidence And Escalation

- Bind evidence to the exact revision under test; old evidence cannot validate new code.
- Report the exact command, environment (PostgreSQL/Elixir/Go/pnpm versions), and outcome.
- A failing or unavailable provider, credential, database, or host is an explicit blocker, never a
  softened pass. Synthetic fixtures are labelled as such.
- Do not delete, narrow, or skip a failing check to make a change look complete. A required contract
  change needs written rationale and review independent of the implementing model.
- Gate verdicts use producer exit status and tool-written JSON, not console text
  ([ADR-0004](../adr/0004-structured-gate-evidence.md)).
- Stop point fixes when the same component (file and function) draws a P1 or P2 in two consecutive
  review rounds, including new input variants of the same checker, or when production LOC grows
  across two consecutive fix rounds. Treat this as a design defect: change the mechanism within the
  agreed contract, or escalate with findings by component and round, production LOC growth, and
  the share of findings on fix-authored lines. Do not restart the counter by changing reviewers.
- Stop and report on spec/code conflict, repeated failed patches, or a request to weaken a boundary.
