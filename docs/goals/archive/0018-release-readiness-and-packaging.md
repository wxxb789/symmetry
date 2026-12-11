# Goal 0018 — Release Readiness, Distribution Artifacts & v2 Operator Documentation

Status: **archived 2026-12-11** — implemented, gated, and merged with the Goal 0018 pull request;
independent review returned `VERDICT: APPROVED` (Gemini 4 Neon Round 2, 0 P0 / 0 P1 / 0 P2 / 0 P3).

## Context & Purpose

Symmetry v2 core capabilities (`0011`–`0017`) are complete and green on `main`, governed by
[`docs/design/README.md`](../../design/README.md) and [`docs/design/architecture-and-auth.md`](../../design/architecture-and-auth.md).
However, the repository is not yet releasable: there is no automated release workflow or
distributable `symmetryd` binary packaging, `docker/control.Dockerfile` and
`docker/daemon.Dockerfile` are not verified in CI after the Solid 2.0 (`0015`–`0016`) and
Elixir/Go/contracts (`0014`, `0017`) changes, there is no `CHANGELOG.md` or `.env.production.example`,
and the root READMEs and operator runbooks still describe pre-0.0.1 / v1 behavior.

This goal makes Symmetry v2 release-ready so a single maintainer can perform one live Entra ID
acceptance check and tag the first public release (`v2.0.0-alpha.1` or `v2.0.0`, per the tag
chosen at release time) with verified containers, reproducible cross-platform `symmetryd` binaries,
and accurate v2 deployment and onboarding documentation.

**Owner amendment (2026-12-11):** the tag choice recorded above is superseded — the first release
is `0.2.0` (tag `v0.2.0`) and later releases default to patch bumps, per
[Goal `0019`](../0019-first-release-live-acceptance-and-tag.md). The sentence above is kept as
recorded.

**Prerequisite:** Goals `0011`–`0017` accepted (all archived on `main`).

## Scope & Material Constraints

1. **Reproducible `symmetryd` versioning & cross-platform distribution:**
   - `symmetryd version` / `--version` reports a build-injected version (defaulting to a dev/source
     version when built locally, and accepting `-ldflags` injection for tagged releases) plus commit
     metadata where appropriate without breaking existing version-output contracts.
   - A tag-driven GitHub Actions release workflow (`.github/workflows/release.yml`) builds and
     publishes cross-platform `symmetryd` archives (`windows/amd64`, `linux/amd64`, `darwin/arm64`)
     with a `SHA256SUMS` manifest to GitHub Releases, and builds/pushes the production
     `symmetry-control` container image to GHCR (`ghcr.io/wxxb789/symmetry-control`) tagged from the
     release tag (and `symmetryd` container image if kept in `docker/daemon.Dockerfile`).
   - Release workflow triggers only on explicit `v*` tags (or manual `workflow_dispatch` dry-run
     without publishing) and requires zero long-lived static secrets beyond standard GitHub
     `GITHUB_TOKEN` (`contents: write`, `packages: write`).
