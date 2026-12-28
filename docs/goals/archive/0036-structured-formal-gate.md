# Goal 0036 (M1) — Formal Gate Verdicts from Exit Codes and JSON

Status: completed in [#467](https://github.com/wxxb789/symmetry/pull/467)

**Prerequisite:** M0 accepted (owner decision e4947): [D3](../../adr/0004-structured-gate-evidence.md) and the corrected Quint test sentinel. Keep the existing Run Fence model, witness module, and checked-in conformance traces through M2. No protocol or production changes.

## Done when

- Pinned Quint 0.35.0 compiles each spec once to TLA+; call its bundled TLC 1.8.0 directly under Temurin JDK 25 with generated `.cfg`. Safety success is exit `0`; failures report the exit status. Read state counts and depth from the `-postCondition` JSON; obtain counterexamples with `-dumpTrace json`. Do not call `quint verify` in the gate or infer a verdict from stdout or stderr.
- Each seeded `MC_<id>.tla` definition override checks one invariant and requires exit `12`. Each witness checks the negation of its predicate with BFS (`-workers 1 -deadlock`), requires exit `12`, and produces its shortest trace. Initial-clock proof no longer uses a console or TLA+ parser.
- Retain tool controls for a reachable violation (`12`), an override mutation (`12`), an unknown name (`151`), an unreachable witness (`0`), a nonzero Quint test with `stage: "testing"` in `--out` JSON, and a missing toolchain (required gate exits nonzero). No fixture accepts a reason string. Delete obsolete classifiers, regex auditors, and tests for retired mechanisms.
- The AST hygiene check passes on the shipping tree and fails when `.harness/lib/formal*` is seeded with `stdout.match(…)`. It excludes console data and `RegExp` / `.match` / `.exec` / `.test` from verdict code. `wc -l .harness/lib/formal*.ts .harness/checks/formal.ts` totals at most 500 lines.
- `bun run .harness/check.ts --group formal` exits `0` on Linux (`formal.yml` on the exact PR head) and on Windows for three consecutive local runs with logs attached to the PR. At least one gate run also passes with `JAVA_TOOL_OPTIONS=-Dfile.encoding=UTF-8`. Record each exit status and artifact. Windows is supported after those passes; do not declare intermittent results supported.
