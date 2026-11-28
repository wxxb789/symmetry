# rf-lockfile-registry-gate — plan (registry-provenance decision table + fixture suite)

Contract: the GDD contract `rf-lockfile-registry-gate.md` under the GDD state root (outside this
repository), ruled by the conductor 2026-11-28 ("adopt the diagnosis's option (d) as a complete
decision table"). Diagnosis of record: `findings/0010-lockfile-gate-diagnosis.md` (same root);
program entry: `docs/goals/0010-refactor-program.md` ("Dependabot npm lockfiles vs
`check-lockfile-registry.py`"). Branch `refactor/rf-lockfile-registry-gate`; dispatch base
`ea54bc91` (`test(linux-gate): release the prior RunJournal before the helper_bound replay (#311)`),
the value `origin/main` held when this worktree was created from a fresh `git fetch --prune origin`.
The remote-tracking ref has since advanced to `1ced43d0` (`docs(goals): T1 status refresh for goal
0010 at origin/main ea54bc91 (#320)`, another writer's fetch plus a docs-only commit); the delivered
branch keeps `ea54bc91` as its parent.

## 1. Delivered shape

| File | State | Content |
| --- | --- | --- |
| `scripts/ci/check-lockfile-registry.py` | modified | the decision table, the resolved-registry input, the named unproven outcome |
| `scripts/ci/test-check-lockfile-registry.py` | modified | fixture-driven table rows, registry-resolution tests, a suite-independence guard |
| `docs/plans/2026-11-28-lockfile-registry-gate-plan.md` | new | this plan |

Untouched, deliberately: the three gate call sites (`.github/actions/contracts-build/action.yml:17`,
`.github/workflows/ci.yml:463`, `.github/workflows/ci.yml:1808`), `pnpm-lock.yaml`, every
`package.json`, `control/mix.lock`, the other eight suites of the `daemon` job's "Check CI gate
helper scripts" step, and the exit-1 host-policy thresholds.

Repairs the red that grounds PRs #314-#318: pnpm 12 omits `resolution.tarball` when the URL is
reconstructible from name, version and the generator's registry, so a lockfile generated against the
canonical registry (dependabot's, and any maintainer following `docs/TODO.md:552`) records zero
`tarball` entries — which the old gate read as "cannot testify" (exit 2). Measured on the dispatch
base and on `refs/pull/315/head`: main's `pnpm-lock.yaml` is 5640 lines with 405 `tarball` entries
(`sha256 4df25bc4…159c2e`), pr-315's is 4925 lines with zero (`sha256 49baf7f7…62cb1c`); both
digests recomputed here and equal to the diagnosis's.

## 2. The decision table as implemented

`python3 scripts/ci/check-lockfile-registry.py [--lockfile PATH] [--registry URL]`.

| Lockfile | Resolved generation registry | Outcome |
| --- | --- | --- |
| missing / unreadable / non-UTF-8 / empty / outside the parseable subset / no `lockfileVersion` | any | exit 2, `cannot verify lockfile registry provenance: <error>`, plus the `generation registry:` line |
| unreadable repository `.npmrc` | — | exit 2, `cannot verify lockfile registry provenance: cannot read <path>: <error>` |
| ≥1 recorded `tarball` URL, every one non-empty `https` on `registry.npmjs.org` with no port | any | exit 0, `verified every recorded tarball URL in <path> sits on registry.npmjs.org: N entries checked`, plus the `generation registry:` line |
| any recorded `tarball` URL off that policy | any | exit 1, `<n> of <N> … are not on registry.npmjs.org:` and one `<entry path>: <reason>` per offender (thresholds unchanged) |
| zero recorded `tarball` URLs | canonical | exit 0, the named line `records no tarball URL: its registry provenance is unproven by URL, and every entry is reconstructible from the canonical registry <url>, which `pnpm install --frozen-lockfile` rebuilds each tarball URL from`, plus the `generation registry:` line |
| zero recorded `tarball` URLs | not canonical | exit 2, `records no tarball URL and the resolved generation registry is not registry.npmjs.org, so every recorded entry would be rebuilt from a registry this check must not vouch for` |

Resolution precedence for the registry input: `--registry <url>` when the flag is given (an empty
value is read as given and is not canonical), else `registry=<url>` in `<repository root>/.npmrc`
(last assignment wins, `#`/`;` comment lines and surrounding quotes handled), else the canonical
`https://registry.npmjs.org/`. The repository root is the gate's own `parents[2]`, as
`DEFAULT_LOCKFILE` already was, so the working directory is irrelevant. Deterministic, no network,
and the resolved value and its origin are printed on every run.

The provenance field is one of `flag: --registry`, `repo .npmrc: <path>` (the repository's own file,
re-read from disk at each invocation) or `built-in default (.npmrc absent)` /
`built-in default (.npmrc sets no registry)`, so a reader sees which input decided and the unproven
line cannot read as if a registry had been observed when none was. User- or host-level configuration
is never read: the gate imports no `os` and no `subprocess`, so `$HOME/.npmrc`, `npm_config_registry`
and `pnpm config get registry` are not reachable from it.

## 3. Why the registry is resolved inside the gate, and what that cannot cover

The ruling prefers the gate to resolve its own input so the three call sites stay untouched (hot
files, one writer per wave), and the contract authorises a call-site edit only if the resolution is
proved impossible in the gate. It is not: the repository's own configuration is readable from the
gate, and no call site passes a registry today.

Two measured reasons not to read anything host-scoped. (i) This host's environment carries
`npm_config_registry=https://packagefeedproxy.microsoft.io/npm/` and `COREPACK_NPM_REGISTRY` at the
same mirror; a gate that honoured them would call pr-315's lockfile non-canonical here and exit 2,
i.e. it would reproduce the very red this slice removes, with the verdict set by the workstation
rather than the repository. (ii) `~/.npmrc` on this host is the same mirror, and the repository
commits no `.npmrc` at all (verified: absent from `origin/main`'s tree, and `git log --all` holds no
commit that ever added one).

Residual, named rather than hidden: an install-level override that reaches pnpm without touching the
repository's `.npmrc` — a `--registry` flag added to an install step, or `npm_config_registry`
exported in a workflow — is invisible to the gate, so a zero-URL lockfile would be reported
canonical while that workflow installed from elsewhere. The discriminating observable is the
`generation registry: <url> (from <source>)` line in each job's log: its source field says `built-in
default (.npmrc absent)` when no repository configuration decided the value. Closing this fully needs
the install argv or the environment to be an input at the call site, which the ruling excludes from
this slice.

## 4. Mutants and gates (measured on the delivered bytes)

Unit suite, exactly the CI invocation of `.github/workflows/ci.yml:1021` (cwd `daemon/`, PyYAML
6.0.3, `SYMMETRY_REQUIRE_PYYAML=1`): `python3 ../scripts/ci/test-check-lockfile-registry.py` →
`Ran 38 tests in 10.248s`, `OK`, exit 0 (was 25 tests before this slice).

| # | Mutant (scratch copy, never the delivered bytes) | Own assertion / exit code, measured |
| --- | --- | --- |
| a | none: pr-315 lockfile copy (`49baf7f7…`) with the canonical registry | exit 0, named line `records no tarball URL: its registry provenance is unproven by URL`, asserted byte-exactly and `assertNotIn("verified", stdout)` by `test_lockfile_without_any_tarball_entry_is_unproven_by_url_when_the_registry_is_canonical` |
| b | none: fabricated zero-URL lockfile with `--registry https://ms-feed.pkgs.example/`, and again with `--registry ''` | exit 2 both, `records no tarball URL and the resolved generation registry is not registry.npmjs.org`; asserted by `test_lockfile_without_any_tarball_entry_fails_closed_when_the_registry_is_not_canonical` and `test_a_blank_registry_fails_closed_for_a_lockfile_without_any_tarball_entry` |
| c | main's lockfile copy with one line's host rewritten to `ms-feed.pkgs.example` | exit 1, `1 of 405 recorded tarball URL(s) … are not on registry.npmjs.org` + the entry reason; asserted by `test_mirror_host_fixture_fails_and_names_every_offending_entry` on the mirror fixture |
| d | gate copy with `if is_canonical_registry(registry):` → `if True:` (accepts a non-canonical zero-URL lockfile) | `FAILED (failures=4)`: `AssertionError: 0 != 2` in the non-canonical, port, blank and repository-mirror rows, plus the poisoned-copy guard |
| d′ | gate copy with the port rule dropped from `is_canonical_registry` | `FAILED (failures=2)`: `AssertionError: 0 != 2` (port row) and `AssertionError: True is not false` (`test_canonicality_requires_https_the_canonical_host_and_no_port`) |
| e1 | gate copy with the named unproven line replaced by `every recorded tarball URL is verified` | `FAILED (failures=2)`: the exact-stdout row and `test_a_repository_npmrc_canonical_registry_is_an_accepted_input_of_the_unproven_row` (`'its registry provenance is unproven by URL' not found in …`) |
| e2 | test copy with the removed `test_repository_lockfile_passes_the_default_invocation` (a bare `citest.run_gate(SCRIPT)`) restored, repository lockfile absent | `FAILED (failures=1)`: `test_repository_lockfile_passes_the_default_invocation`, `AssertionError: 2 != 0 : cannot verify lockfile registry provenance: cannot read …/pnpm-lock.yaml: [Errno 2] No such file or directory` |
| e3 | the delivered suite itself, in a copy whose repository root holds an unparseable `pnpm-lock.yaml` and whose `scripts/ci` holds no repository lockfile | `RepositoryIndependenceTests.test_the_suite_reads_no_repository_lockfile` runs `CheckTests ReaderTests DifferentialTests RegistryResolutionTests` in that layout and requires exit 0; every mutant above reddens it, because the nested run reads the poisoned file whenever a live read is restored |

Gates on the delivered bytes (all commands and exit codes are in the handover reply): the unit
command above; the gate against main's lockfile copy (exit 0, 405 entries, registry `built-in
default`); against pr-315's copy (exit 0, named line); against the host-mirror mutant (exit 1);
against the fabricated non-canonical zero-URL lockfile (exit 2); `git status --porcelain` showing
only the three owned files.

## 5. Out of scope and residuals

- `docs/TODO.md:556` names a fourth invocation site in
  `.github/workflows/linux-native-v2-acceptance.yml`; measured, that workflow holds no
  `check-lockfile-registry` reference at all, so the sentence is stale. Not owned here.
- Two `pnpm install --frozen-lockfile` sites run no gate today (`.github/workflows/ci.yml:711`
  `coverage-frontend`, `.github/workflows/ci.yml:2060` `browser-fixture-linux`): an open coverage
  note carried from the diagnosis, not closed here.
- The 2026-11-17 mirror-incident entry in `docs/TODO.md:546-563` stays open: this slice does not
  regenerate the lockfile, and the manual duty it records is unchanged.
- Integrity-hash verification, the canonical registry's own bytes, the dependency bumps themselves,
  and the Mix/Hex failures on #312/#313 are untouched.
- A lockfile truncated to zero `tarball` entries now passes the zero-URL canonical row; the
  `pnpm install --frozen-lockfile` that follows the gate in all three jobs remains the oracle for
  that, as it already was for entry-level completeness.

## 6. Evidence plan

Re-runnable in the scratch directory named in the handover reply (outside this repository): the two
lockfile digests, the four gate invocations, the fabricated lockfile, the four implementation mutants
applied to copies, and the poisoned-copy suite layout. No step needs the registry: nothing installs.
The runner's own `pnpm config get registry` value is not observable from this host and is not needed
any more, because the resolved value and its origin are printed by the gate itself.
