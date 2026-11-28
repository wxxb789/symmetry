# rf-lockfile-registry-gate — plan (install-context declaration at the surface pnpm reads)

Contract: the GDD contract `rf-lockfile-registry-gate.md` under the GDD state root (outside this
repository), ruled by the conductor 2026-11-28 (W6-13) and amended 2026-11-28 by the T2 verifier
(items L1-L6). Diagnosis of record: `findings/0010-lockfile-gate-diagnosis.md` (same root); program
entry: `docs/goals/0010-refactor-program.md`. Branch `refactor/rf-lockfile-registry-gate`; dispatch
base `ea54bc91` (`test(linux-gate): release the prior RunJournal before the helper_bound replay
(#311)`), the value `origin/main` held when this worktree was created from a fresh
`git fetch --prune origin`; the remote-tracking ref has since advanced to `1ced43d0` (docs-only), and
the delivered branch keeps `ea54bc91` as its base.

## 1. Delivered shape

| File | State | Content |
| --- | --- | --- |
| `scripts/ci/check-lockfile-registry.py` | modified | decision table over the install context's own declaration, read from the file pnpm consumes |
| `scripts/ci/test-check-lockfile-registry.py` | modified | fixture-driven table rows, resolution rows, image-consumption row, suite-independence guard |
| `pnpm-workspace.yaml` | **modified** | the consumed declaration: `registry: https://registry.npmjs.org/` |
| `.npmrc` | **new** | a second, credential-free `registry=` declaration for `.npmrc`-reading tooling |
| `docker/control.Dockerfile` | **modified** | one `COPY` line so the in-image frozen install carries both declaration files |
| `docs/plans/2026-11-28-lockfile-registry-gate-plan.md` | new | this plan |

`.npmrc`, `pnpm-workspace.yaml` and `docker/control.Dockerfile` are the **explicitly reviewed
file-set exception**: the gate must not invent an install registry (L1/R1a), and the Compose install
runs inside the image (L2/R1b), so the declaration has to exist on the surface the install consumes
and has to reach that build. No `ci.yml` edit is made — the invocation arguments at
`.github/actions/contracts-build/action.yml:17`, `.github/workflows/ci.yml:463` and `:1808` are
unchanged, so their position in the Tail-W6 `ci.yml` write-order lane (W6-13 after W6-12b) is
untouched. Also untouched: `pnpm-lock.yaml`, every `package.json`, `control/mix.lock`, the other
steps of `contracts-build/action.yml`, the other eight suites of the `daemon` step, the exit-1 host
thresholds, every install command and flag, and the two presently ungated host installs.

