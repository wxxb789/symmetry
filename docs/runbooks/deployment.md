# Production deployment (Symmetry v2)

Status: **current operator runbook** for the v2 production topology. The fixed
architecture is [`../design/architecture-and-auth.md`](../design/architecture-and-auth.md);
the checks CI runs are listed in [`../design/quality.md`](../design/quality.md).

This runbook covers deploying `compose.production.yaml` with a deployment-provided
PostgreSQL 18 database and an existing Microsoft Entra ID App Registration. It does not
prove the live Entra tenant acceptance; that check is recorded as an external-environment
gap in [Goal `0019`](../goals/archive/0019-first-release-live-acceptance-and-tag.md).

## 1. Prerequisites

- A Linux host with Docker Engine and Compose v2.
- A PostgreSQL 18 database reachable from the Compose `database` network, with a role
  and database for Symmetry. Managed deployments additionally need the provider's root
  CA bundle (§4) and, for passwordless access, the provider identity settings (§4).
- A DNS name (for example `symmetry.example.com`) and a TLS certificate/key for it.
- An Entra App Registration created with the settings in §2.
- The release tag or image version you intend to run, for example
  `ghcr.io/wxxb789/symmetry-control:0.2.0`. `compose.production.yaml` builds this
  checkout by default; set `SYMMETRY_CONTROL_IMAGE` in `.env.production` to run a
  published image instead.

The control plane listens on port `4000` only inside the Compose networks; Nginx
(`edge`) publishes `${SYMMETRY_HTTP_PORT}` and `${SYMMETRY_HTTPS_PORT}`.

## 2. Microsoft Entra ID App Registration

Create one **public client** app (no client secret) with a fixed tenant authority
`https://login.microsoftonline.com/<ENTRA_TENANT_ID>/v2.0`.

1. **Authentication → Add a platform → Single-page application.** Redirect URI:
   `https://<PHX_HOST>/portal/auth/callback`. Do not use a Web or public-client
   redirect URI for this callback; Entra rejects browser PKCE POSTs there.
2. **Authentication → Allow public client flows: Yes.** Required for the daemon's
   RFC 8628 Device Code Flow.
3. **Expose an API.** Set the Application ID URI to `api://<ENTRA_CLIENT_ID>` and add
   the delegated scope `Instance.Enroll`.
4. **Manifest.** Set `api.requestedAccessTokenVersion: 2` so Entra issues
   `ver: "2.0"` API access tokens with the pinned `aud` and `scp`.
5. **API permissions → Grant admin consent** for that delegated scope.
6. Optional: set `ENTRA_REQUIRED_GROUP_ID` to an Entra group id that every team member
   must belong to. `ENTRA_ALLOWED_TENANT_IDS` is not a multi-tenant switch: the control
   plane pins one tenant and fails to boot when the list names more than one id. Leave it
   empty or repeat `ENTRA_TENANT_ID`; per-tenant signing-key issuer pinning
   ([`../design/architecture-and-auth.md`](../design/architecture-and-auth.md)) is a
   design target, not implemented behavior.

Browser sign-in uses authorization code + PKCE and an `HttpOnly` session cookie. Daemon
enrollment requests `scope = api://<ENTRA_CLIENT_ID>/Instance.Enroll` and redeems a
delegated v2 API token; browser ID tokens are rejected as enrollment credentials.

## 3. Prepare the environment file

```sh
cp .env.production.example .env.production
```

Replace every placeholder. Required values:

| Variable | Meaning |
| --- | --- |
| `DATABASE_URL` | PostgreSQL 18 URL, e.g. `postgresql://symmetry:<password>@db.internal:5432/symmetry_control`; or leave empty and set `PGHOST`/`PGDATABASE`/`PGUSER` (plus `PGPORT`, `PGPASSWORD`) |
| `PGSSLMODE` | `disable`, `prefer`, `require`, `verify-ca`, or `verify-full`; production defaults to `verify-full` |
| `PGSSLROOTCERT` | Container path of the cloud-provider root CA bundle; required by `verify-ca`/`verify-full` |
| `PHX_HOST` | Public hostname, without scheme |
| `SECRET_KEY_BASE` | Phoenix secret, at least 64 bytes: `openssl rand -base64 48` |
| `SYMMETRY_PUBLIC_ORIGIN` | `https://<PHX_HOST>`; production refuses non-HTTPS |
| `ENTRA_TENANT_ID`, `ENTRA_CLIENT_ID` | App Registration identity |
| `SYMMETRY_CLOAK_PRIMARY_KEY_ID` | New explicit key id, e.g. `release-2026-12` |
| `SYMMETRY_CLOAK_PRIMARY_KEY` | Base64 of exactly 32 bytes: `openssl rand -base64 32` |
| `SYMMETRY_TLS_CERT_FILE`, `SYMMETRY_TLS_KEY_FILE` | Absolute host paths mounted read-only into the edge |