2. **Verified production container builds & full-stack smoke:**
   - `docker/control.Dockerfile` (Solid 2.0 frontend build -> `control/priv/static/portal/` ->
     Elixir `mix release`), `docker/daemon.Dockerfile`, `compose.yaml`, and
     `compose.production.yaml` build and boot cleanly against PostgreSQL 18 without manual patching.
   - CI (`.github/workflows/ci.yml`) verifies both Docker image builds (`control.Dockerfile` and
     `daemon.Dockerfile`) on every PR/push so container regressions cannot land silently.
   - A deterministic full-stack smoke verification proves the built `control` release boots against
     PostgreSQL 18, runs `SymmetryControl.Release.migrate()`, serves `/portal` and `/healthz` (or
     the repo's health endpoint), enforces v2 auth / `410 protocol_retired` on `/api/v1/*`, and
     accepts a `symmetryd` status/probe check cleanly.
   - `.env.production.example` documents all required and optional production environment variables
     aligned with `compose.production.yaml` and `control/config/runtime.exs` (Entra ID, Cloak keys,
     PostgreSQL, optional Dreaming pricing/budget, and GitHub/ADO webhook settings) with safe
     placeholder values only (zero real secrets or host-specific paths).
3. **Accurate v2 documentation & runbook hygiene:**
   - `README.md` and `README_zh-cn.md` reflect Symmetry v2 as shipped (`0011`–`0017`): Solid 2.0
     Portal, Entra ID zero-secret auth, `symmetryd` install/enroll/serve workflow, `compose.yaml` /
     `compose.production.yaml` deployment, and honest release-candidate / first-release status
     (removing stale "pre-0.0.1" and "will land in Goal 0012/0015/0016" prose).
   - `CHANGELOG.md` summarizes the Symmetry v2 baseline cleanly for the first release.
   - Stale v1 runbooks under `docs/runbooks/` are either updated to accurate v2 commands/endpoints
     or archived cleanly with a concise v2 operator quickstart/deployment runbook covering Entra ID
     App Registration, `compose.production.yaml`, and `symmetryd` onboarding.
   - `docs/goals/rf-acc-pi-subject-hash-carrier.md` (if obsolete v1 carryover) is archived or
     clearly status-marked so `docs/goals/` stays tidy.
4. **Non-goals & boundaries:**
   - Do **not** cut or push a git release tag or publish a live GitHub Release during this goal;
     tagging happens after the owner's live Entra ID acceptance smoke.
   - Do **not** weaken any existing auth, scrubber, contract, or production runtime guard.
   - Follow standard parsers/ASTs for any YAML/workflow/JSON validation scripts (no complex regex
     parsing of structured formats).

## Done when

Verified evidence binds the exact commit under test; every item names the executable check that proves it.

1. **Build-injectable `symmetryd` version.** `symmetryd version` / `--version` supports `-ldflags`
   version injection while keeping local default builds and `daemon/cmd/symmetryd/main_test.go`
   passing (`go test -race -count=1 ./cmd/symmetryd`).
2. **Container images build cleanly.** Both `docker/control.Dockerfile` and
   `docker/daemon.Dockerfile` build cleanly from the repo root (verified locally or via CI Docker
   build job), and `.github/workflows/ci.yml` gates both Docker builds on PRs and `main`.
3. **Full-stack release smoke passes.** A deterministic smoke test/check proves the compiled
   production `control` release migrates a fresh PostgreSQL 18 database, boots, serves the built
   Solid 2.0 `/portal` assets, rejects `/api/v1/*` with `410`, and passes production auth-surface
   assertions (`scripts/ci/assert-prod-auth-surface.exs` + smoke transcript).
4. **Release workflow is valid and dry-run verified.** `.github/workflows/release.yml` parses
   cleanly as valid YAML, builds `windows/amd64`, `linux/amd64`, and `darwin/arm64` `symmetryd`
   binaries + `SHA256SUMS`, publishes GHCR container images with least-privilege permissions, and
   its local cross-compilation matrix (`GOOS=windows|linux|darwin`) is verified passing.
5. **Production env template matches runtime config.** `.env.production.example` covers every
   required and optional variable referenced by `compose.production.yaml` and
   `control/config/runtime.exs`, verified against `compose.production.yaml` via `docker compose
   -f compose.production.yaml --env-file .env.production.example config` (or equivalent structural
   check) with zero real secrets or host paths.
6. **v2 docs, changelog, and runbooks are consistent.** `README.md`, `README_zh-cn.md`,
   `CHANGELOG.md`, and `docs/runbooks/` reflect v2 accurately with zero stale "Goal 0012/0015/0016
   will land" or broken relative links.
7. **Repository gates.** After the last edit: `mix format --check-formatted`,
   `mix compile --warnings-as-errors`, `mix ecto.reset && mix test` on PostgreSQL 18; `gofmt -l .`
   empty, `go vet ./...`, `go test -race -count=1 ./...`; `GOOS=linux GOARCH=amd64 go build ./...`,
   `GOOS=darwin GOARCH=arm64 go build ./...`, `GOOS=windows GOARCH=amd64 go build ./...`;
   `pnpm --filter @symmetry/frontend typecheck && pnpm --filter @symmetry/frontend test && pnpm --filter @symmetry/frontend build`;
   `node contracts/scripts/check.mjs`; `bash scripts/ci/check-line-endings.sh`;
   `git diff --check origin/main..HEAD`; every maintained source file `<= 1,000` LOC.
8. **Stop & report rules.** If any required local tool (e.g., Docker daemon) is unavailable in the
   workspace, report it explicitly rather than fabricating container-build evidence; take and report
   reversible defaults for non-blocking choices, and end with a concise report pairing each
   Done-when item with its exact evidence.
