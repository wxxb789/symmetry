# Goal 0020 — Cloud-Managed PostgreSQL 18 Authentication & TLS Hardening

Status: **archived 2026-12-12** — implementation and evidence are recorded in the Goal 0020 pull
request (PR #405); independent Opus 5.5 Stage 3 re-review returned `VERDICT: APPROVED` (0 blocking
findings).

## Context & Purpose

Symmetry v2's `v0.2.0` release (`0018`–`0019`, governed by [`docs/design/README.md`](../../design/README.md),
[`docs/design/architecture-and-auth.md`](../../design/architecture-and-auth.md), and
[`docs/design/quality.md`](../../design/quality.md)) runs against PostgreSQL 18 via plain
`DATABASE_URL` or `POSTGRES_*` environment variables in `control/config/runtime.exs`, with no TLS
mode selection, no custom CA bundle verification, and no short-lived IAM/cloud-identity credential
refresh.

All five target managed database clouds — **Azure Database for PostgreSQL Flexible Server**, **AWS
RDS for PostgreSQL**, **Google Cloud SQL for PostgreSQL**, **Alibaba Cloud ApsaraDB RDS for
PostgreSQL**, and **Snowflake Postgres** — support **PostgreSQL 18** natively and require verified
TLS connections (often with cloud-specific root CAs) and, increasingly, passwordless short-lived
IAM/workload-identity tokens in place of static passwords.

This goal makes `control` production-ready for cloud-managed PostgreSQL 18 across all five
providers with fail-closed TLS verification, flexible URL or split `PG*` configuration, pluggable
dynamic token authentication, identical TLS/auth handling during `SymmetryControl.Release.migrate()`,
and 100% automated CI verification without requiring live cloud accounts or human click-throughs.
It is the first goal in the `0020`–`0023` cloud and deployment-readiness series.

**Prerequisite:** None. Builds directly on the accepted `v0.2.0` baseline (`0018`–`0019`) on
`main`.

## Scope, Constraints & Non-Goals

### Confirmed Owner Decisions (Non-Negotiable)

1. **PostgreSQL 18 stays strictly PostgreSQL 18.** Do **not** downgrade to PostgreSQL 16 or 17;
   preserve all PG 18 features (`uuidv7()`, `GENERATED ALWAYS AS (...) STORED` `tsvector`, partial
   GIN indexes, and `migration_lock: :pg_advisory_lock`).
2. **PGlite is dropped.** Do **not** mention, add, or prototype PGlite/WASM.
3. **Zero-human automated verification.** Every requirement is verified by 100% automated unit,
   integration, and CI tests with zero manual cloud click-throughs and zero live cloud secrets.
4. **Harness & scripting convention.** Any new or updated JS-ecosystem harness/E2E/release script
   MUST use strict TypeScript on Bun (`bun test` / `bun run .harness/check.ts`, typechecked via
   `tsconfig.harness.json`); add no new `.sh`, `.js`, or `.mjs` scripts. Every hand-written
   maintained source file MUST stay `<= 1,000 LOC`.

### Material Functional Boundaries

1. **Flexible connection & fail-closed TLS configuration (`control`):**
   - Accept either `DATABASE_URL` (honoring standard PostgreSQL TLS query parameters where present)
     or split `PG*` / explicit database connection and TLS environment variables, with explicit,
     deterministic precedence and fail-closed startup errors on contradictory or malformed inputs.
   - Support all standard PostgreSQL TLS modes: `disable`, `prefer`, `require`, `verify-ca`, and
     `verify-full`.
   - Support a custom PEM CA bundle path (for cloud-provider root CAs) and enforce strict certificate
     chain validation under `verify-ca` and strict certificate + SNI/hostname matching under
     `verify-full`, with zero silent fallback to weaker modes.
   - Keep existing `MIX_ENV=dev`, `MIX_ENV=test`, `compose.yaml`, and `e2e/compose.e2e.yaml`
     workflows working cleanly without weakening production defaults or guards.