Repairs the red that grounds PRs #314-#318: pnpm 12 omits `resolution.tarball` when the URL is
reconstructible from name, version and the generator's registry, so a canonical-registry lockfile
(dependabot's, and any maintainer following `docs/TODO.md:552`) records zero `tarball` entries, which
the old gate read as "cannot testify" (exit 2). Measured digests, recomputed here: main's
`pnpm-lock.yaml` 5640 lines, 405 `tarball` entries, `sha256 4df25bc4…159c2e`; `refs/pull/315/head`'s
4925 lines, zero entries, `sha256 49baf7f7…62cb1c`.

## 2. Which declaration the install actually consumes, measured

This round's L1 requires the declaration the guarded install consumes *at its workspace root*, so the
surface was measured against the pnpm available on this host (12.23.0; the repository pins 12.17.0 and
in-repo `pnpm --version` refuses with `ERR_PNPM_BAD_PM_VERSION`, so the pinned binary could not be run
here). Distinctive probe values make the layers distinguishable even though this host's global pnpm
config carries the mirror:

| Probe | Effective `pnpm config get registry` |
| --- | --- |
| `registry=https://distinct.example/` in the project `.npmrc`, nothing else | the host mirror — the project `.npmrc` value is **ignored** |
| `registry: https://distinct2.example/` in `pnpm-workspace.yaml` | `distinct2.example` — the workspace file's value **wins** |
| `registries: { "@radix-ui": https://scoped.example/ }` in `pnpm-workspace.yaml` | `pnpm config get "@radix-ui:registry"` → `scoped.example` — scoped routes are consumed there |

So the consumed surface is `pnpm-workspace.yaml` (`registry:`, `registries:`), and a repository
`.npmrc` is only ever scanned to *refuse* what it declares — it cannot satisfy the requirement. Both
files are declared canonically here; the gate reads the workspace file for the decision and refuses
any non-canonical or unbindable route in either file.

## 3. The decision table as implemented

`python3 scripts/ci/check-lockfile-registry.py [--lockfile PATH] [--registry URL]`.

| Lockfile | Install-context declaration | Outcome |
| --- | --- | --- |
| missing / unreadable / non-UTF-8 / empty / outside the parseable subset / no `lockfileVersion` | any | exit 2, `cannot verify lockfile registry provenance: <error>` |
| the install root's `pnpm-workspace.yaml` or `.npmrc` unreadable, non-UTF-8, unparseable, empty, or not a mapping | — | exit 2, named (`cannot read …` / `… is outside the parseable subset` / `… is not a mapping`) |
| ≥1 recorded `tarball` URL, all policy-clean | any (the declaration does not decide this row) | exit 0, `verified every recorded tarball URL in <path> sits on registry.npmjs.org: N entries checked`, plus one `install registry:` line |
| any recorded `tarball` URL off policy | any | exit 1, `<n> of <N> … are not on registry.npmjs.org:` and one `<entry path>: <reason>` per offender (thresholds unchanged) |
| zero recorded `tarball` URLs | `registry:` declared in `pnpm-workspace.yaml` and canonical, every `registries:` scope route canonical, no refusal from either file | exit 0, the named line `records no tarball URL: its registry provenance is unproven by URL, and every recorded entry is reconstructible from the install registry registry=<url>, which `pnpm install --frozen-lockfile` rebuilds each tarball URL from`, then the testimony boundary verbatim, then the route lines |
| zero recorded `tarball` URLs | no `registry:` route, or any declared route not canonical, or a refusal (empty/malformed value, non-mapping `registries:`, `//host/...` setting, credential key, non-canonical `.npmrc` route) | exit 2, one `  <reason>` per refusal, the testimony boundary, then the route lines |

Input precedence: `--registry <url>` (the test seam, read as given even when blank, replacing the
whole declaration set) → the install root's `pnpm-workspace.yaml` → **nothing**, with the zero-URL row
failing closed and pnpm's built-in default printed as context only (`not an input: …`). The install
root is `REPOSITORY_ROOT = Path(__file__).resolve().parents[2]` — the lockfile's directory, which is
where the installs run — never the working directory. The gate imports neither `os` nor `subprocess`,
so `$HOME/.npmrc`, `npm_config_registry`, `COREPACK_NPM_REGISTRY` and `pnpm config get registry` are
unreachable from it.

Testimony boundary, printed verbatim whenever the lockfile records no tarball URL:
"When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. It reports the effective install registry only; it does not establish which registry generated the lockfile, verify integrity, or attest to what bytes were fetched."

## 4. The Compose/Dockerfile boundary, measured

`docker/control.Dockerfile:6-15` builds the frontend stage: `WORKDIR /workspace`,
`npm install --global pnpm@12.17.0`, `COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./`
(was `… pnpm-workspace.yaml ./` — no declaration at all), the three workspace `package.json` files,
then `RUN pnpm install --frozen-lockfile`. Both declaration files therefore reach `/workspace` before
the install, and `compose.yaml:17-19`/`:33-35` (and `compose.production.yaml:7,24`) build that
Dockerfile with `context: .`, while `.dockerignore` excludes no `.npmrc` and no
`pnpm-workspace.yaml`. The `compose` job's host gate (`ci.yml:1804-1812`, before host pnpm setup at
`:1886-1893`) reads the host checkout's workspace file; the image install reads its own copy of the
same committed bytes.

Call-site check (L2): the `contracts` composite action gates and installs at the workspace root
(`action.yml:17-18`); the `control` job's gate runs with `defaults.run.working-directory: control`
(`ci.yml:183-185`, `:462-463`) while its install runs with `working-directory: .` (`ci.yml:464-465`),
which is exactly why the gate reads the *install root's* declaration rather than the cwd's; the
`compose` job's gate is the host-side one described above.

Consequences declared rather than discovered later: every install in the repository now uses
`https://registry.npmjs.org/`, so on a host whose pnpm *global* config points at a package-feed
mirror (this one does) a local install targets the canonical registry, which that host cannot reach;
and a `--registry` flag or an exported `npm_config_registry` on an install step would still override
the repository declaration — measured on this host, where the global layer and the environment both
carry the mirror. Neither the image build nor a CI run was performed here.

## 5. Mutants and gates (measured)

Unit suite, exactly the CI invocation of `.github/workflows/ci.yml:1021` (cwd `daemon/`, PyYAML
6.0.3, `SYMMETRY_REQUIRE_PYYAML=1`): `Ran 58 tests`, `OK`, exit 0 (25 tests on the base).

