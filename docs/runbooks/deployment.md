# Production deployment (Symmetry v2)

Status: **current operator runbook** for the v2 production topology. The fixed
architecture is [`../design/architecture-and-auth.md`](../design/architecture-and-auth.md);
the checks CI runs are listed in [`../design/quality.md`](../design/quality.md).

This runbook covers deploying `compose.production.yaml` with a deployment-provided
PostgreSQL 18 database and an existing Microsoft Entra ID App Registration. It does not
prove the live Entra tenant acceptance; that check is recorded as an external-environment
gap in [Goal `0019`](../goals/archive/0019-first-release-live-acceptance-and-tag.md).

## 1. Choose a deployment mode

Every mode runs the same real PostgreSQL 18 engine and the same control release. Two orthogonal
choices stay separate: where the database lives (§1.1) and which reverse proxy terminates TLS
(§1.2).

| Mode | Compose entrypoint | Topology | Use when |
| --- | --- | --- | --- |
| **Solo** | `compose.solo.yaml` | One `symmetry-solo` container with bundled PostgreSQL 18 and one persistent volume | One engineer or a small team on one host; fastest onboarding |
| **Bundled PostgreSQL 18** | `compose.production.yaml` + `compose.bundled.yaml` | Separate `postgres:18.6-alpine`, `control-migrate`, `control` containers and the Traefik v3 edge | The standard production containers without a managed database |
| **External PostgreSQL 18** | `compose.production.yaml` | `control-migrate`, `control` and the Traefik v3 edge against a deployment-provided PostgreSQL 18 | A managed/HA database or an existing PostgreSQL 18 service |

Solo and bundled modes are single-host convenience topologies, not high availability; §13
lists the limits shared by every mode. The control plane serves the same `/healthz`,
`/portal`, `/api/v2/*` and `410 protocol_retired` surface in all three modes.

### 1.1 Database choice

```sh
# Solo: one container, one volume (§4)
cp .env.solo.example .env.solo    # then replace every placeholder
docker compose -f compose.solo.yaml --env-file .env.solo up -d --build

# Bundled PostgreSQL 18 (§5)
cp .env.production.example .env.production
docker compose -f compose.production.yaml -f compose.bundled.yaml --env-file .env.production up -d --build

# External PostgreSQL 18 (§6 onward)
cp .env.production.example .env.production
docker compose -f compose.production.yaml --env-file .env.production up -d --build
```

### 1.2 Gateway choice

`compose.production.yaml` starts the Traefik v3 edge by default, selected by
`SYMMETRY_TLS_MODE` (§10.1). Operators who already run Caddy, Nginx, Cloudflare Tunnel or Envoy
add `-f compose.byo-proxy.yaml`: that overlay stops Traefik from starting and publishes `control`
on `127.0.0.1:${SYMMETRY_BIND_PORT}` for the existing proxy (§10.2).

```sh
# Traefik edge in front of the bundled PostgreSQL 18 stack (default)
docker compose -f compose.production.yaml -f compose.bundled.yaml --env-file .env.production up -d --build

# BYO reverse proxy instead of Traefik, same database choice
docker compose -f compose.production.yaml -f compose.bundled.yaml -f compose.byo-proxy.yaml \
  --env-file .env.production up -d --build
```

Solo mode (§4) publishes the control plane on loopback only and ships no proxy; front it with a
host-level Traefik, Caddy, Nginx or Cloudflare Tunnel (§10.3).

## 2. Prerequisites

- A Linux host with Docker Engine and Docker Compose **2.24.0 or newer** (the edge relies on
  `env_file.required: false` and inline `configs.content`). Run `docker compose version` first;
  older plugins reject or silently mis-render the production file.
- A PostgreSQL 18 database reachable from the Compose `database` network, with a role
  and database for Symmetry (external mode only). Managed deployments additionally need the
  provider's root CA bundle (§7) and, for passwordless access, the provider identity
  settings (§7).
- A DNS name (for example `symmetry.example.com`) that resolves to the edge host. In
  `custom-cert` mode you also need a certificate/key pair; `acme-http`, `acme-dns` and
  `tailscale` obtain one automatically (§10.1).
- An Entra App Registration created with the settings in §3.
- The release tag or image version you intend to run, for example
  `ghcr.io/wxxb789/symmetry-control:0.3.0` or `ghcr.io/wxxb789/symmetry-solo:0.3.0`. The
  Compose files build this checkout by default; set `SYMMETRY_CONTROL_IMAGE` in
  `.env.production` (or `SYMMETRY_SOLO_IMAGE` in `.env.solo`) to run a published image
  instead.

In the production Compose modes the control plane listens on port `4000` only inside the
Compose networks, and the Traefik v3 `edge` service publishes `${SYMMETRY_HTTP_PORT}` /
`${SYMMETRY_HTTPS_PORT}`. Solo mode publishes `${SYMMETRY_SOLO_PORT}` on
`${SYMMETRY_SOLO_BIND}` (loopback by default) instead.

## 3. Microsoft Entra ID App Registration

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

## 4. Solo: one container with bundled PostgreSQL 18

`docker/solo.Dockerfile` builds `ghcr.io/wxxb789/symmetry-solo`: the production
`symmetry_control` release with its built `/portal` assets and `contracts/`, plus real
PostgreSQL 18. One container, one persistent volume (`/var/lib/symmetry`), no operator
database and no published PostgreSQL port.

1. Copy the solo template and replace every required placeholder: `PHX_HOST`,
   `SECRET_KEY_BASE` (`openssl rand -base64 48`), `SYMMETRY_PUBLIC_ORIGIN`,
   `ENTRA_TENANT_ID`, `ENTRA_CLIENT_ID`, `SYMMETRY_CLOAK_PRIMARY_KEY_ID`, and
   `SYMMETRY_CLOAK_PRIMARY_KEY` (`openssl rand -base64 32`). For a plain-HTTP localhost
   trial keep `SYMMETRY_PUBLIC_ORIGIN=http://localhost:4000` and
   `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN=1`; behind a TLS proxy set the HTTPS origin and
   leave the opt-in empty.
