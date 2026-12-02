# rf-lockfile-registry-gate — install-root registry declarations

Goal 0010, W6-13. Acceptance is the T2-amended GDD contract `contracts/rf-lockfile-registry-gate.md`
(under the GDD state root), bound by the W6-13 T2 correction in `docs/goals/archive/0010-refactor-program.md`.
`2e766eb1` (original branch base `ea54bc91`) is the delivered baseline, not the replacement freeze.
Section and workflow line anchors below identify the delivered revision unless noted otherwise.

## 1. Delivered shape at `2e766eb1` (2026-11-28, historical)

| File | State | Content |
| --- | --- | --- |
| `scripts/ci/check-lockfile-registry.py` | modified | workspace-first decision with `.npmrc` scanned only for refusals (superseded below) |
| `scripts/ci/test-check-lockfile-registry.py` | modified | fixture-driven decision/resolution rows, static image COPY check, suite-independence guard |
| `pnpm-workspace.yaml` | **modified** | `registry: https://registry.npmjs.org/` |
| `.npmrc` | **new** | a second, credential-free `registry=` declaration |
| `docker/control.Dockerfile` | **modified** | one `COPY` line so the in-image frozen install carries both declaration files |
| `docs/plans/2026-11-28-lockfile-registry-gate-plan.md` | new | this plan |

The declaration-value and Docker edits were a reviewed file-set exception at the delivered
revision only. The replacement owns the two gate scripts, this plan and `.npmrc` comments;
neither declaration value nor Dockerfile bytes may change. The off-repo amended contract is
already bound; the separately authorized program pointer and appended record are not gate changes.
No `ci.yml` edit is made — the invocation arguments at
`.github/actions/contracts-build/action.yml:17`, `.github/workflows/ci.yml:463` and `:1808` are
unchanged, so their position in the Tail-W6 `ci.yml` write-order lane (W6-13 after W6-12b) is
untouched. Also untouched: `pnpm-lock.yaml`, every `package.json`, `control/mix.lock`, the other
steps of `contracts-build/action.yml`, the other eight suites of the `daemon` step, the exit-1 host
thresholds, every install command and flag, and the two presently ungated host installs.

