# rf-lockfile-registry-gate — plan (install-context registry declaration + fixture suite)

Contract: the GDD contract `rf-lockfile-registry-gate.md` under the GDD state root (outside this
repository), ruled by the conductor 2026-11-28 and amended 2026-11-28 (W6-13, R1a-R1f). Diagnosis of
record: `findings/0010-lockfile-gate-diagnosis.md` (same root); program entry:
`docs/goals/0010-refactor-program.md` ("Dependabot npm lockfiles vs `check-lockfile-registry.py`").
Branch `refactor/rf-lockfile-registry-gate`; dispatch base `ea54bc91` (`test(linux-gate): release the
prior RunJournal before the helper_bound replay (#311)`), the value `origin/main` held when this
worktree was created from a fresh `git fetch --prune origin`; the remote-tracking ref has since
advanced to `1ced43d0` (docs-only), and the delivered branch keeps `ea54bc91` as its base.

## 1. Delivered shape

| File | State | Content |
| --- | --- | --- |
| `scripts/ci/check-lockfile-registry.py` | modified | decision table over the install context's own registry declarations |
| `scripts/ci/test-check-lockfile-registry.py` | modified | fixture-driven table rows, resolution tests, suite-independence guard |
| `.npmrc` | **new** | the project's canonical registry declaration the installs read |
| `docker/control.Dockerfile` | **modified** | one `COPY` line so the in-image frozen install reads that declaration |
| `docs/plans/2026-11-28-lockfile-registry-gate-plan.md` | new | this plan |

`.npmrc` and `docker/control.Dockerfile` are the **explicitly reviewed file-set exception** of ruling
R1c: the gate must not invent an install registry (R1a), and the Compose install runs inside
`docker/control.Dockerfile`, so the declaration has to exist and has to reach that build. No
`ci.yml` edit is needed or made: the gate resolves its input internally, so its position in the
Tail-W6 `ci.yml` write-order lane (after W6-12b, the last registered `ci.yml` writer) is untouched.

Deliberately untouched: the three gate call sites (`.github/actions/contracts-build/action.yml:17`,
`.github/workflows/ci.yml:463`, `.github/workflows/ci.yml:1808`), the unit step `ci.yml:1021`,
`pnpm-lock.yaml`, every `package.json`, `control/mix.lock`, the other steps of
`contracts-build/action.yml`, the other eight suites of the `daemon` step, and the exit-1 host
thresholds.

