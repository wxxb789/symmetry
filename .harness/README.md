# Symmetry harness

One entrypoint decides whether the tree passes: `node .harness/check.mjs`.

## Commands

```sh
node .harness/check.mjs                    # every check
node .harness/check.mjs --group <name>     # one CI job's checks
node .harness/check.mjs --list             # groups, ids, titles
node .harness/check.mjs --json             # {schema_version: 1, ok, partial, checks}
pnpm check                                 # root alias for the full gate
```

## Groups

Each group matches exactly one `.github/workflows/ci.yml` job; the parity check
and `.harness/tests/ci-parity.test.mjs` fail when jobs and groups diverge.

| Group | Checks |
| --- | --- |
| `control` | mix deps, dev compile, PostgreSQL 18 reset, mix test, prod compile, prod auth surface, runtime guards |
| `daemon` | go vet, go test -race |
| `daemon-windows` | Windows Job Object process-tree test |
| `containers` | control and daemon image builds, full-stack release smoke |
| `contracts` | Elixir deps, schema sync, TypeScript typecheck, contract tests, Draft 7 parity |
| `frontend` | Solid 2 typecheck, lint, vitest, build |
| `hygiene` | gofmt, tracked-file LF, real-YAML CI parity, harness self-tests |
| `release` | release workflow, artifact matrix and production env audit |

## Verdicts

Statuses: `PASS`, `FAIL`, `SKIP`, `BOUNDARY`. Every check is required, so a
`SKIP`/`BOUNDARY` is rewritten to `FAIL` before reporting. Zero executed checks
is `FAIL`. Output ends in `GATE: PASS`, `GATE: PASS (partial: ...)` (only for
declared optional checks; none exist today) or `GATE: FAIL`. Exit codes: `0`
pass, `1` check failure, `2` usage or harness error. Failures print bounded
detail, and timings are slowest first.

## CI wiring

Each job installs its toolchain, then runs `node .harness/check.mjs --group
<name>`; no job restates an individual check. `--group hygiene` re-proves this
by parsing `ci.yml` with `yaml` and rejecting disabled jobs/steps,
`continue-on-error`, and restated commands.

## Self-tests

`node --test .harness/tests` (also part of `--group hygiene`) covers CWD
independence (repo root, subdirectory, `$TEMP`), `--list`, the JSON schema, exit
code `2` invocations, required-set rewriting, zero-executed failure, Windows
`PATHEXT`/shim/metacharacter handling, the LF check, and must-fail CI mutations.

## Dependencies and waivers

The harness has no own lockfile. `yaml` and `typescript` come from the existing
root `devDependencies`; `yaml` is imported lazily so management-only jobs do not
need it. `release.mjs` runs the moved release-asset audit in a child process for
the same reason. `.harness/waivers/` does not exist: every check is required.
`jscpd`/`.jscpd.json` remain optional local duplication tooling; no group runs
them, so `pnpm-lock.yaml` stays untouched.

## Platform limits

- `control` needs Elixir 1.20/OTP 29 and PostgreSQL 18; `containers` needs a
  running Docker daemon; `daemon-windows` reports `BOUNDARY` off Windows, which
  the required verdict rewrites to `FAIL` instead of certifying a POSIX run.
- Missing tools surface as `SKIP` and then `FAIL` for required checks.
- Windows runs never use a shell: executables resolve through `PATHEXT`,
  `.cmd`/`.bat` arguments reject metacharacters, and timed-out subprocess trees
  are killed with `taskkill /T /F`. Child output is normalized to LF.
- Linux CI is not Windows evidence. The Windows job runs the Job Object test.