| # | Mutant (scratch copy, never the delivered bytes) | Named test(s) that redden, measured |
| --- | --- | --- |
| m1 | install root without a declaration falls back to the literal canonical value (L1/R1a reverted) | 4 rows: the no-workspace fail-closed row, `…_leaves_a_recorded_url_lockfile_green`, `test_a_repository_npmrc_alone_cannot_declare_the_install_registry`, the no-declaration unit row |
| m2 | the port rule dropped from `is_canonical_registry` | the port row + `test_canonicality_requires_https_the_canonical_host_and_no_port` |
| m3 | the named unproven line reworded to `every recorded tarball URL is verified` | the byte-exact stdout row + the workspace-canonical row |
| m4 | the removed bare `citest.run_gate(SCRIPT)` live-lockfile read restored, repository lockfile absent | `test_repository_lockfile_passes_the_default_invocation` |
| m5 | `registries:` scope routes ignored in the refusals (L3b) | `test_a_registry_route_for_a_scope_the_lockfile_uses_fails_closed_when_it_is_not_canonical` + the refusals unit row |
| m6 | the `registry:` route no longer required | the scoped-only row, the no-workspace row, the `.npmrc`-alone row + the refusals unit row |
| m7 | the committed workspace declaration rewritten to a mirror | `test_the_shipped_workspace_file_declares_the_canonical_registry_for_the_default_invocation` + the image row |
| m8 | the exit-0 testimony boundary dropped | 4 rows, including the shipped-workspace and scope-canonical rows |
| m9 | the declaration dropped from the Dockerfile `COPY` line (L3a) | `test_the_image_install_reads_the_committed_registry_declaration` |

Every mutant run also reddens
`RepositoryIndependenceTests.test_the_suite_reads_no_repository_lockfile`, the suite-level guard that
nested-runs `CheckTests ReaderTests DifferentialTests RegistryResolutionTests ImageInstallTests` in a
copy whose repository lockfile is unparseable and requires exit 0.

Gate matrix on the delivered bytes:

| Input | Exit |
| --- | --- |
| main's lockfile (405 recorded URLs) | 0, `405 entries checked` |
| the five PR heads' lockfiles (#314 `894ef8cd`, #315 `924fc804`, #316 `febcc48d`, #317 `34e1c840`, #318 `51f5d86d`), zero recorded URLs each | 0 each, with the named line, the testimony and `install registry: registry=https://registry.npmjs.org/ (from repo pnpm-workspace.yaml: …)` |
| main's lockfile with one host rewritten to `ms-feed.pkgs.example` | 1, `1 of 405 …` |
| zero-URL lockfile with `--registry https://ms-feed.pkgs.example/`, and with `--registry ''` | 2 both |
| zero-URL lockfile, install-root workspace file declaring a mirror | 2, `  registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, canonical `registry:` plus `registries: { '@radix-ui': <mirror> }` — a scope the lockfile uses (`@radix-ui/react-dialog@1.0.0` is in `UNPROVEN_LOCKFILE`) | 2, `  @radix-ui:registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, install root **without** `pnpm-workspace.yaml` | 2, `  no registry route is declared by --registry or the install root's pnpm-workspace.yaml` |
| recorded-URL lockfile, install root **without** `pnpm-workspace.yaml` | 0, verdict unchanged plus `install registry: none declared (from no declaration: …)` |

## 6. Out of scope and residuals

- The pinned pnpm 12.17.0 could not be executed on this host (`ERR_PNPM_BAD_PM_VERSION` in-repo); the
  surface measurement above is pnpm 12.23.0. If 12.17.0 differed, the image/CI install would still
  read the workspace file this gate reads — the file is copied into the build context and the gate
  names it in `install registry:`.
- Install-level overrides that never touch the declaration: an install-time `--registry` flag and the
  `npm_config_registry` environment variable. Neither is consulted, and both are measured to win over
  the repository declaration when present; a future slice that wants CI to declare a registry must do
  it through a committed artifact like this one.
- The stale fourth-site sentence at `docs/TODO.md:556` (that workflow holds no gate invocation) and
  the still-open mirror-incident entry at `docs/TODO.md:546-563`.
- Two `pnpm install --frozen-lockfile` sites run no gate today (`ci.yml:711` `coverage-frontend`,
  `ci.yml:2060` `browser-fixture-linux`); they do read the new declaration, and this slice does not
  add a gate invocation to them.
- Integrity-hash verification, the canonical registry's own bytes, the dependency bumps themselves,
  and the Mix/Hex failures on #312/#313.

## 7. Evidence plan

Re-runnable in the scratch directory named in the handover reply (outside this repository): the two
lockfile digests, the surface probes, the gate matrix through install-root copies that differ only in
their `pnpm-workspace.yaml`/`.npmrc`, the nine mutants applied to copies, and the poisoned-copy suite
layout. Nothing installs and nothing touches the network.