Repairs the red that grounds PRs #314-#318: pnpm 12 omits `resolution.tarball` when the URL is
reconstructible from name, version and the generator's registry, so a lockfile generated against the
canonical registry (dependabot's, and any maintainer following `docs/TODO.md:552`) records zero
`tarball` entries — which the old gate read as "cannot testify" (exit 2). Measured on the dispatch
base and on `refs/pull/315/head`: main's `pnpm-lock.yaml` is 5640 lines with 405 `tarball` entries
(`sha256 4df25bc4…159c2e`), pr-315's is 4925 lines with zero (`sha256 49baf7f7…62cb1c`); both digests
recomputed here and equal to the diagnosis's.

## 2. The decision table as implemented

`python3 scripts/ci/check-lockfile-registry.py [--lockfile PATH] [--registry URL]`.

| Lockfile | Install-context registry declaration | Outcome |
| --- | --- | --- |
| missing / unreadable / non-UTF-8 / empty / outside the parseable subset / no `lockfileVersion` | any | exit 2, `cannot verify lockfile registry provenance: <error>`, plus one `install registry:` line per declared route |
| the install root's `.npmrc` is unreadable or not UTF-8 | — | exit 2, `cannot verify lockfile registry provenance: cannot read <path>: <error>` |
| ≥1 recorded `tarball` URL, all policy-clean | any (the declaration does not decide this row) | exit 0, `verified every recorded tarball URL in <path> sits on registry.npmjs.org: N entries checked`, plus the `install registry:` lines |
| any recorded `tarball` URL off policy | any | exit 1, `<n> of <N> … are not on registry.npmjs.org:` and one `<entry path>: <reason>` per offender (thresholds unchanged) |
| zero recorded `tarball` URLs | `registry` route declared and every declared route (`registry`, each `@scope:registry`) canonical | exit 0, the named line `records no tarball URL: its registry provenance is unproven by URL, and every recorded entry is reconstructible from the install registry registry=<url>, which `pnpm install --frozen-lockfile` rebuilds each tarball URL from`, then the testimony boundary verbatim, then the route lines |
| zero recorded `tarball` URLs | no `registry` route declared, or any declared route not canonical (including a blank `--registry`, a port on the canonical host, a mirror value, and a non-canonical `@scope:registry`) | exit 2, `… records no tarball URL and its install registry is not established as canonical …`, one `  <route>=<value> is not registry.npmjs.org` (or `  no registry route is declared by --registry or the install root's .npmrc`) per refusal, the testimony boundary, and the route lines |

The input is the **install context's own declaration**, and nothing else:

- `--registry <url>` when given — the test seam, read as given even when blank, and it replaces the
  whole declaration set (a flag run never mixes in the repository file);
- otherwise every registry route the install root's `.npmrc` declares, re-read from disk at each
  invocation, last assignment per route winning, keys case-insensitive, `#`/`;` lines and surrounding
  quotes handled: the `registry` route plus each `@scope:registry` route, because a scope route
  decides that scope's tarball URL when the lockfile records none;
- otherwise **nothing**: no fallback to pnpm's built-in default is accepted. The default is printed
  as context only (`install registry: none declared (from no declaration: .npmrc absent at <root>;
  not an input: https://registry.npmjs.org/)`), and the zero-URL row fails closed.

The install root is the gate's own `parents[2]` — the lockfile's directory, which is the directory
the installs below run in — never the working directory. Measured for each call site: the `control`
job's gate runs with `defaults.run.working-directory: control` (`.github/workflows/ci.yml:183-185`)
but installs with `working-directory: .` at `ci.yml:464-465`, so the workspace root is the install's
declaration and the cwd is irrelevant; the `contracts` composite action (`action.yml:17-18`) and the
`compose` job's host gate (`ci.yml:1808`) both run at the workspace root.

Provenance field, printed in the ruling's vocabulary: `flag: --registry`, `repo .npmrc: <path>`, or
`no declaration: …`. The gate imports neither `os` nor `subprocess`, so `$HOME/.npmrc`,
`npm_config_registry` and `pnpm config get registry` are unreachable from it.

Testimony boundary, printed verbatim whenever the lockfile records no tarball URL:
"When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. It reports the effective install registry only; it does not establish which registry generated the lockfile, verify integrity, or attest to what bytes were fetched."

## 3. The Compose/Dockerfile boundary, measured

`docker/control.Dockerfile:6-13` builds the frontend stage: `WORKDIR /workspace`,
`npm install --global pnpm@12.17.0`, `COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./`, the
three workspace `package.json` files, then `RUN pnpm install --frozen-lockfile`. It copied **no**
`.npmrc`, so the in-image install resolved the registry from the image's own environment — pnpm's
built-in default, not a repository declaration. `compose.yaml:17-19` and `:33-35` (and
`compose.production.yaml:7,24`) build that Dockerfile with `context: .`, and `.dockerignore` excludes
no `.npmrc`, so the repository's declaration is in the build context and one `COPY` line is enough:
`docker/control.Dockerfile:11` now copies `package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./`.

Consequence for the two sides of that boundary: the host gate (`ci.yml:1804-1812`, before any host
pnpm setup) reads the host checkout's declaration, and the image install now reads its own copy of the
same bytes, because the build context is the repository root. Nothing was papered over: before this
change the image had no declaration at all, which is why the declaration the gate reports and the
declaration the image install uses had to be made the same committed file.

Consequence of committing `.npmrc` at all: every install in the repository now uses
`https://registry.npmjs.org/` — on CI, where the lockfile's own records and this declaration agree;
on a host whose user-level `.npmrc` points at a package-feed mirror (this one does), a local install
now targets the canonical registry, which that mirror-only host cannot reach. That is the deliberate
trade: the repository, not the workstation, declares the registry.

## 4. Mutants and gates (measured on the delivered bytes)

Unit suite, exactly the CI invocation of `.github/workflows/ci.yml:1021` (cwd `daemon/`, PyYAML
6.0.3, `SYMMETRY_REQUIRE_PYYAML=1`): `python3 ../scripts/ci/test-check-lockfile-registry.py` →
`Ran 46 tests`, `OK`, exit 0 (25 tests on the base, 38 before this round).

| # | Mutant (scratch copy, never the delivered bytes) | Named test(s) that redden, measured |
| --- | --- | --- |
| m1 | install root without a declaration falls back to the literal canonical value (R1a reverted) | `test_an_install_root_without_an_npmrc_fails_closed_for_a_lockfile_without_any_tarball_entry`, `…_leaves_a_recorded_url_lockfile_green`, `test_no_declaration_is_no_input_and_names_the_built_in_default_as_context_only` — `FAILED (failures=3)` inner |
| m2 | the port rule dropped from `is_canonical_registry` | port row + `test_canonicality_requires_https_the_canonical_host_and_no_port` — `FAILED (failures=2)` |
| m3 | the named unproven line reworded to `every recorded tarball URL is verified` | `test_lockfile_without_any_tarball_entry_is_unproven_by_url_when_the_registry_is_canonical` (byte-exact stdout) + the repository-canonical row — `FAILED (failures=2)` |
| m4 | the removed bare `citest.run_gate(SCRIPT)` live-lockfile read restored, repository lockfile absent | `test_repository_lockfile_passes_the_default_invocation` — `FAILED (failures=1)` inner |
| m5 | `@scope:registry` routes ignored (only the `registry` route checked) | `test_a_scoped_registry_route_that_is_not_canonical_fails_closed` + the refusals unit row — `FAILED (failures=2)` |
| m6 | a scoped-only declaration accepted as if the default route were declared | `test_a_scoped_route_without_a_registry_route_fails_closed_for_a_lockfile_without_any_tarball_entry`, `test_an_install_root_without_an_npmrc_fails_closed…`, the refusals unit row — `FAILED (failures=3)` |
| m7 | the shipped `.npmrc` rewritten to a mirror value | `test_the_shipped_npmrc_declares_the_canonical_registry_for_the_default_invocation` — `FAILED (failures=1)` inner |
| m8 | the exit-0 testimony boundary dropped | `test_lockfile_without_any_tarball_entry_is_unproven_by_url_when_the_registry_is_canonical`, `test_a_repository_npmrc_canonical_registry_is_an_accepted_input_of_the_unproven_row`, `test_a_scoped_registry_route_that_is_canonical_passes_the_unproven_row`, `test_the_shipped_npmrc_declares…` — `FAILED (failures=4)` |

Every mutant run also reddens `RepositoryIndependenceTests.test_the_suite_reads_no_repository_lockfile`
(its nested run of `CheckTests ReaderTests DifferentialTests RegistryResolutionTests` in a poisoned
copy requires exit 0), which is the suite-level guard that no test re-reads the repository lockfile.

Gate matrix on the delivered bytes, all with the three former live-lockfile couplings replaced by
fixtures and the live file provably unread:

| Input | Exit |
| --- | --- |
| main's lockfile (405 recorded URLs) | 0, `405 entries checked` |
| `refs/pull/315/head` lockfile (zero URLs), repository-root declaration | 0, named line + testimony + `install registry: registry=https://registry.npmjs.org/ (from repo .npmrc: <.npmrc>)` |
| the five PR heads' lockfiles (#314 `894ef8cd`, #315 `924fc804`, #316 `febcc48d`, #317 `34e1c840`, #318 `51f5d86d`) | 0 each |
| main's lockfile with one host rewritten to `ms-feed.pkgs.example` | 1, `1 of 405 …` |
| zero-URL lockfile with `--registry https://ms-feed.pkgs.example/`, and with `--registry ''` | 2 both |
| zero-URL lockfile, install root `.npmrc` = mirror | 2, `  registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, install root `.npmrc` = canonical `registry` + mirror `@babel:registry` | 2, `  @babel:registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, install root **without** `.npmrc` | 2, `  no registry route is declared by --registry or the install root's .npmrc` |
| recorded-URL lockfile, install root **without** `.npmrc` | 0, verdict unchanged + `install registry: none declared (from no declaration: …)` |

## 5. Out of scope and residuals

- Install-level registry overrides that never touch the install root's `.npmrc`: an install-time
  `--registry` flag and the `npm_config_registry` environment variable. Neither is consulted —
  measured on this host, where that variable and `~/.npmrc` carry the mirror — and the ruling names
  a committed repository artifact as the only sanctioned way for CI to declare a registry.
- The stale fourth-site sentence at `docs/TODO.md:556` (that workflow holds no gate invocation) and
  the still-open mirror-incident entry at `docs/TODO.md:546-563`.
- Two `pnpm install --frozen-lockfile` sites run no gate today (`ci.yml:711` `coverage-frontend`,
  `ci.yml:2060` `browser-fixture-linux`); they do read the new declaration.
- Integrity-hash verification, the canonical registry's own bytes, the dependency bumps themselves,
  and the Mix/Hex failures on #312/#313.
- A lockfile truncated to zero `tarball` entries now passes when the declaration is canonical; the
  `pnpm install --frozen-lockfile` that follows the gate in the `contracts` and `control` jobs, and
  the frozen install inside the image for `compose`, remain the oracle for that.

## 6. Evidence plan

Re-runnable in the scratch directory named in the handover reply (outside this repository): the two
lockfile digests, the gate matrix above through install-root copies that differ only in their
`.npmrc`, the eight mutants applied to copies, and the poisoned-copy suite layout. Nothing installs
and nothing touches the network.
