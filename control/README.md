# Symmetry Control

`control/` is the Phoenix control plane for Symmetry v2. It owns authentication,
authorization, workrooms, tasks, GDD runs, run fences, session archive search, Team
Dreaming claims and the PostgreSQL 18 state that binds organization-wide work.

## Portal build

The portal is **Solid 2.0** in `frontend/`. Build it from the repository root with the
pinned package manager before assembling a release:

```sh
mise exec pnpm@12.29.0 -- pnpm install --frozen-lockfile
mise exec pnpm@12.29.0 -- pnpm --filter @symmetry/frontend typecheck
mise exec pnpm@12.29.0 -- pnpm --filter @symmetry/frontend lint
mise exec pnpm@12.29.0 -- pnpm --filter @symmetry/frontend test
mise exec pnpm@12.29.0 -- pnpm --filter @symmetry/frontend build
```

The build stages hashed assets and `index.html` in `control/priv/static/portal/`.
`mix release` includes those files; `docker/control.Dockerfile` performs the same
frontend build in a disposable Node stage. Production needs no Node server or package
manager. Missing build output returns `503 portal_shell_not_built` rather than an
alternate workspace. HTML/session bootstrap are `no-store`; hashed assets are
`public, max-age=31536000, immutable`.

## Local development

```sh
cd control
mix deps.get
mix ecto.setup
mix phx.server
```

The schema is one baseline, split by domain under `priv/repo/migrations/`. There is no
upgrade chain before 1.0 ([ADR 0006](../docs/adr/0006-pre-1-0-no-compatibility.md)): a
schema change edits the baseline, and every existing database is then re-created with
`mix ecto.reset` (`MIX_ENV=test mix ecto.reset` for the test database, which `mix test`
creates and migrates when it is missing).

`mix test` deletes every committed row in its database. It refuses a database whose name
does not end in `_test` (plus the `MIX_TEST_PARTITION` number), so a `POSTGRES_DB` exported
for development makes it fail. The test role must be a PostgreSQL superuser, because the
cleanup sets `session_replication_role`.

The baseline records a fingerprint of its migration sources in `schema_identity`. For a
database with a different one, `SymmetryControl.Release.migrate()` refuses to run and
`/healthz/ready` returns `503`: drop and re-create the database.

The endpoint listens on `http://127.0.0.1:4000`. `/portal` serves the built Solid shell
and `/api/v2/*` exposes the v2 API.

Auth is zero-secret Microsoft Entra ID: browser authorization code + PKCE with an
`HttpOnly` session cookie, and Device Code Flow for daemon enrollment. A `:dev`/`:test`
bypass exists only in those environments and is absent from a `MIX_ENV=prod` build.

## Production

The production image is a `mix release` behind the Traefik v3 TLS edge in
`compose.production.yaml` (`SYMMETRY_TLS_MODE` selects the certificate mode);
PostgreSQL 18 is deployment-provided through `DATABASE_URL`.
The migration container runs `SymmetryControl.Release.migrate()` before `control`
starts.

```sh
cp .env.production.example .env.production
docker compose -f compose.production.yaml --env-file .env.production up -d --build
```

The full procedure, Entra App Registration settings, TLS and key rotation are in [`docs/runbooks/deployment.md`](../docs/runbooks/deployment.md). Daemon
installation and enrollment are in
[`docs/runbooks/symmetryd-onboarding.md`](../docs/runbooks/symmetryd-onboarding.md).

## Boundaries

- PostgreSQL 18 is authoritative. Phoenix Channels carry wake hints only; every
  consequential transition is an HTTP request with idempotency and fences.
- The control plane never executes coding agents. Machine-local execution, credentials
  and process trees belong to `symmetryd`.
- Wire contracts are canonical JSON Schema Draft 2020-12 in
  `contracts/generated/schemas/`, validated by `jsv` after a strict raw-JSON scan.
- Production refuses to boot with a present dev auth bypass, blank Entra IDs, an
  insecure public origin, an unspecified Cloak key id, or a malformed key ring.

See the repository [README](../README.md) and the [design decisions](../docs/design/README.md).