Repairs the red that grounds PRs #314-#318: pnpm 12 omits `resolution.tarball` when the URL is
reconstructible from name, version and the generator's registry, so a canonical-registry lockfile
(dependabot's, and any maintainer following `docs/TODO.md:552`) records zero `tarball` entries, which
the old gate read as "cannot testify" (exit 2). The delivered record measured main's
`pnpm-lock.yaml` 5640 lines, 405 `tarball` entries, `sha256 4df25bc4…159c2e`; `refs/pull/315/head`'s
4925 lines, zero entries, `sha256 49baf7f7…62cb1c`.

## 2. Pinned probe and its limits

Clean-home run `46117018375` used pnpm 12.17.0 at scratch revision
`7569b045916ec338fa1ed452a00049cd6682b46a`, based on `9ca6be29`. Either install-root file could
supply an ordinary default or scope; the workspace file won for the same route when both files
declared it. See `findings/0010-pnpm-registry-precedence-probe.md:109–175,198–216,232–249`.
That run did not test all mixed-scope combinations, install flags or varying ambient settings.

The 2026-11-28 host observations in the delivered plan at `2e766eb1` used pnpm 12.23.0 and an
active user-level `.npmrc`; they do not establish which difference caused the output:

| Probe | Effective `pnpm config get registry` |
| --- | --- |
| `registry=https://distinct.example/` in the project `.npmrc`, no workspace registry | the host mirror masked the project default |
| `registry: https://distinct2.example/` in `pnpm-workspace.yaml` | `distinct2.example` — the workspace file's value **wins** |
| `registries: { "@radix-ui": https://scoped.example/ }` in `pnpm-workspace.yaml` | `pnpm config get "@radix-ui:registry"` → `scoped.example` — scoped routes are consumed there |

## 3. Replacement decision table

`python3 scripts/ci/check-lockfile-registry.py [--lockfile PATH] [--registry URL]`.

| Lockfile | Install-context declaration | Outcome |
| --- | --- | --- |
| missing / unreadable / non-UTF-8 / empty / outside the parseable subset / no `lockfileVersion` | any | exit 2, `cannot verify lockfile registry provenance: <error>` |
| any | unreadable or non-UTF-8 declaration file, or genuinely unparseable workspace file | exit 2 before URL policy, with the named read/decode/parse reason |
| ≥1 recorded `tarball` URL, all policy-clean | after preflight | unchanged exit 0 verdict and count, with per-route provenance |
| any classified off-policy `tarball` URL | after preflight | unchanged exit 1 threshold and reasons, with per-route provenance |
| zero recorded `tarball` URLs | explicit canonical default and every declared scope canonical; no refusal | exit 0, named `unproven by URL` line, exact testimony, and per-route provenance |
| zero recorded `tarball` URLs | absent default, a noncanonical, unsupported or unusable declaration, a forbidden host/credential setting, or distinct parsed values for the same route | exit 2, named reasons (both values and sources for two-file conflicts), exact testimony, and per-route provenance |

Resolve the default and each scope independently. Only an absent workspace route permits
`.npmrc` fallback. Equal parsed values do not conflict; different parsed assignments to the same
`.npmrc` route are a zero-URL refusal even if a workspace value wins. Before key identity checks, strip one
optional file-leading BOM and bind supported plain/single/simple-double-quoted route keys in their
block and flow forms. Refuse identifiable escape-bearing route keys on the zero-URL arm; genuine
workspace parse failures, including equivalent-key duplicates and multiple nonempty documents,
are preflight refusals. Lockfile decoding and the recorded tarball classifier are unchanged.

The gate-only `--registry <url>` replaces the whole declaration set and skips both reads, even
when blank. It is not install evidence. Otherwise the root is `Path(__file__).resolve().parents[2]`,
not cwd, home or the parent of `--lockfile`. Neither the environment nor pnpm is consulted, and
the built-in registry is context, not an input.

Testimony boundary, printed on the zero-URL decision after successful preflight:
"When the lockfile records no tarball URLs, the gate cannot bind any individual package to a tarball URL. It reports the effective install registry only; it does not establish which registry generated the lockfile, verify integrity, or attest to what bytes were fetched."

## 4. Static caller and image boundaries

`docker/control.Dockerfile:6-15` builds the frontend stage: `WORKDIR /workspace`,
`npm install --global pnpm@12.17.0`, `COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./`,
the three workspace `package.json` files,
then `RUN pnpm install --frozen-lockfile`. Both declaration files therefore reach `/workspace` before
the install, and `compose.yaml:17-19`/`:33-35` (and `compose.production.yaml:7,24`) build that
Dockerfile with `context: .`, while `.dockerignore` excludes no `.npmrc` and no
`pnpm-workspace.yaml`. The `compose` job's host gate (`ci.yml:1804-1812`, before host pnpm setup at
`:1886-1893`) resolves both declarations in the checkout. The extra Compose host setup and frozen
install at `ci.yml:1886–1893` require a receipt separate from the image. The unchanged singular
Dockerfile comment at `:9–10` is historical shorthand. The prior COPY listed just the workspace
file, not `.npmrc`; the static check shows carriage and order, not file consumption.

Call-site check (L2): the `contracts` composite action gates and installs at the workspace root
(`action.yml:17-18`); the `control` job's gate runs with `defaults.run.working-directory: control`
(`ci.yml:183-185`, `:462-463`) while its install runs with `working-directory: .` (`ci.yml:464-465`),
which is why the gate reads the install root's declarations rather than the cwd's; the
`compose` job's gate is the host-side one described above.

The contracts action has two callers (`ci.yml:154`, `linux-native-v2-acceptance.yml:172–179`).
None of these static traces demonstrates registry selection by the guarded install.

## 5. Delivered verification (historical at `2e766eb1`)

Unit suite, exactly the CI invocation of `.github/workflows/ci.yml:1021` (cwd `daemon/`, PyYAML
6.0.3, `SYMMETRY_REQUIRE_PYYAML=1`): `Ran 58 tests`, `OK`, exit 0 (25 tests on the base).

