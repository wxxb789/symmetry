# Goal 0021 — Multi-Mode Docker Packaging & Single-Container `symmetry-solo` Image

Status: **archived 2026-12-12** — implemented in `docker/solo.Dockerfile`, the `symmetry-solo`
PID 1 supervisor, `compose.solo.yaml`/`compose.bundled.yaml`, the three-image release workflow and
the zero-human solo lifecycle smoke; independent Opus 5.5 Stage 3 review returned
`VERDICT: APPROVED` (0 blocking findings), and the Codex P2 shutdown finding was fixed before
archival. Implementation and CI evidence are recorded in the Goal 0021 pull request.

## Context & Purpose

Symmetry v2 (`v0.2.0`, governed by [`docs/design/README.md`](../../design/README.md),
[`docs/design/architecture-and-auth.md`](../../design/architecture-and-auth.md), and
[`docs/design/quality.md`](../../design/quality.md)) currently ships `docker/control.Dockerfile` and
`docker/daemon.Dockerfile`, requiring an operator to wire a separate PostgreSQL 18 instance
alongside `control-migrate` and `control` in `compose.production.yaml` (or the multi-service dev
stack in `compose.yaml`). That topology fits shared production environments, but creates needless
setup friction for solo engineers and small teams who want a fast single-container deployment.

Per confirmed owner decision, **PGlite / WASM is dropped**: Symmetry stays strictly on real
**PostgreSQL 18** so single-user deployments exercise the exact same database engine, `uuidv7()`,
`GENERATED ALWAYS AS (...) STORED` FTS, partial GIN indexes, and Oban behavior as production.
Instead, this goal delivers a single-container **`symmetry-solo`** image (`docker/solo.Dockerfile`)
bundling real PostgreSQL 18 + `symmetry_control` with **1 persistent volume**, plus clean
multi-mode Docker/Compose wiring (solo, bundled-PG, and external-PG), release workflow publishing,
and 100% automated container smoke verification in CI.

**Prerequisite:** None strictly required on top of the accepted `v0.2.0` baseline (`0018`–`0019`) on
`main`. Under default serial execution, run after Goal `0020` so multi-mode Compose and
`symmetry-solo` inherit `0020`'s database configuration conventions cleanly.

## Scope, Constraints & Non-Goals

### Confirmed Owner Decisions (Non-Negotiable)

1. **PostgreSQL 18 stays strictly PostgreSQL 18.** Do **not** downgrade to PostgreSQL 16 or 17 in
   any image or Compose mode.
2. **PGlite is DROPPED.** Do **not** add, embed, or mention PGlite/WASM as a supported or fallback
   mode. Solo onboarding uses real PostgreSQL 18 inside `docker/solo.Dockerfile`.
3. **Single-container `symmetry-solo` (`docker/solo.Dockerfile`) with 1 persistent volume.**
   Bundles real PostgreSQL 18 + the production `symmetry_control` release (with built Solid 2.0
   `/portal` assets and `contracts/`) into one image requiring only a single persistent volume for
   durable state across restarts and upgrades.
4. **Zero-human automated verification.** Every claim is verified by 100% automated Docker build
   and container smoke checks in CI (`bun run .harness/check.ts --group containers`).
5. **Harness & scripting convention.** All JS-ecosystem harness, E2E, and release verification
   scripts MUST be strict TypeScript on Bun (`bun test` / `bun run .harness/check.ts` with
   `tsconfig.harness.json`); add no new `.sh`, `.js`, or `.mjs` harness/E2E/release scripts. Every
   hand-written maintained source file MUST stay `<= 1,000 LOC`. (This no-`.sh` ban applies to
   JS-ecosystem harness/E2E/release scripts; inside `docker/solo.Dockerfile`, prefer a small
   compiled PID 1 supervisor binary such as Go or another clean non-shell supervisor over a shell
   script; a minimal POSIX entrypoint is permitted only if a compiled supervisor is not chosen.)

### Material Functional Boundaries

