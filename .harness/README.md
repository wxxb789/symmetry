# Symmetry harness

One entrypoint decides whether the tree passes: `bun run .harness/check.ts`.
Strict TypeScript runs on Bun 1.4.5; `tsc --noEmit -p tsconfig.harness.json`
proves harness types.

## Commands

```sh
bun run .harness/check.ts                    # every check
bun run .harness/check.ts --group <name>     # one CI job's checks
bun run .harness/check.ts --list             # groups, ids, titles
bun run .harness/check.ts --json             # {schema_version: 1, ok, partial, checks}
pnpm check                                   # root alias for the full gate
bun test ./.harness/tests                    # harness self-tests
bun x tsc --noEmit -p tsconfig.harness.json  # harness typecheck
```

## Groups

Each group matches one CI job: `formal` is owned by the manual
`.github/workflows/formal.yml` workflow (`workflow_dispatch` and `workflow_call`),
while every other group is owned by `.github/workflows/ci.yml`.
`hygiene.ci-parity` and `.harness/tests/ci-parity.test.ts` fail if jobs and groups
diverge.

| Group | Checks |
| --- | --- |
| `control` | mix deps, dev compile, PostgreSQL 18 reset, mix test (including the Run Fence TLC trace replay against `Admission.admit_next/3`, `Runs.record_progress/3`, `Runs.settle_terminal/4`, and `Accounts` revocation), prod compile, prod auth surface, runtime guards |
| `daemon` | go vet, go test -race |
| `daemon-windows` | Windows Job Object process-tree test |
| `containers` | Compose mode resolution (solo, bundled PG, external PG, BYO proxy), Traefik v3 edge config + real-config TLS-mode issuance attempts (`acme-http`, `acme-dns`, `tailscale`) + custom-cert end-to-end smoke (301/308, exact CSP, `101` WebSocket), control/daemon/solo image builds, built-image rootfs inspection proving no `java` binary and no Quint package, solo supervisor Go tests, solo lifecycle + persistence + crash smoke, TS+Bun release smoke, zero-human E2E toolchain + J1-J6 journeys |
| `contracts` | Elixir deps, TypeSpec compile + schema sync, TypeScript typecheck, contract tests, router/channel conformance, one corpus parity check each for Go and Elixir against the Bun verdicts |
| `frontend` | Solid 2 typecheck, lint, vitest, build, Playwright Chromium + vitest browser suite |
| `storybook` | Playwright Chromium, axe in both Storybook themes, and Step 1A interactions; serious or critical findings and page errors fail the gate |
| `formal` | pinned Quint 0.35.0 + Temurin JDK 25, typecheck and test every Quint spec, compile once per spec, then run TLC directly for Run Fence and release seam safety, shortest Run Fence BFS witnesses, release liveness, and definition-override and tool exit/JSON controls |
| `hygiene` | gofmt, tracked-file LF, lockfile hygiene, zero-JS/zero-`npm` scan, formal verdict AST check, SHA-pinned CI parity, gitleaks, typecheck, self-tests |
| `release` | release workflow, artifact matrix and production env audit, Helm chart lint/render/schema checks across AKS, EKS, GKE, ACK and Traefik-cluster fixtures |

## Verdicts

Statuses: `PASS`, `FAIL`, `SKIP`, `BOUNDARY`. Checks are required by default, so
`SKIP`/`BOUNDARY` rewrites to `FAIL` unless declared optional (`hygiene.secrets`
and `release.helm` are `optional: "local"`: optional on a workstation, required
under `CI=true`). Zero executed checks always fails (`GATE: FAIL`). Output ends in
`GATE: PASS`, `GATE: PASS (partial: ...)`, or `GATE: FAIL`. Exit codes: `0` pass,
`1` failure, `2` usage/harness error. Failures are bounded and timings print
slowest first.

## Writing a check

A check that only runs commands is data passed to `commandCheck`
(`lib/command-check.ts`): steps (`command`, `args`, root-relative `cwd`, `env`,
`timeoutMs`), passing when every step exits `0`. Write `run()` only for a check
with its own logic. The runner owns skip policy for both forms: `requires:
"docker"` probes the daemon first, and a command that cannot be resolved is a
`SKIP` (`<command> not installed`). Checks neither probe nor catch for this.
A step or environment that two groups use lives in `checks/shared.ts`; one check
file does not import another for it.

## Processes

`lib/process.ts` is how the gate, `contracts/scripts`, `e2e`, `scripts/` and
`.github/scripts/` run commands: checks use it through `context.run`, the others
import `runProcess` directly (`frontend/scripts/` belongs to the frontend
package and is outside it). It never uses a shell, bounds every command with a
timeout, kills the whole process tree on timeout, abort or `SIGINT`/`SIGTERM`,
and with `echo` also streams the child's output while it runs.
`lib/tls-certs.ts` is the one `openssl` caller, shared with `e2e/certs.ts`.

## CI wiring