Optional settings are documented in the same template: `POOL_SIZE`,
`ENTRA_REQUIRED_GROUP_ID`, `ENTRA_ALLOWED_TENANT_IDS` (same tenant only),
`ENTRA_JWKS_URL`, `ENTRA_ISSUER`, Team Dreaming model/pricing, PR review automation, and
webhook trusted proxies. Leave unset values empty. `SYMMETRY_CONTROL_IMAGE` selects the
control-plane image tag and defaults to `ghcr.io/wxxb789/symmetry-control:latest`.

Never set `SYMMETRY_DEV_AUTH_BYPASS` or `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN` in
production. The release refuses to boot with a present dev bypass, blank Entra IDs, an
insecure public origin, an unspecified Cloak key id, or a malformed key ring.


## 4. Managed PostgreSQL 18 connection, TLS and identity

The control plane accepts exactly one connection source. `DATABASE_URL` and the split
`PGHOST`/`PGPORT`/`PGDATABASE`/`PGUSER`/`PGPASSWORD` variables cannot be combined, and
contradictory TLS settings (`PGSSLMODE` vs. a URL `sslmode`, or two different CA paths)
refuse to boot. `MIX_ENV=prod` refuses to start without one of the two sources; there is
no implicit localhost fallback.

TLS modes map directly to libpq semantics. `verify-ca` validates the certificate chain
and deliberately skips hostname verification; `verify-full` additionally requires the
server certificate to match the connection hostname. Both require a readable PEM CA
bundle and never fall back to a weaker mode. The default mode in production is
`verify-full`. URL TLS parameters are honored too:

```sh
DATABASE_URL='postgresql://symmetry:<password>@db.internal:5432/symmetry_control?sslmode=verify-full&sslrootcert=/etc/symmetry/postgres-ca/root.pem'
```

`compose.production.yaml` mounts `${SYMMETRY_DB_CA_DIR}` (default `./docker/postgres-ca`)
read-only at `/etc/symmetry/postgres-ca`, so place the provider bundle there and point
`PGSSLROOTCERT` at the container path. `control-migrate` uses the identical configuration,
so migrations cannot bypass TLS or dynamic credentials.

### Dynamic IAM / short-lived tokens

Set `SYMMETRY_DB_AUTH_PROVIDER` to replace the static password with a token resolved
before every connection attempt. Tokens are cached until five minutes before their
advertised expiry, then refreshed, so pool churn and reconnects never reuse an expired
credential and `control` never restarts for a rotation. A password embedded in
`DATABASE_URL` is rejected while a dynamic provider is selected.

| Provider | Target service | Required settings |
| --- | --- | --- |
| `azure` | Azure Database for PostgreSQL Flexible Server | System-assigned IMDS managed identity requires no extra settings (set `SYMMETRY_DB_AZURE_CLIENT_ID` for a user-assigned identity); workload identity requires `SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE`, `SYMMETRY_DB_AZURE_TENANT_ID`, and `SYMMETRY_DB_AZURE_CLIENT_ID`. The database role must be the Entra principal and the token audience is `https://ossrdbms-aad.database.windows.net`. |
| `aws` | AWS RDS for PostgreSQL | `AWS_REGION`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` (and `AWS_SESSION_TOKEN` for temporary credentials). The database user must have `rds_iam`; the provider mints the 15-minute SigV4 token per connection. |
| `gcp` | Google Cloud SQL for PostgreSQL | Cloud SQL IAM database authentication via the metadata server or a workload-identity sidecar. `SYMMETRY_DB_GCP_METADATA_URL` defaults to `http://metadata.google.internal`; `SYMMETRY_DB_GCP_SERVICE_ACCOUNT` defaults to `default`. |
| `token_file` | Alibaba Cloud ApsaraDB RDS, Snowflake Postgres, refresh sidecars | `SYMMETRY_DB_TOKEN_FILE` names a file whose trimmed contents are the password. A JWT `exp` claim shortens the cache; a sidecar can rewrite the file in place. |
| `http` | Internal token-refresh sidecars | `SYMMETRY_DB_TOKEN_URL` returns `{"access_token": "...", "expires_in": 3600}` (or `token`/`expires_on`). Response bodies are never logged. |

