# Symmetry harness

One entrypoint decides whether the tree passes: `bun run .harness/check.ts`.
Strict TypeScript runs on Bun 1.4.5; `tsc --noEmit -p tsconfig.harness.json`
proves the harness types.

## Commands

```sh
bun run .harness/check.ts                    # every check
bun run .harness/check.ts --group <name>     # one CI job's checks
bun run .harness/check.ts --list             # groups, ids, titles
bun run .harness/check.ts --json             # {schema_version: 1, ok, partial, checks}
pnpm check                                   # root alias for the full gate
bun test ./.harness/tests                    # harness self-tests
node node_modules/typescript/bin/tsc --noEmit -p tsconfig.harness.json
```

## Groups

Each group matches exactly one `.github/workflows/ci.yml` job; the parity check
and `.harness/tests/ci-parity.test.ts` fail when jobs and groups diverge.

| Group | Checks |
| --- | --- |
| `control` | mix deps, dev compile, PostgreSQL 18 reset, mix test, prod compile, prod auth surface, runtime guards |
| `daemon` | go vet, go test -race |
| `daemon-windows` | Windows Job Object process-tree test |
| `containers` | control and daemon image builds, full-stack release smoke, zero-human E2E toolchain + J1-J6 journeys |
| `contracts` | Elixir deps, schema sync, TypeScript typecheck, contract tests, Draft 7 parity |
| `frontend` | Solid 2 typecheck, lint, vitest, build, Playwright Chromium + vitest browser suite |
| `hygiene` | gofmt, tracked-file LF, real-YAML CI parity, strict typecheck, harness self-tests |
| `release` | release workflow, artifact matrix and production env audit |

## Verdicts

Statuses: `PASS`, `FAIL`, `SKIP`, `BOUNDARY`. Every check is required, so a
`SKIP`/`BOUNDARY` is rewritten to `FAIL` before reporting. Zero executed checks
is `FAIL`. Output ends in `GATE: PASS`, `GATE: PASS (partial: ...)` (only for
declared optional checks; none exist today) or `GATE: FAIL`. Exit codes: `0`
pass, `1` check failure, `2` usage or harness error. Failures print bounded
detail, and timings are slowest first.

## CI wiring

Every job installs its toolchain plus `oven-sh/setup-bun` pinned to
`0c5077e51419868618aeaa5fe8019c62421857d6` (v2.2.0), then runs
`bun run .harness/check.ts --group <name>`; no job restates an individual
check. The only permitted conditional step is `actions/upload-artifact@v4`
gated on `if: failure()` with no `run:` payload, used to publish E2E traces,
screenshots, and container logs; `--group hygiene` re-proves this by parsing
`ci.yml` with `yaml` and rejecting disabled jobs/steps, `continue-on-error`,
restated commands, and any other artifact-upload condition.

## Self-tests

`bun test ./.harness/tests` (also part of `--group hygiene`) covers CWD
independence (repo root, subdirectory, `$TEMP`), `--list`, the JSON schema, exit
code `2` invocations, required-set rewriting, zero-executed failure, Windows
`PATHEXT`/shim/metacharacter handling, the LF check, and must-fail CI mutations.

## Dependencies and waivers

The harness has no own lockfile. `yaml`, `typescript` and `@types/node` come
from the existing root `devDependencies`; `yaml` is loaded by dynamic import so
management-only jobs do not need it. `release.ts` imports the release-asset
audit lazily for the same reason. `.harness/waivers/` does not exist: every
check is required. `jscpd`/`.jscpd.json` remain optional local duplication
tooling; no group runs them.

## Platform limits

- `control` needs Elixir 1.20/OTP 29 and PostgreSQL 18; `containers` needs a
  running Docker daemon; `daemon-windows` reports `BOUNDARY` off Windows, which
  the required verdict rewrites to `FAIL` instead of certifying a POSIX run.
- Missing tools surface as `SKIP` and then `FAIL` for required checks.
- Windows runs never use a shell: executables resolve through `PATHEXT`,
  `.cmd`/`.bat` arguments reject metacharacters, and timed-out subprocess trees
  are killed with `taskkill /T /F`. Child output is normalized to LF.
- Linux CI is not Windows evidence. The Windows job runs the Job Object test.