2. Never set `DATABASE_URL` or the split `PGHOST`/`PGPORT`/`PGDATABASE`/`PGUSER`/
   `PGPASSWORD`/`PGSSLMODE`/`PGSSLROOTCERT` variables. The image's PID 1 supervisor owns
   the bundled database: on first boot it creates a `0600` password inside the volume,
   initializes PostgreSQL 18 in `/var/lib/symmetry/pgdata/18` with Unix-socket trust and
   loopback SCRAM authentication, starts the server on `127.0.0.1:5432`, runs
   `SymmetryControl.Release.migrate()`, and only then launches the release on `PORT`. A
   container that receives an operator database setting refuses to start.
3. Start it and wait for the image healthcheck (PostgreSQL accepting connections plus a
   `status: "ok"` `/healthz`):

   ```sh
   docker compose -f compose.solo.yaml --env-file .env.solo up -d --build
   docker compose -f compose.solo.yaml --env-file .env.solo ps
   curl -fsS http://localhost:4000/healthz
   ```

   The first boot runs `initdb`, so allow roughly a minute.
   `docker compose -f compose.solo.yaml --env-file .env.solo logs -f control` shows the
   PostgreSQL and control startup lines.

The release starts with `RELEASE_DISTRIBUTION=none`: solo mode needs no Erlang distribution, so
nothing listens on `4369`, the release cookie cannot open a remote shell, and no reparented
`epmd` daemon lingers to slow shutdown. If `initdb` is interrupted, the next boot discards the
staged data directory and initializes from scratch instead of adopting a half-built cluster.

The volume layout is deterministic: `pgdata/18` (mode `0700`, owned by `65532:65532`),
`run/` for the PostgreSQL Unix socket, and `pgpassword` (mode `0600`). A **named Compose
volume** is initialized with the image's ownership, so no host `chown` is needed. To bind a
host directory instead, create it and run `sudo chown -R 65532:65532 /srv/symmetry-solo`
before `up`; otherwise the supervisor refuses to start with an ownership diagnostic.