2. **Pluggable dynamic IAM / short-lived token authentication:**
   - Dynamic token refresh MUST hook Postgrex per-connection credential resolution (e.g., Ecto
     `Repo` `configure` callback or Postgrex `{Module, :function, args}` password MFA), NOT
     one-time boot evaluation in `control/config/runtime.exs`.
   - Support static password authentication (default, backward compatible) alongside a clean
     pluggable dynamic password/token provider for PostgreSQL connections that refreshes
     short-lived credentials before expiry across connection pool churn and reconnects without
     restarting `control`.
   - Cover credential-acquisition patterns needed across all five target clouds without pulling
     heavy vendor SDK dependencies into `control`:
     - Azure Entra Managed Identity / Workload Identity token acquisition (Azure Flexible Server),
     - AWS RDS IAM SigV4 auth token generation (AWS RDS),
     - GCP metadata / workload-identity OAuth2 token acquisition (Google Cloud SQL), and
     - a generic token-file / HTTP / pluggable provider seam that cleanly supports Alibaba Cloud
       RDS, Snowflake Postgres, and external token-refresh sidecars.
   - Leave internal module decomposition, refresh margin/caching policy, and exact variable names
     to the executing agent, provided every production runtime variable maintains strict parity
     with `compose.production.yaml`, `.env.production.example`, and
     `.harness/checks/release-assets.ts`.
3. **Startup, migration & diagnostics parity:**
   - `SymmetryControl.Release.migrate()` and the supervised `SymmetryControl.Repo` pool MUST share
     the exact same TLS and dynamic-auth configuration path.
   - Startup, TLS handshake, certificate-verification, and token-acquisition failures MUST surface
     clear, actionable diagnostics while strictly redacting passwords, bearer tokens, private keys,
     and credentials embedded in `DATABASE_URL`.
   - Preserve `POOL_SIZE` configurability and existing production runtime guards
     (`control.auth-surface`, `control.runtime-guards`).
4. **Operator documentation & production template parity:**
   - Update `.env.production.example`, `compose.production.yaml`,
     `.harness/checks/release-assets.ts`, and `docs/runbooks/deployment.md` so operators have clear
     configuration guidance for managed PostgreSQL 18 across Azure Flexible Server, AWS RDS, GCP
     Cloud SQL, Alibaba Cloud RDS, and Snowflake Postgres.
5. **Real TLS-enabled PostgreSQL 18 CI test surface:**
   - `.github/workflows/ci.yml` currently runs the `control` job's `postgres:18` service without
     SSL enabled, and `.harness/checks/control.ts` runs `mix test` against that service. To avoid
     weakening TLS verification or deadlocking CI, the executing agent may either enable SSL with
     an ephemeral certificate mount/configuration on the `ci.yml` `postgres:18` service (preserving
     plain-TCP compatibility for existing tests where needed), OR run the real TLS-enabled
     `postgres:18` verification under `--group containers` against an ephemeral TLS-enabled
     `postgres:18` container paired with loopback `SSLRequest` / TLS handshake and
     certificate-verification tests under `--group control`.

### Execution Notes & Repository Traps

- **`release-assets.ts` parity rules:** `.harness/checks/release-assets.ts` extracts
  `control/config/runtime.exs` environment variables via narrow regexes, skips `POSTGRES_*`, and
  requires every other variable read in `runtime.exs` to be both documented in
  `.env.production.example` and forwarded in both `control` and `control-migrate` in
  `compose.production.yaml` (which currently enforces `${DATABASE_URL:?DATABASE_URL is required}`).
  Update `.harness/checks/release-assets.ts` intentionally when introducing optional split `PG*` /
  TLS / cloud-auth variables so parity checks stay strict and accurate.
- **`control.ts` `PRODUCTION_ENV` compatibility:** `MIX_ENV=prod` DB config validation MUST keep
  `.harness/checks/control.ts` (`control.prod-compile`, `control.auth-surface`, and
  `control.runtime-guards`, whose `PRODUCTION_ENV` currently omits `DATABASE_URL` and `PG*`)
  passing cleanly — either by documenting deterministic precedence with the existing `POSTGRES_*`
  fallback or by explicitly updating `PRODUCTION_ENV` in `.harness/checks/control.ts` if DB config
  becomes mandatory in `MIX_ENV=prod`.
- **Erlang/OTP 29 `:ssl` verification semantics:** `verify-full` requires `verify: :verify_peer`,
  `cacertfile` (or `:public_key.cacerts_get()` for system CAs),
  `server_name_indication: String.to_charlist(host)`, and
  `customize_hostname_check: [match_fun: :public_key.pkix_verify_hostname_match_fun(:https)]`,
  whereas `verify-ca` enforces CA chain validation (`verify: :verify_peer` + CA bundle) while
  explicitly disabling hostname verification.