| # | Mutant (scratch copy, never the delivered bytes) | Named test(s) that redden, measured |
| --- | --- | --- |
| m1 | install root without a declaration falls back to the literal canonical value (L1/R1a reverted) | 4 rows: the no-workspace fail-closed row, `…_leaves_a_recorded_url_lockfile_green`, `test_a_repository_npmrc_alone_cannot_declare_the_install_registry`, the no-declaration unit row |
| m2 | the port rule dropped from `is_canonical_registry` | the port row + `test_canonicality_requires_https_the_canonical_host_and_no_port` |
| m3 | the named unproven line reworded to `every recorded tarball URL is verified` | the byte-exact stdout row + the workspace-canonical row |
| m4 | the removed bare `citest.run_gate(SCRIPT)` live-lockfile read restored, repository lockfile absent | `test_repository_lockfile_passes_the_default_invocation` (original selector at base `ea54bc91`) |
| m5 | `registries:` scope routes ignored in the refusals (L3b) | `test_a_registry_route_for_a_scope_the_lockfile_uses_fails_closed_when_it_is_not_canonical` + the refusals unit row |
| m6 | the `registry:` route no longer required | the scoped-only row, the no-workspace row, the `.npmrc`-alone row + the refusals unit row |
| m7 | the committed workspace declaration rewritten to a mirror | `test_the_shipped_workspace_file_declares_the_canonical_registry_for_the_default_invocation` + the image row |
| m8 | the exit-0 testimony boundary dropped | 4 rows, including the shipped-workspace and scope-canonical rows |
| m9 | the declaration dropped from the Dockerfile `COPY` line (L3a) | `test_the_image_install_reads_the_committed_registry_declaration` |

`RepositoryIndependenceTests.test_the_suite_reads_no_repository_lockfile` runs `CheckTests`,
`ReaderTests`, `DifferentialTests`, `RegistryResolutionTests` and `ImageInstallTests` in a
copy with an unparseable repository lockfile and requires exit 0. The table above is not a
replacement mutation recipe; use the amended contract's selectors and three isolated m4 restorations.

Gate matrix on the delivered bytes:

| Input | Exit |
| --- | --- |
| main's lockfile (405 recorded URLs) | 0, `405 entries checked` |
| the five PR heads' lockfiles (#314 `894ef8cd`, #315 `924fc804`, #316 `febcc48d`, #317 `34e1c840`, #318 `51f5d86d`), zero recorded URLs each | 0 each, with the named line, the testimony and `install registry: registry=https://registry.npmjs.org/ (from repo pnpm-workspace.yaml: …)` |
| main's lockfile with one host rewritten to `ms-feed.pkgs.example` | 1, `1 of 405 …` |
| zero-URL lockfile with `--registry https://ms-feed.pkgs.example/`, and with `--registry ''` | 2 both |
| zero-URL lockfile, install-root workspace file declaring a mirror | 2, `  registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, canonical `registry:` plus `registries: { '@radix-ui': <mirror> }` — a scope the lockfile uses (`@radix-ui/react-dialog@1.0.0` is in `UNPROVEN_LOCKFILE`) | 2, `  @radix-ui:registry=https://ms-feed.pkgs.example/ is not registry.npmjs.org` |
| zero-URL lockfile, install root without workspace declarations (delivered oracle) | 2, old workspace-only missing-default reason |
| recorded-URL lockfile, install root without workspace declarations (delivered oracle) | 0, verdict unchanged plus old no-declaration context |

For the replacement use G and URL-neither (neither file declares a route), A/E (`.npmrc` default
with silent/absent workspace file), H/L (mixed sources in each direction), and the remaining RG
rows in the bound contract. Workspace-file absence alone is not a refusal.

## 6. Out of scope

- Install-level overrides outside the two files, including install flags and registry environment
  settings. The pinned evidence did not establish their precedence.
- The stale fourth-site sentence at `docs/TODO.md:556` (that workflow holds no gate invocation) and
  the still-open mirror-incident entry at `docs/TODO.md:546-563`.
- The two ungated installs (`ci.yml:711` `coverage-frontend`, `ci.yml:2060` `browser-fixture-linux`)
  stay ungated. This slice makes no registry-source claim for either.
- Integrity-hash verification, the canonical registry's own bytes, the dependency bumps themselves,
  and the Mix/Hex failures on #312/#313.

## 7. Evidence required before merge

Bind the frozen replacement to the reviewed amended contract. Independently run its §3 assertions
and named isolated mutants on scratch copies, retaining the actual failed assertions and the exact
output boundary. Then verify both guarded-context evidence legs in §5 for both contracts callers,
Control, Compose image and Compose host install: (1) unmodified shipped bytes and guarded outcomes,
and (2) pinned distinguishable-source controls covering neither, both and `.npmrc`-only declarations.
Keep the noncanonical used-scope refusal and COPY controls. Warm success, equal shipped defaults and
static COPY are not source witnesses; a fetch claim requires positive access evidence. Neither local
test success nor the historical table substitutes for independent Gate 2 verification.