1. **`symmetry-solo` container image (`docker/solo.Dockerfile`):**
   - Bundles real PostgreSQL 18 and the compiled `MIX_ENV=prod` `symmetry_control` release +
     `priv/static/portal/` + `contracts/` with immutable `/app` artifacts (matching
     `docker/control.Dockerfile`'s hardening posture).
   - Requires only **1 persistent volume** (e.g., `/var/lib/symmetry` or equivalent single mount)
     holding the PostgreSQL 18 data directory and any container-local persistent state.
   - **PG 18 `PGDATA` layout & non-root volume ownership:** Pre-create the single persistent volume
     mount point (e.g., `/var/lib/symmetry`) and its `0700` `PGDATA` subdirectory using a PG 18
     major-version layout (e.g., `/var/lib/symmetry/pgdata/18`, avoiding the PG 18+
     `/var/lib/postgresql/data` mount-root layout pitfall) owned by the deterministic non-root
     runtime UID/GID (`65532:65532`) inside the image so fresh Docker named volumes inherit
     non-root ownership and initialize out-of-the-box without root-at-runtime privilege escalation.
   - Cold start idempotently initializes PostgreSQL 18 when the volume is empty, starts PostgreSQL
     18 bound strictly to container-local loopback / Unix socket (never listening on external
     interfaces or publishing port 5432), automatically executes
     `SymmetryControl.Release.migrate()`, and launches `symmetry_control` on `PORT` (default
     `4000`).
   - **Internal PG 18 auth & `DATABASE_URL` wiring:** Configure container-local PostgreSQL 18
     authentication cleanly (e.g., local Unix socket `peer`/`trust` auth or a random loopback
     password generated on cold init and stored inside the single volume with `0600` permissions)
     and wire the corresponding internal `DATABASE_URL` / connection config into
     `SymmetryControl.Release.migrate()` and `symmetry_control` without requiring operator DB
     secrets, without leaking secrets to logs, and without breaking Goal `0020` or
     `control/config/runtime.exs` validation.
   - Subsequent starts on an existing volume reuse the persisted cluster without re-initializing or
     wiping data, still running idempotent `SymmetryControl.Release.migrate()` before serving
     traffic.
   - Clean PID 1 supervision and signal handling: `SIGTERM` and `SIGINT` stop `symmetry_control`
     first, shut down PostgreSQL 18 gracefully (avoiding dirty crash-recovery on normal container
     stop), reap child processes cleanly, and exit deterministically. If either PostgreSQL 18 or
     `symmetry_control` crashes fatally, the container exits non-zero rather than lingering
     half-alive.
   - Least-privilege / deterministic non-root runtime layout (no running `symmetry_control` or
     PostgreSQL as `root`; deterministic UID/GID handling for the single persistent volume).
   - Declares a `HEALTHCHECK` proving `symmetry_control` is serving `/healthz` and the local
     PostgreSQL 18 instance is ready.
   - Preserves every v2 production security guard: no dev auth bypass in `MIX_ENV=prod`,
     `410 protocol_retired` on `/api/v1/*`, Entra ID config enforcement, Cloak key ring
     validation, and HTTPS `SYMMETRY_PUBLIC_ORIGIN` enforcement (retaining only the existing
     explicit loopback-only `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN=1` opt-in).
2. **Multi-mode Docker & Compose wiring:**
   - Provide clean, documented Compose entrypoints/profiles covering the three runtime modes:
     - **Solo:** single `symmetry-solo` container + 1 persistent volume;
     - **Bundled PG:** separate `postgres:18*` + `control-migrate` + `control` containers;
     - **External PG:** `control-migrate` + `control` against an operator-supplied PG 18
       (`compose.production.yaml`).
   - Keep existing `compose.yaml`, `compose.production.yaml`, and `e2e/compose.e2e.yaml` (J1–J6)
     working without regression.
3. **CI, release workflow & runbook integration:**
   - Add `docker/solo.Dockerfile` build and automated lifecycle smoke checks to
     `.harness/checks/containers.ts` (`--group containers`).
   - Add `ghcr.io/wxxb789/symmetry-solo` build and tag-only GHCR push (`<version>` and `:latest` on
     stable `v*` tags; dry-run on `workflow_dispatch`; `GITHUB_TOKEN` only) to
     `.github/workflows/release.yml`, and update `.harness/checks/release-assets.ts` (`--group
     release`) to enforce parity across all three images (`control`, `daemon`, `solo`).
   - Update `docs/runbooks/deployment.md` (and root README quickstart references as appropriate) to
     document `symmetry-solo` 1-volume deployment and mode selection clearly.

### Explicit Non-Goals

- No PGlite/WASM and no PostgreSQL downgrade.
- No Traefik v3 reverse-proxy migration or removal of `docker/edge-nginx.conf` (deferred to Goal
  `0022`).
- No Kubernetes Helm chart or multi-replica clustering changes (deferred to Goal `0023`).
- No multi-node HA, automated backup scheduling, or streaming replication inside `symmetry-solo`.

## Done when

Verified evidence binds the exact commit under test; every item names the executable proof run
after the final edit.

1. **`symmetry-solo` builds cleanly.** `docker/solo.Dockerfile` builds from the repo root with
   real PostgreSQL 18, compiled `symmetry_control` + Solid 2.0 `/portal` assets, immutable `/app`,
   least-privilege runtime execution, and a working `HEALTHCHECK`.
2. **Automated `symmetry-solo` lifecycle & persistence smoke passes in CI (`--group containers`).**
   A strict TypeScript + Bun check wired into `.harness/checks/containers.ts` proves against a real
   single persistent Docker volume:
   - **Cold boot:** container initializes PG 18, runs `SymmetryControl.Release.migrate()`, and
     becomes healthy (`docker inspect` health status + `GET /healthz` returning `status: "ok"` and
     the package version read dynamically from `control/mix.exs` rather than hardcoding
     `"0.2.0"`);
   - **HTTP & security surface:** `GET /portal` returns `200` with built JS/CSS assets of expected
     MIME types, `POST /api/v1/runs` returns `410 protocol_retired`, `GET /api/v2/auth/config`
     matches configured Entra IDs, and PostgreSQL is unreachable from outside the container;
   - **Graceful shutdown & restart persistence:** durable data written in PostgreSQL 18 survives a
     `docker stop` (`SIGTERM`, verifying clean exit and graceful PostgreSQL shutdown with no
     unclean-shutdown recovery error) followed by `docker start` / recreate against the **same
     single persistent volume**, and `/healthz` + `/portal` pass again after restart;
   - **Fail-closed crash behavior:** killing either managed child process causes the container to
     terminate non-zero rather than staying stuck in a zombie/half-up state (verified in the smoke
     or dedicated container lifecycle test).
3. **Multi-mode Compose validation & existing E2E pass.** `docker compose ... config --quiet`
   succeeds for solo, bundled-PG, and external-PG modes, and the full `--group containers` suite
   (including `control`, `daemon`, `solo` builds, release smoke, and J1–J6 full-stack E2E) passes.
4. **Release workflow & audit parity.** `.github/workflows/release.yml` builds and tag-publishes
   `ghcr.io/wxxb789/symmetry-solo` alongside `symmetry-control` and `symmetryd` using only
   `GITHUB_TOKEN`, and `bun run .harness/check.ts --group release` passes with three-image parity.
5. **Operator docs updated.** `docs/runbooks/deployment.md` accurately documents `symmetry-solo`
   1-volume usage and compares solo, bundled-PG, and external-PG deployment modes with zero broken
   links or PGlite references.
6. **Repository gates green.** After the last edit:
   - `bun run .harness/check.ts --group release` passes;
   - `bun run .harness/check.ts --group hygiene` passes;
   - `bun run .harness/check.ts --group containers` passes (if Docker is unavailable in a local
     workspace, report that boundary explicitly without fabricating container evidence);
   - every hand-written maintained source file is `<= 1,000 LOC` and zero new `.sh`/`.mjs`/`.js`
     harness/E2E/release scripts were added.
7. **Stop & report rules.** If any user-only input is missing at the start of the run, stop and
   report the exact item immediately. For non-blocking implementation choices (such as exact volume
   mount path, internal supervisor mechanism, or Compose file vs. profile layout), take reversible
   defaults and report them, stopping only for irreversible or out-of-bounds decisions. End with a
   concise report pairing each `Done when` item above with its exact commit SHA, executed command,
   and observed outcome.