### Explicit Non-Goals

- No downgrade from PostgreSQL 18 and no PGlite/WASM.
- No changes to Entra ID user/daemon authentication (`SymmetryControl.Accounts.Entra*`) or v2 wire
  contracts (`contracts/v2/`).
- No cloud infrastructure provisioning (Terraform/Bicep/Pulumi) or live cloud test accounts in CI.
- No `symmetry-solo` image (Goal `0021`), Traefik v3 gateway (Goal `0022`), or Kubernetes Helm
  chart (Goal `0023`).

## Done when

Verified evidence binds the exact commit under test; every item names the executable proof run
after the final edit.

1. **TLS modes & CA verification proven against real PostgreSQL 18.** Automated tests exercised in
   CI — either directly in `bun run .harness/check.ts --group control` against a TLS-enabled
   `postgres:18` service configured in `.github/workflows/ci.yml`, OR via an ephemeral TLS-enabled
   `postgres:18` container under `bun run .harness/check.ts --group containers` paired with
   loopback `SSLRequest`/TLS handshake tests under `--group control` — prove `disable`, `prefer`,
   `require`, `verify-ca`, and `verify-full` against a real TLS-enabled PostgreSQL 18 instance with
   an ephemeral CA and server certificate:
   - valid CA + matching hostname succeeds under `verify-full`;
   - mismatched hostname fails under `verify-full` and succeeds under `verify-ca`;
   - untrusted CA fails under both `verify-ca` and `verify-full`;
   - invalid TLS mode or unreadable/missing CA bundle fails fast at startup with a clear diagnostic.
2. **Dynamic IAM / token refresh proven deterministically.** Automated unit and integration tests
   against local loopback token servers / deterministic credential fixtures (zero live cloud calls)
   prove:
   - initial connection establishment authenticates via dynamically acquired tokens for the
     supported provider modes (Azure MI/WI, AWS RDS SigV4, GCP token, and generic token-file/hook
     seam);
   - token expiry/rotation transparently refreshes credentials for subsequent pool connections and
     reconnects without restarting `control`;
   - token-provider errors fail closed with actionable, secret-free diagnostics.
3. **Migration & runtime parity.** An automated test proves `SymmetryControl.Release.migrate()`
   runs all PostgreSQL 18 migrations (including the v2 baseline under
   `control/priv/repo/migrations/`) over enforced TLS (`verify-full` with custom CA) and dynamic
   auth through the exact same Repo configuration path used by `SymmetryControl.Application`.
4. **Credential redaction & runtime guard integrity.** Automated tests prove passwords, bearer
   tokens, and `DATABASE_URL` userinfo are never emitted in configuration or connection error
   diagnostics, and existing `control.auth-surface` and `control.runtime-guards` checks pass
   unchanged in strictness.
5. **Production config & documentation parity.** `bun run .harness/check.ts --group release` passes
   with full parity across `control/config/runtime.exs`, `compose.production.yaml`, and
   `.env.production.example`, and `docs/runbooks/deployment.md` accurately documents managed PG 18
   TLS and IAM/token configuration for the five target clouds.
6. **Repository gates green.** After the last edit:
   - `bun run .harness/check.ts --group control` passes;
   - `bun run .harness/check.ts --group release` passes;
   - `bun run .harness/check.ts --group hygiene` passes;
   - `bun run .harness/check.ts --group containers` passes when Docker is available locally (if
     Docker is unavailable in the local workspace, report that boundary explicitly rather than
     fabricating container evidence);
   - every hand-written maintained source file is `<= 1,000 LOC` and zero new `.sh`/`.mjs`/`.js`
     harness scripts were added.
7. **Stop & report rules.** If any user-only input is missing at the start of the run, stop and
   report the exact item immediately. For non-blocking implementation choices (such as exact env
   var naming, internal module structure, or token refresh lead time), take reversible defaults and
   report them, stopping only for irreversible or out-of-bounds decisions. End with a concise
   report pairing each `Done when` item above with its exact commit SHA, executed command, and
   observed outcome.