> **Cutover warning (before stopping or upgrading Solo across the `last_stop_proof` receipt-envelope boundary):**
> If you are upgrading an existing legacy fleet across the authenticated `{run_id, fence, stop_proof}`
> receipt-envelope cutover (Goal `0033c`), **do not** run the `docker compose stop` / image-upgrade commands
> below until you complete the two-step bridge drain, pre-`recover` read-only SQLite `scope` check,
> per-host `symmetryd cutover attest`, and `symmetryd cutover gate` verification in [§11.1](#111-legacy-fleet-cutover-bridge-last_stop_proof-envelope-upgrade).
> Upgrading directly while any daemon still holds an unacknowledged legacy stop receipt causes fail-closed
> `409 worktree_claim_conflict` replay rejections after cutover.

```sh
# Graceful stop: SIGTERM stops symmetry_control first, then PostgreSQL 18, with no crash recovery.
docker compose -f compose.solo.yaml --env-file .env.solo stop -t 60

# Back up the single volume while the stack is stopped.
docker run --rm -v symmetry-solo_symmetry_solo_data:/data:ro -v "$PWD":/backup \
  alpine tar -czf /backup/symmetry-solo-backup.tar.gz -C /data .

# Upgrade: pull the new tag and start again; the volume persists and migrations run on boot.
SYMMETRY_SOLO_IMAGE=ghcr.io/wxxb789/symmetry-solo:0.3.0 \
  docker compose -f compose.solo.yaml --env-file .env.solo up -d
```

`compose.solo.yaml` sets `stop_grace_period: 60s`, so `docker compose stop` gives the supervisor
room to stop the release and then PostgreSQL in order. A bare `docker stop` uses Docker's 10 s
default; the container smoke asserts the supervisor still exits 0 and shuts PostgreSQL down
cleanly within that default, and `-t 60` adds margin for ad-hoc stops.

## 5. Bundled PostgreSQL 18 (production containers, no managed database)

`compose.bundled.yaml` is an overlay on `compose.production.yaml` for operators who want the
standard containers but no managed database. It adds a `postgres:18.6-alpine` service on the
`symmetry_bundled_pg` volume and switches both control services to the split
`PGHOST`/`PGPORT`/`PGDATABASE`/`PGUSER`/`PGPASSWORD` connection contract with
`PGSSLMODE=disable` inside the private network. `DATABASE_URL` stays empty in this mode, so
the external-connection settings in `.env.production` are ignored.

Set `SYMMETRY_BUNDLED_POSTGRES_PASSWORD` (and optionally
`SYMMETRY_BUNDLED_POSTGRES_DB`) in `.env.production`, plus the usual Traefik TLS mode (§10.1),
Entra and Cloak
values:

```sh
docker compose -f compose.production.yaml -f compose.bundled.yaml --env-file .env.production config --quiet
docker compose -f compose.production.yaml -f compose.bundled.yaml --env-file .env.production up -d --build
```

`control-migrate` waits for the bundled PostgreSQL healthcheck before migrating, and the
`control` container starts only after the migration exits `0`. Section §8 onward applies
unchanged, with `-f compose.bundled.yaml` added to every `docker compose` invocation.

## 6. Prepare the environment file (external PostgreSQL 18)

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
| `SYMMETRY_TLS_MODE` | `custom-cert` (default), `acme-http`, `acme-dns` or `tailscale`; picks the Traefik v3 edge configuration (§10.1) |
| `SYMMETRY_TLS_CERT_FILE`, `SYMMETRY_TLS_KEY_FILE` | `custom-cert` only: absolute host paths mounted read-only into the edge |

Optional settings are documented in the same template: `POOL_SIZE`,
`ENTRA_REQUIRED_GROUP_ID`, `ENTRA_ALLOWED_TENANT_IDS` (same tenant only),
`ENTRA_JWKS_URL`, `ENTRA_ISSUER`, Team Dreaming model/pricing, PR review automation, and
webhook trusted proxies. Leave unset values empty. `SYMMETRY_CONTROL_IMAGE` selects the
control-plane image tag and defaults to `ghcr.io/wxxb789/symmetry-control:latest`.

Never set `SYMMETRY_DEV_AUTH_BYPASS` or `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN` in
production. The release refuses to boot with a present dev bypass, blank Entra IDs, an
insecure public origin, an unspecified Cloak key id, or a malformed key ring.


## 7. Managed PostgreSQL 18 connection, TLS and identity

The control plane accepts exactly one connection source. `DATABASE_URL` and the split
`PGHOST`/`PGPORT`/`PGDATABASE`/`PGUSER`/`PGPASSWORD` variables cannot be combined, and
contradictory TLS settings (`PGSSLMODE` vs. a URL `sslmode`, or two different CA paths)
refuse to boot. `MIX_ENV=prod` refuses to start without one of the two sources; there is
no implicit localhost fallback. The solo image (§4) never reads these variables: its
supervisor supplies a loopback `DATABASE_URL` with `sslmode=disable` and refuses to start
when an operator sets one.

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

## 8. Validate before starting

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

## 9. Start and verify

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

The checkout still supplies `compose.production.yaml`, `.env.production` and the pinned
`docker/traefik/` configuration, which the edge mounts read-only.

Verify the public surface:

```sh
curl -fsS https://<PHX_HOST>/healthz
curl -fsS -o /dev/null -w '%{http_code}\n' https://<PHX_HOST>/portal
curl -fsSI https://<PHX_HOST>/portal \
  | grep -Ei '^(content-security-policy|x-frame-options|x-content-type-options|referrer-policy|strict-transport-security):'
curl -s -o - -w '\n%{http_code}\n' -X POST https://<PHX_HOST>/api/v1/anything
```

Expected: `/healthz` returns `{"status":"ok","version":"0.3.0"}`, `/portal` returns `200`
with the built Solid shell and all five edge security headers, and `/api/v1/*` returns
`410` with `{"error":"protocol_retired"}` before any body parsing.

Open `https://<PHX_HOST>/portal`, complete the Entra PKCE sign-in, and enroll the first
daemon with [`symmetryd-onboarding.md`](symmetryd-onboarding.md).

## 10. TLS edge: Traefik v3 modes and BYO reverse proxies

`compose.production.yaml` runs the pinned `traefik:v3.8.2` edge. Its shared dynamic policy lives
in `docker/traefik/dynamic/policy.yaml` (redirect middleware, security headers, upstream, and
`tls.options.default`), while Compose `configs` interpolate deployment-specific values into the
selected mode's static configuration (`/etc/traefik/traefik.yaml`), Host-pinned routers
(`/etc/traefik/dynamic/100-routers.yaml`), and TLS certificate source
(`/etc/traefik/dynamic/000-tls.yaml`).

Every mode enforces:

- **Host pinning & strict SNI:** both the `web` redirect router and the `websecure` router match
  `Host(<PHX_HOST>)`, so an unknown `Host` header answers `404` on both ports (no open redirect on
  `:80` and no catch-all route on `:443`). `tls.options.default` enables `sniStrict: true`, so an
  unknown or missing SNI is rejected during the TLS handshake (`unrecognized_name`).
- **TLS 1.2/1.3 only** (`minVersion: VersionTLS12`), rejecting TLS 1.1 and earlier.
- **Permanent HTTP to HTTPS redirect:** `301` for `GET`/`HEAD` and `308` for every other method
  (`traefik/pkg/middlewares/redirect` semantics); `/.well-known/acme-challenge/` is exempt so
  HTTP-01 issuance still answers on port 80.
- **All five security headers** on every proxied response: `Strict-Transport-Security`,
  `X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy` and `Content-Security-Policy`.
  The CSP inline-script hash is asserted against `frontend/index.html` by
  `bun run .harness/check.ts --group release`, so the edge and the Solid shell cannot drift.
- **Untouched bodies and upgrades:** no buffering or compression middleware, so GitHub webhook
  HMAC-SHA256 verification sees the exact bytes and `/socket` WebSocket upgrades are forwarded.
- **No forwarded-header trust by default:** `forwardedHeaders.insecure` is never set. Traefik
  asserts `X-Forwarded-Proto: https` itself, so `ingest_azure/3` succeeds for Azure DevOps
  webhooks once `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` contains the edge network. Set
  `SYMMETRY_TRAEFIK_TRUSTED_IPS` (interpolated into both `web` and `websecure` static configs) only
  when another proxy terminates in front of Traefik.
- **ACME account state** lives in the directory mounted from `SYMMETRY_TRAEFIK_ACME_DIR`
  (`./docker/traefik/acme` by default) and must be mode `0600`; Traefik refuses a
  group/world-readable `acme.json` and skips the resolver.
- **One router set per mode:** `routers-custom-cert`, `routers-acme-http` and `routers-acme-dns`
  are identical and take their certificate from the TLS store. `routers-tailscale` additionally
  sets `tls.certResolver: symmetry`, because Traefik's tailnet provider only fetches a certificate
  for domains named by a router's `certResolver` — it ignores `defaultGeneratedCert` entirely.
- **Stable internal addresses:** the `backend` network subnet is pinned by
  `SYMMETRY_BACKEND_SUBNET` (default `172.30.0.0/24`), so the edge keeps the same address across
  `down`/`up` and `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` can name it (the template uses the same
  `/24`). Never publish that network; only Traefik joins it with `control`.

### 10.1 Choose a TLS mode

| `SYMMETRY_TLS_MODE` | Needs | Behavior |
| --- | --- | --- |
| `custom-cert` (default) | `SYMMETRY_TLS_CERT_FILE`, `SYMMETRY_TLS_KEY_FILE` | Loads the operator files under `/run/symmetry/tls`; unknown SNI is rejected at handshake (`sniStrict: true`) |
| `acme-http` | `PHX_HOST` publicly reachable on port 80 | ACME HTTP-01 issuance through Let's Encrypt |
| `acme-dns` | DNS provider credentials, no public port 80 | ACME DNS-01 issuance for intranet hosts |
| `tailscale` | an enrolled host `tailscaled`, its socket directory, `PHX_HOST` = `<machine>.<tailnet>.ts.net` | Certificates fetched from the tailnet daemon per router |

Only `custom-cert` uses the two certificate paths; the automated modes ignore them.
Leaving the two paths at the committed placeholders fails closed: the edge starts, but no
certificate is served and every TLS handshake to `PHX_HOST` is rejected.

`acme-http` and `acme-dns` need the account file once before the first start:

```sh
install -m 600 /dev/null docker/traefik/acme/acme.json
docker compose -f compose.production.yaml --env-file .env.production logs edge | grep -i acme
```

The log must not contain `The ACME resolve is skipped`. Traefik asks for a contact email when it
registers the ACME account; registration without one is allowed, and setting
`SYMMETRY_TRAEFIK_ACME_EMAIL` in `.env.production` populates it.

`acme-dns` reads DNS credentials from the optional env file named by
`SYMMETRY_TRAEFIK_ENV_FILE` (`./docker/traefik/edge.env` by default, `required: false`):

```sh
# docker/traefik/edge.env — never commit this file, mode 0600
CF_DNS_API_TOKEN=...
```

Set `SYMMETRY_TRAEFIK_DNS_PROVIDER` in `.env.production` to the lego provider name (`cloudflare` by
default). Both ACME modes also accept `SYMMETRY_TRAEFIK_ACME_CA_SERVER`; point it at
`https://acme-staging-v02.api.letsencrypt.org/directory` for a rehearsal that does not consume
production rate limits.

`tailscale` mode never reads `TS_AUTHKEY` or any other Tailscale secret: the edge container is a
client of the *host* daemon. Enroll the host first and hand Traefik the daemon's socket directory:

```sh
# On the edge host, as the tailscaled owner (root or the operator set by `tailscale set --operator`):
tailscale up --hostname=symmetry
tailscale status
tailscale cert symmetry.<tailnet>.ts.net     # proves HTTPS certificates are enabled for the tailnet

# .env.production
PHX_HOST=symmetry.<tailnet>.ts.net
SYMMETRY_TLS_MODE=tailscale
SYMMETRY_TAILSCALE_SOCKET_DIR=/var/run/tailscale
```

Compose mounts that directory read-only at `/var/run/tailscale`; the default
`./docker/traefik/tailscale` placeholder keeps the other three modes bootable on hosts without
Tailscale. The first certificate appears in `docker compose ... logs edge` as a fetch from the
daemon; `sniStrict: true` still rejects any SNI that is not `PHX_HOST`. If the log says
`Unable to fetch certificate for domain "..."` with `dial unix /var/run/tailscale/tailscaled.sock`,
the mount points at the wrong directory or Traefik cannot read the socket.

### 10.2 BYO reverse proxy (Caddy, Nginx, Cloudflare Tunnel, Envoy)

Keep your proxy and stop Traefik with the overlay:

```sh
docker compose -f compose.production.yaml -f compose.bundled.yaml -f compose.byo-proxy.yaml \
  --env-file .env.production up -d --build
```

`compose.byo-proxy.yaml` never starts the `edge` service and publishes `control` on
`127.0.0.1:${SYMMETRY_BIND_PORT}` (default `4000`). Your proxy must satisfy this contract:

| Requirement | Value |
| --- | --- |
| Upstream | `http://127.0.0.1:4000` (loopback only; never publish it on a public interface) |
| Forwarded scheme | Send `X-Forwarded-Proto: https` and keep `Host: <PHX_HOST>` |
| Trusted proxy | Add the address `control` sees, not the proxy's own idea of itself, to `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`; untrusted peers claiming `https` are rejected with `426 https_required` (see below) |
| WebSocket | Upgrade and unbuffered streaming for `/socket` (long read/write timeouts, no request buffering) |
| Request body | Forward bytes unchanged: GitHub webhook HMAC-SHA256 and Azure DevOps payloads are verified byte for byte |
| Response headers | Send the five headers below, including the CSP inline-script hash from `docker/traefik/dynamic/policy.yaml` |

Reference snippets (TLS termination, redirects and header delivery are the proxy's job):

A proxy on the host connects to the published loopback port, and Docker rewrites that source to
the bridge gateway of the Compose network carrying the port (`172.17.0.1` on a default bridge,
the project network gateway otherwise) — never `127.0.0.1`. Read the exact address from the
running stack instead of guessing:

```sh
docker inspect "$(docker compose -f compose.production.yaml -f compose.byo-proxy.yaml \
  --env-file .env.production ps -q control)" \
  -f '{{range $name, $net := .NetworkSettings.Networks}}{{$name}} {{$net.Gateway}}{{"\n"}}{{end}}'
```

Use the gateway of the non-internal `database` network (the internal `backend` network carries no
host traffic); a proxy container that joins the `backend` network instead appears as its own
address there. Add that single address as `<gateway>/32`.

```caddyfile
# Caddy: sets X-Forwarded-Proto and upgrades WebSockets automatically.
symmetry.example.com {
	reverse_proxy 127.0.0.1:4000
	header {
		Strict-Transport-Security "max-age=63072000; includeSubDomains"
		X-Content-Type-Options nosniff
		X-Frame-Options DENY
		Referrer-Policy strict-origin-when-cross-origin
		Content-Security-Policy "default-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; script-src 'self' 'sha256-<hash from docker/traefik/dynamic/policy.yaml>'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self' wss: https://login.microsoftonline.com; worker-src 'self'"
	}
}
```

```nginx
# Nginx: map $http_upgrade $connection_upgrade { default upgrade; "" close; }
server {
  listen 443 ssl;
  server_name symmetry.example.com;
  ssl_protocols TLSv1.2 TLSv1.3;
  ssl_certificate     /etc/symmetry/tls/fullchain.pem;
  ssl_certificate_key /etc/symmetry/tls/privkey.pem;

  add_header Strict-Transport-Security "max-age=63072000; includeSubDomains" always;
  add_header X-Content-Type-Options "nosniff" always;
  add_header X-Frame-Options "DENY" always;
  add_header Referrer-Policy "strict-origin-when-cross-origin" always;
  add_header Content-Security-Policy "…copy from docker/traefik/dynamic/policy.yaml…" always;

  location / {
    proxy_pass http://127.0.0.1:4000;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_read_timeout 3600s;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-Proto https;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
  }
}
```

```yaml
# Cloudflare Tunnel: run cloudflared on the host so 127.0.0.1:4000 is the stack's published port.
# In its own container that address is cloudflared itself: use the host gateway
# (`--add-host=host.docker.internal:host-gateway`, service http://host.docker.internal:4000) or a
# shared Docker network with `control`. Add the address control sees to
# SYMMETRY_WEBHOOK_TRUSTED_PROXIES and deliver the five security headers with a Transform Rule.
tunnel: symmetry
ingress:
  - hostname: symmetry.example.com
    service: http://host.docker.internal:4000
  - service: http_status:404
```

```yaml
# Envoy route excerpt: WebSocket upgrades and streamed requests, no buffering.
route_config:
  virtual_hosts:
    - name: symmetry
      domains: ["symmetry.example.com"]
      routes:
        - match: { prefix: "/" }
          route:
            cluster: symmetry_control
            timeout: 0s
            upgrade_configs:
              - upgrade_type: websocket
```

### 10.3 Solo behind a proxy

`compose.solo.yaml` publishes the single container on `127.0.0.1:${SYMMETRY_SOLO_PORT}` and ships
no proxy. Point a host-level reverse proxy at that loopback port and follow the same contract as
§10.2 (the headers, `/socket` and trusted-proxy settings do not change):

```caddyfile
symmetry.example.com {
	reverse_proxy 127.0.0.1:4000
}
```

Set `SYMMETRY_PUBLIC_ORIGIN=https://<PHX_HOST>` and leave `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN`
empty once the proxy terminates TLS.

## 11. Upgrade

If the upgrade crosses the legacy `worktree_claims.last_stop_proof` receipt-envelope format boundary
(Goal `0033c`), follow [§11.1](#111-legacy-fleet-cutover-bridge-last_stop_proof-envelope-upgrade)
**before** pulling or booting the envelope-format Control image.

1. Back up the PostgreSQL database and record the current image tag.
2. Set `SYMMETRY_CONTROL_IMAGE` to the new tag, then run `docker compose pull control
   control-migrate` (with `-f compose.production.yaml --env-file .env.production`), or
   rebuild from source with `up -d --build`. Release tags are `v0.2.0` and later patch
   bumps (`v0.2.1`, ...); the image tag drops the leading `v`.
3. `docker compose -f compose.production.yaml --env-file .env.production up -d`
   — the migration container applies the new migrations before `control` restarts.
4. Re-run the §9 checks and one daemon `symmetryd status`.

Migrations are forward-only. There is no supported downgrade path before the first
tagged release; restoring the database backup is the rollback.

### 11.1 Legacy-fleet cutover bridge (`last_stop_proof` envelope upgrade)

Upgrading an existing fleet from a pre-envelope Control release to the Goal `0033c` authenticated
`{run_id, fence, stop_proof}` receipt-envelope release requires a two-step cutover through the
compatibility bridge (`0035a` + `0035b`). Control preserves the legacy `last_stop_proof` release format
on the bridge release (`control/lib/symmetry_control/worktrees/writer_lock.ex`) and never adds a
post-cutover fallback accepting unauthenticated bare stop receipts.

Authoritative source references:
- Control durable drain and inventory: `control/lib/symmetry_control/cutover.ex:58` (`enter_drain/2`), `control/lib/symmetry_control/cutover/inventory.ex:27` (`build/2`), `control/lib/symmetry_control_web/controllers/cutover_controller.ex:18` (`inventory/2`)
- Authenticated `{run_id, fence, stop_proof}` envelope write path (and post-cutover bare-receipt rejection): `control/lib/symmetry_control/worktrees/writer_lock.ex:366` (`release!/3`)
- Daemon read-only WAL-aware attestation and fail-closed fleet gate: `daemon/internal/cutover/attest.go:136` (`Attest`), `daemon/internal/cutover/gate.go:103` (`EvaluateGate`), `daemon/cmd/symmetryd/cutover.go:28` (`runCutover`)
- Daemon `AdoptEnrollmentScope` reset behavior during `recover`: `daemon/internal/state/harness.go:299` (`AdoptEnrollmentScope`), `daemon/cmd/symmetryd/runtime.go:91` (`openRuntimeAt`)

#### Hard-stop rules (fail closed — never bypass)

- **Never run `symmetryd recover` before inspecting `enrollment.scope` read-only.** Calling
  `symmetryd recover` invokes `openRuntimeAt` → `Store.AdoptEnrollmentScope`, which deletes rows from
  `worktree_releases` and `local_worktree_locks` if `enrollment.scope` is empty or mismatched.
- **Offline, unreachable, unknown, or unattributed hosts block cutover.** Every instance in
  `GET /api/v2/cutover/inventory` (all teams, unpaginated, including revoked instances still referenced
  by worktrees, claims, runs, switches, pausing tasks, relay transfers, or unsettled intents) must be
  accounted for with a valid read-only attestation bound to the active `drain_id`. If any host is
  offline or unverifiable, stop and hold the upgrade until the host is recovered or explicitly
  remediated.
- **Any daemon restart or state change between readiness and cutover invalidates the earlier verdict.**
  Re-run `GET /api/v2/cutover/inventory` and `symmetryd cutover gate --prior-verdict ...` immediately
  before switching Control to the envelope-format image.
- **Kubernetes / Helm deployments — exclusive PostgreSQL database hard stop:** if Control runs on
  Kubernetes (Helm), you **must** also complete the single-installation, auditable exclusive
  PostgreSQL database ownership proof, operational change freeze, and portable digest rollout checks
  in [`kubernetes.md` Operations](kubernetes.md#operations) instead of running the Compose Step 4
  upgrade/exit instructions below. Multi-release, blue/green, shadow, or cross-cluster Control
  installations sharing one PostgreSQL database are out of scope — **if exclusive database ownership
  cannot be proven, keep drain enabled and do not call `POST /api/v2/cutover/drain/exit`.**
- **Homogeneous enrolled Control URL prerequisite (verify before stopping the fleet):**
  `symmetryd cutover gate --prior-verdict` requires a single `--control "<ENROLLED_CONTROL_URL>"`
  flag and rejects any attestation whose normalized `enrollment.control_url` differs
  (`control_url_mismatch`, `daemon/internal/cutover/gate.go:235`, comparing lowercased scheme/host and
  trimmed trailing slashes via `normalizeControlURL`). Before stopping daemons in Step 2, verify
  genuinely read-only across every host in `/tmp/cutover-inventory.json` — without mutating
  `state.db`, `state.db-wal`, or triggering SQLite WAL checkpoints (do **not** use `symmetryd status`,
  which does not print `control_url` and opens SQLite read-write via `state.Open` with WAL checkpoint
  on close, and do **not** run manual separate `cp`/`sqlite3` copies against a running daemon because
  a concurrent SQLite WAL checkpoint between copying `state.db` and `state.db-wal` can produce a
  non-atomic stale snapshot) — by running the bridge read-only attestor
  `symmetryd cutover attest --drain-id <DRAIN_ID> --state <STATE_DB>` (`daemon/internal/cutover/attest.go:210`).
  While `symmetryd serve` is still running, expect the `resident_serve_running` blocker (non-zero exit),
  and check the JSON `blockers` array before trusting the printed `control_url`: if
  `state_db_mutated_during_attestation`, `state_db_unreadable`, `state_db_corrupt`,
  `state_db_wal_corrupt`, or `state_db_hot_journal` is present, **fail closed — discard the printed
  `control_url` and retry** (or stop `symmetryd serve` first) until a quiescent snapshot returns
  without any mutation/corruption blocker. Any offline manual `sqlite3` inspection (`PRAGMA query_only = ON`)
  requires `symmetryd serve` to be **stopped first** (as in Step 2 below).
  Confirm that **every** daemon in the fleet shares one exact normalized `<ENROLLED_CONTROL_URL>`
  (typically `<CONTROL_ORIGIN>`), and record each host's exact persisted `enrollment.control_url`
  spelling (`<HOST_ENROLLED_CONTROL_URL>`). Note the two distinct comparisons:
  `symmetryd cutover attest`/`gate` compare normalized URLs (lowercased scheme/host, trailing slash
  trimmed), whereas `symmetryd recover` compares exact persisted spelling after trimming trailing
  slashes only (`strings.TrimRight`, `daemon/cmd/symmetryd/runtime.go:126`). If hosts are enrolled
  under mixed URL aliases (or any host's normalized URL disagrees with `<ENROLLED_CONTROL_URL>`),
  **stop and hold cutover** until the fleet is standardized onto one enrolled Control URL (or
  explicitly remediated) — mixed-alias fleets cannot pass the fail-closed `--prior-verdict` gate.

#### Step 1 — Upgrade Control to the compatibility bridge and enter durable drain

1. Back up PostgreSQL 18 and roll Control to the compatibility bridge image (running
   `SymmetryControl.Release.migrate()` first). Legacy daemons remain compatible with the bridge.
2. Enter a durable drain epoch using a privileged operator session + CSRF header (persisted in
   PostgreSQL `cutover_drain_state`, surviving Control restarts across all replicas). Throughout
   §11.1, `<CONTROL_ORIGIN>` is the **exact** configured `SYMMETRY_PUBLIC_ORIGIN` normalized without
   a trailing slash (including any non-default port, for example `https://control.example:8443` —
   never infer it from `PHX_HOST`, which strips ports):

   ```sh
   curl -fsS -X POST "<CONTROL_ORIGIN>/api/v2/cutover/drain" \
     -H "x-symmetry-protocol-version: 2.1.0" \
     -H "origin: <CONTROL_ORIGIN>" \
     -H "x-symmetry-csrf: <CSRF_TOKEN>" \
     -b "__Host-sym_sess=<SESSION_COOKIE>" \
     -H "content-type: application/json" \
     -d '{"reason":"0035 legacy-fleet envelope cutover"}'
   ```

   *(For plain-HTTP localhost Solo trials where `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN=1`, the cookie name is `sym_sess` without the `__Host-` prefix.)*

   Record `drain_id` and `drain_epoch`. While draining, Control rejects new workroom admissions,
   writer claim acquisitions, agent switches, and instance enrollments/re-enrollments while continuing
   to accept authenticated in-flight settlement and `worktree-claims/release`.
3. Capture the authoritative affected-fleet inventory:

   ```sh
   curl -fsS "<CONTROL_ORIGIN>/api/v2/cutover/inventory" \
     -H "x-symmetry-protocol-version: 2.1.0" \
     -b "__Host-sym_sess=<SESSION_COOKIE>" \
     -o /tmp/cutover-inventory.json
   ```

#### Step 2 — Drain each daemon host safely (read-only scope check before `recover`)

For **every** instance listed in `/tmp/cutover-inventory.json`:

1. Stop `symmetryd serve` cleanly on the host, disable automatic restart (`systemctl --user stop` /
   service stop), upgrade the host binary to the bridge `symmetryd` (so any accidental restart bumps
   `meta.serve_boot_generation`), and back up `state.db` (plus `state.db-wal` and `state.db-shm` if
   present).
2. **Before running `symmetryd recover`**, inspect `state.db` in strict read-only mode (including any
   committed-but-uncheckpointed SQLite WAL frames) using the bridge `symmetryd` binary (pass each
   host the single fleet-wide normalized `<ENROLLED_CONTROL_URL>` verified in the prerequisite above,
   normally `<CONTROL_ORIGIN>`; any mismatch fails closed with `control_url_mismatch`):

   ```sh
   symmetryd cutover attest --drain-id <DRAIN_ID> --control "<ENROLLED_CONTROL_URL>" --state <STATE_DB>
   ```

   Or copy `state.db` and `state.db-wal` (omitting any stale `-shm`) into a private temporary directory
   and run these exact read-only queries against the copy via `sqlite3` (`PRAGMA query_only = ON`, never
   mutating the real `state.db`):

   ```sql
   SELECT id, instance_id, control_url, scope FROM enrollment WHERE id = 1;
   SELECT worktree_id, owner_run_id, launch_id, receipt_id, ready_for_release, acknowledged_at
     FROM worktree_releases WHERE acknowledged_at IS NULL OR TRIM(acknowledged_at) = '' OR COALESCE(ready_for_release, 0) != 1;
   SELECT worktree_id, owner_run_id, owner_session_id, launch_id, launch_state, state
     FROM local_worktree_locks;
   SELECT id, kind, created_at, attempts FROM outbox WHERE acked_at IS NULL OR TRIM(acked_at) = '';
   ```

   If `enrollment.scope` is empty or does not match `EnrollmentScope(control_url, instance_id)`,
   **stop** — do not run `symmetryd recover` until you preserve the backup and inspect the rows above.
3. Once `enrollment.scope` is verified and if pending `worktree_releases` or `outbox` rows exist, run
   `SYMMETRY_CONTROL_URL="<HOST_ENROLLED_CONTROL_URL>" symmetryd recover --state <STATE_DB>` against
   the bridge Control so all pending releases and effects settle on the legacy receipt format, where
   `<HOST_ENROLLED_CONTROL_URL>` is that host's exact persisted `enrollment.control_url` spelling
   verified read-only above (matching after trailing-slash trimming, even if host casing differs
   from the lowercased `<ENROLLED_CONTROL_URL>` used by `cutover attest`/`gate`).
4. Re-run read-only attestation and save the per-host JSON receipt (exits `0` only when `serve` is
   stopped, `scope` is verified, and `worktree_releases`, `local_worktree_locks` — reporting both
   `launch_state` and `state` on failure — and `outbox` all have zero pending rows):

   ```sh
   symmetryd cutover attest \
     --drain-id <DRAIN_ID> \
     --control "<ENROLLED_CONTROL_URL>" \
     --state <STATE_DB> \
     --out "/tmp/attestations/<INSTANCE_ID>.json"
   ```

   (`--out` writes atomically without clobbering existing files and requires a local filesystem
   supporting atomic links such as ext4, XFS, APFS, or NTFS; when re-running, write to a fresh
   attestations directory or pass one `--attestation` file per instance so the gate does not see
   duplicate receipts for the same instance.)

#### Step 3 — Verify zero Control residuals and run the fail-closed cutover gate

1. Refresh `/tmp/cutover-inventory.json` from `GET /api/v2/cutover/inventory` and verify
   `control_drained == true` (and confirm with PostgreSQL read-only inspection if desired):

   ```sql
   SELECT state, drain_id, drain_epoch, state_version FROM cutover_drain_state WHERE id = 1;
   SELECT count(*) AS active_claims FROM worktree_claims
     WHERE owner_run_id IS NOT NULL OR fenced_until_stop_of_run_id IS NOT NULL OR active_switch_id IS NOT NULL;
   SELECT count(*) AS active_runs FROM runs WHERE state IN ('claimed', 'running', 'stopping');
   SELECT count(*) AS active_switches FROM agent_switch_handoffs
     WHERE state NOT IN ('completed', 'aborted', 'superseded');
   SELECT count(*) AS pausing_tasks FROM tasks WHERE pausing_until_stop_of_run_id IS NOT NULL;
   SELECT count(*) AS active_relay_transfers FROM worktree_relay_transfers
     WHERE state IN ('reserved', 'rolling_back');
   SELECT count(*) AS unsettled_gdd_intents FROM gdd_stage_intents
     WHERE state IN ('dispatch_admitted', 'running', 'potentially_issued', 'unknown_needs_readback');
   SELECT count(*) AS unsettled_pr_reviews FROM pr_review_requests
     WHERE state IN ('dispatch_admitted', 'potentially_issued', 'unknown_needs_readback');
   ```

2. Evaluate the fail-closed fleet cutover gate across all collected attestations:

   ```sh
   symmetryd cutover gate \
     --inventory /tmp/cutover-inventory.json \
     --attestations-dir /tmp/attestations \
     --control "<ENROLLED_CONTROL_URL>" \
     --out /tmp/cutover-verdict.json
   ```

3. Immediately before upgrading Control, collect a **fresh** `symmetryd cutover attest` receipt from
   **every** host in the inventory (strictly newer than the prior verdict; `--prior-verdict` without
   `--live-reverify` rejects any reused attestation file so an offline or restarted host cannot slip
   through), and re-run the gate directly against live Control (`--control-cookie` / `SYMMETRY_CUTOVER_COOKIE`
   so the gate itself fetches a fresh `/api/v2/cutover/inventory` from `--control` and fails closed if
   Control exited drain or drifted):

   ```sh
   SYMMETRY_CUTOVER_COOKIE="__Host-sym_sess=<SESSION_COOKIE>" symmetryd cutover gate \
     --control "<ENROLLED_CONTROL_URL>" \
     --inventory-url "<CONTROL_ORIGIN>" \
     --attestations-dir /tmp/attestations-final \
     --prior-verdict /tmp/cutover-verdict.json \
     --out /tmp/cutover-verdict-final.json
   ```

   *(Omit `--inventory-url` when `<ENROLLED_CONTROL_URL>` equals `<CONTROL_ORIGIN>`.)*
   (On single-host/shared-filesystem runs, add `--live-reverify` to re-attest every host live in-place.)
   Any Control drain exit, revision drift, drain epoch change, restarted daemon, stale attestation reuse,
   or SQLite/WAL write fails closed and blocks cutover.

#### Step 4 — Upgrade Control to the envelope-format release and exit drain

*(Kubernetes / Helm deployments: **stop here** and execute Steps 1–4 of
[`kubernetes.md` Operations](kubernetes.md#operations) as the sole procedure that upgrades Control,
verifies exclusive PostgreSQL ownership and portable image digests under change freeze, authorizes
and sends `POST /api/v2/cutover/drain/exit`, and completes mandatory exit readback. Do **not** run
the Compose sub-steps 1–2 below for Helm releases; if exclusive database ownership cannot be proven
or any check drifts, **keep drain enabled and do not exit drain.**)*

1. *(Compose deployments)* Back up PostgreSQL 18, deploy the envelope-format Control release (Goal `0033c`), and wait until
   the rollout has completed with **every** serving Control replica confirmed on the envelope-format
   image and passing `/healthz` (leaving drain active until zero bridge replicas remain serving).
2. *(Compose deployments)* Keep `symmetryd serve` stopped on every host through drain exit readback. Immediately after the rollout
   completes (and before un-draining), re-run the live Step 3 `symmetryd cutover gate --prior-verdict ...`
   check with fresh attestations to prove no host restarted or mutated during the upgrade, then exit
   the recorded drain epoch using the exact configured `SYMMETRY_PUBLIC_ORIGIN` (`<CONTROL_ORIGIN>`,
   without a trailing slash and including any non-default port; fails closed if `drain_id` does not
   match the active epoch):

   ```sh
   curl -sS --max-redirs 0 -w '\nHTTP_STATUS:%{http_code}\n' -X POST \
     "<CONTROL_ORIGIN>/api/v2/cutover/drain/exit" \
     -H "x-symmetry-protocol-version: 2.1.0" \
     -H "origin: <CONTROL_ORIGIN>" \
     -H "x-symmetry-csrf: <CSRF_TOKEN>" \
     -b "__Host-sym_sess=<SESSION_COOKIE>" \
     -H "content-type: application/json" \
     -d '{"drain_id":"<DRAIN_ID>"}'
   ```

   Verify `HTTP_STATUS:200` with JSON confirming `"state":"inactive"` and `"drain_id":"<DRAIN_ID>"`
   (treat any non-`200`, timeout, redirect, or malformed JSON as **unknown**). Then — **even after
   HTTP `200` on the `POST`** — perform an authenticated readback and confirm `HTTP_STATUS:200` with
   `"state":"inactive"` and the exact `"drain_id":"<DRAIN_ID>"` before restarting daemons:

   ```sh
   curl -sS --max-redirs 0 -w '\nHTTP_STATUS:%{http_code}\n' \
     "<CONTROL_ORIGIN>/api/v2/cutover/drain" \
     -H "x-symmetry-protocol-version: 2.1.0" \
     -b "__Host-sym_sess=<SESSION_COOKIE>"
   ```
3. Restart `symmetryd serve` across the fleet (upgrading any remaining daemon binary first if not already
   replaced in Step 2).

## 12. Cloak key rotation

`SYMMETRY_CLOAK_PRIMARY_KEY` / `_ID` decrypt team credentials; retired keys remain
decrypt-only.

1. Move the current primary id/key into `SYMMETRY_CLOAK_RETIRED_KEY_IDS` /
   `SYMMETRY_CLOAK_RETIRED_KEYS` (comma-separated, one id per key).
2. Set a new distinct `SYMMETRY_CLOAK_PRIMARY_KEY_ID` and a new 32-byte
   `SYMMETRY_CLOAK_PRIMARY_KEY`.
3. Restart the stack and verify sign-in and one credential-backed run.
4. Keep retired keys until no ciphertext tagged with them remains.

The release refuses a mismatched id/key count or a key that does not decode to 32 bytes.

## 13. Limits

- Every mode is single-host Compose: none configures a managed database, automated
  backups, log shipping, or PostgreSQL replication. Solo and bundled modes add no
  high-availability story; the database lives on the host's Docker volume.
- Solo mode publishes the control plane on `${SYMMETRY_SOLO_BIND}:${SYMMETRY_SOLO_PORT}`
  and has no bundled TLS edge. Put it behind a TLS reverse proxy (or keep it on loopback
  with the explicit `SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN=1` opt-in) before exposing it.
- `custom-cert` renewal, `acme-dns` provider choice and every BYO-proxy decision are
  deployment-owned; `acme-http`, `acme-dns` and `tailscale` renew automatically inside the
  Traefik edge.
- The first tag `v0.2.0` was accepted on the zero-human automated suite (Layer 1 plus the
  full-stack container E2E J1–J6 and CI browser tests) per
  [Goal `0019`](../goals/archive/0019-first-release-live-acceptance-and-tag.md); a real-tenant
  live Entra click-through remains a disclosed gap.