Every job installs its toolchain plus SHA-pinned actions (`oven-sh/setup-bun`
1.4.5; the `release` job installs Helm 3.22.2 through `azure/setup-helm`) and runs
`bun run .harness/check.ts --group <name>`; no job restates an
individual check. The only conditional step allowed is SHA-pinned
`actions/upload-artifact` gated on `if: failure()` with no `run:` payload.
`formal.yml` installs the pinned toolchain (including Temurin JDK 25 through
`actions/setup-java`) and runs only `pnpm install --frozen-lockfile` and
`bun run .harness/check.ts --group formal`; it never runs in per-PR `ci.yml`.
`release.yml` calls `formal.yml` through `workflow_call` and both its `publish`
and `containers` jobs need that call, so neither a GitHub Release nor GHCR images
ship unless the formal gate passes.
`hygiene.ci-parity` parses every workflow via `Bun.YAML.parse` and enforces exact
group ownership across `ci.yml`/`formal.yml`, SHA-pinned `uses:`, and no
`continue-on-error` or disabled jobs, plus the release workflow's formal call
and publish/containers dependencies. The `formal` gate runs Quint/TLC in OS
temporary directories so no `_apalache-out/` or TLC scratch files land in the
repository, and `release.assets` rejects Quint/JVM dependencies in runtime stages
of `docker/*.Dockerfile`, `control/mix.exs`, and `daemon/go.mod`.
Formal verdicts use tool exit status and tool-written JSON, not console text.
TLC writes stats via `-postCondition` and counterexamples via `-dumpTrace json`;
a counterexample to the negated witness predicate from one TLC worker is its
shortest trace. `formal` compares the full JSON to `specs/quint/traces/*.tlc.json`;
the JVM-free Control conformance tests read those checked-in files directly.
`specs/quint/gate.json` declares the replay vocabulary: `actions` maps each Quint
action name to the `lastStep.stepAction` Control dispatches on, and `witnesses`
maps each witness to the exact set of rejection errors its trace must contain.
`formal` fails when `actions` differs from the witness module's actions (read
from `quint typecheck --out`, so actions no trace reaches count too), on a
mismatched step action, or on a different error set.
`control/test/run_fence_conformance_test.exs` still carries its own copy of
`actions`; change both together.
The separate Run Fence `PROPERTY` expects exit `13` for the known stuck-run
outcome after a stopped tree loses its memory-only run token and no terminal
was recovered before grace ended. Exit `0` on that check is contract drift.
The release seam checks both fair liveness properties with exit `0`. Its
pre-#448 replay and sticky-pause overrides must emit native JSON traces with
exits `12` and `13`, respectively; with `SYMMETRY_TLC_TRACE_OUTPUT` set, the
checker saves those two traces under `release-seam/` in the output directory.
To update the snapshots after a model change, set `SYMMETRY_TLC_TRACE_OUTPUT`
to an empty scratch directory and run `--group formal`. The gate still reports
drift until the new TLC files replace the old snapshots and the gate is rerun.
The `containers` group exports each built image (`docker create` + `docker export`)
and parses the tar without running a shell inside it, so scratch/distroless images
are inspected the same way as Debian-based ones.

## Self-tests and dependencies

`bun test ./.harness/tests` (parallel `bun:test`) verifies CWD independence
(root, subdir, `$TEMP`), `--list`, `--json`, exit `2` usage errors, required-set
rewriting, zero-executed failure, empty EOL failure, lockfile hygiene, gitleaks
local/CI policy, the zero-JavaScript/zero-`npm` scan (tracked `.js`/`.mjs`/`.cjs`
files, `package.json` scripts, workflow `run:` steps, tooling sources, with
`npm:` package aliases permitted), `dockerProblem` memoization, Windows
`PATHEXT`/batch/timeout tree-kill, must-fail CI mutations across
`ci.yml`/`formal.yml` (including a `release.yml` whose `publish` or `containers`
drops the formal call), `.qnt` LOC coverage, a seeded forbidden formal verdict,
the streaming built-image tar scan with planted `java`/Quint fixtures, and the formal checks'
missing-toolchain fail-closed behavior (with no JVM required under `hygiene`).
The harness uses Bun built-ins
(`Bun.spawn`, `Bun.which`, `Bun.YAML.parse`, `Bun.file`) and root `typescript` +
`@types/node` with no separate lockfile. `.harness/waivers/` does not exist;
`.gitleaks.toml` holds repo-owned secret-scan allowlist paths.

## Platform limits

- `control` needs Elixir 1.20/OTP 29 + PostgreSQL 18; `release` needs Helm 3.22 and skips
  `release.helm` locally when `helm` is absent (required under `CI=true`); `containers` needs Docker (the
  `docker/solo/supervisor` Go tests need Go, Compose mode resolution needs the Compose plugin,
  and the Traefik edge smokes need the `openssl` CLI and the `traefik:v3.8.2` image);
  `daemon-windows` returns `BOUNDARY` off Windows (rewritten to `FAIL`).
- `formal` supports Linux and Windows and needs `@informalsystems/quint` 0.35.0 from the frozen pnpm install plus
  Temurin JDK 25 (`java` on PATH); Quint fetches the pinned Apalache 0.62.4
  distribution on first use (`QUINT_HOME` otherwise defaults to `~/.quint`).
- Windows runs never invoke a shell: executables resolve via `Bun.which`/
  `PATHEXT`, `.cmd`/`.bat` arguments reject metacharacters, stdio uses temp
  files, and timed-out trees are killed with `taskkill /T /F` + `windowsHide`.
- Linux CI is not Windows evidence; `daemon-windows` runs on `windows-latest`.