Token acquisition and TLS failures fail closed with diagnostics that never print
passwords, bearer tokens, private keys, or `DATABASE_URL` userinfo. The same applies to
the migration container, which shares the runtime configuration path.

## 5. Validate before starting

```sh
docker compose -f compose.production.yaml --env-file .env.production config --quiet
```

Then review the rendered `control` environment in the resolved configuration:

```sh
docker compose -f compose.production.yaml --env-file .env.production config
```

The `control-migrate` service runs `SymmetryControl.Release.migrate()` once and must
exit `0` before `control` starts (`service_completed_successfully`).

The `control` image declares a `HEALTHCHECK` on `/healthz` at its `PORT` (default `4000`), and
`edge` waits for `condition: service_healthy`, so `up -d` returns once the control plane answers
the probe (allow roughly 40 s past boot) instead of serving `502` during startup.

## 6. Start and verify

```sh
docker compose -f compose.production.yaml --env-file .env.production up -d --build
docker compose -f compose.production.yaml --env-file .env.production ps -a
```

`--build` compiles the control-plane image from this checkout. To run the
`SYMMETRY_CONTROL_IMAGE` tag as published instead, pull it and start without `--build`:

```sh
docker compose -f compose.production.yaml --env-file .env.production pull control control-migrate
docker compose -f compose.production.yaml --env-file .env.production up -d
```

The checkout still supplies `compose.production.yaml`, `.env.production`, and
`docker/edge-nginx.conf`, which the edge mounts.

Verify the public surface:

```sh
curl -fsS https://<PHX_HOST>/healthz
curl -fsS -o /dev/null -w '%{http_code}\n' https://<PHX_HOST>/portal
curl -fsSI https://<PHX_HOST>/portal \
  | grep -Ei '^(content-security-policy|x-frame-options|x-content-type-options|referrer-policy|strict-transport-security):'
curl -s -o - -w '\n%{http_code}\n' -X POST https://<PHX_HOST>/api/v1/anything
```

Expected: `/healthz` returns `{"status":"ok","version":"0.2.0"}`, `/portal` returns `200`
with the built Solid shell and all five edge security headers, and `/api/v1/*` returns
`410` with `{"error":"protocol_retired"}` before any body parsing.

Open `https://<PHX_HOST>/portal`, complete the Entra PKCE sign-in, and enroll the first
daemon with [`symmetryd-onboarding.md`](symmetryd-onboarding.md).

## 7. Upgrade

1. Back up the PostgreSQL database and record the current image tag.
2. Set `SYMMETRY_CONTROL_IMAGE` to the new tag, then run `docker compose pull control
   control-migrate` (with `-f compose.production.yaml --env-file .env.production`), or
   rebuild from source with `up -d --build`. Release tags are `v0.2.0` and later patch
   bumps (`v0.2.1`, ...); the image tag drops the leading `v`.
3. `docker compose -f compose.production.yaml --env-file .env.production up -d`
   — the migration container applies the new migrations before `control` restarts.
4. Re-run the §6 checks and one daemon `symmetryd status`.

Migrations are forward-only. There is no supported downgrade path before the first
tagged release; restoring the database backup is the rollback.

## 8. Cloak key rotation

`SYMMETRY_CLOAK_PRIMARY_KEY` / `_ID` decrypt team credentials; retired keys remain
decrypt-only.

1. Move the current primary id/key into `SYMMETRY_CLOAK_RETIRED_KEY_IDS` /
   `SYMMETRY_CLOAK_RETIRED_KEYS` (comma-separated, one id per key).
2. Set a new distinct `SYMMETRY_CLOAK_PRIMARY_KEY_ID` and a new 32-byte
   `SYMMETRY_CLOAK_PRIMARY_KEY`.
3. Restart the stack and verify sign-in and one credential-backed run.
4. Keep retired keys until no ciphertext tagged with them remains.

The release refuses a mismatched id/key count or a key that does not decode to 32 bytes.

## 9. Limits

- This topology is single-host Compose; it does not configure a managed database,
  backups, or log shipping.
- TLS certificate renewal and Nginx tuning are deployment-owned.
- The first tag `v0.2.0` was accepted on the zero-human automated suite (Layer 1 plus the
  full-stack container E2E J1–J6 and CI browser tests) per
  [Goal `0019`](../goals/archive/0019-first-release-live-acceptance-and-tag.md); a real-tenant
  live Entra click-through remains a disclosed gap.
