# Goal 0022 — Traefik v3 Default Gateway & Layered Production Compose

Status: **archived 2026-12-12** — implemented as the pinned `traefik:v3.8.2` edge, four
`SYMMETRY_TLS_MODE` configurations, the `compose.byo-proxy.yaml` opt-out, the layered Compose
matrix and the `.harness/` container checks on `wxxb789/goal-0022-traefik-gateway` (PR #408).
The independent Opus 5.5 Stage 3 review and two Codex P1 threads found that `tailscale` mode could
never fetch a certificate; that bug and the P2/P3 hardening are fixed and covered by
`containers.traefik-tls-modes` / `containers.traefik-edge`.

## Context & Purpose

Symmetry v2's `compose.production.yaml` used to run an Nginx `edge` container
(`nginx:1.27.5-alpine` with `docker/edge-nginx.conf`) that required hand-managed static TLS
files (`SYMMETRY_TLS_CERT_FILE`, `SYMMETRY_TLS_KEY_FILE`), offered no automated ACME issuance
(particularly DNS-01 for intranet deployments that must never expose port 80), and had no clean
opt-out for teams standardized on Caddy, Nginx, Cloudflare Tunnel or Envoy.

This goal makes **Traefik v3** (`traefik:v3.8.2`, pinned) the default production edge with four
first-class TLS modes (`custom-cert`, `acme-http`, `acme-dns`, `tailscale`), a clean **BYO reverse
proxy opt-out** (`compose.byo-proxy.yaml`), and layered Compose that composes with Goal `0020`
(external PostgreSQL 18) and Goal `0021` (`symmetry-solo` / bundled PostgreSQL 18).

## Confirmed Owner Decisions & Material Bounds

1. **Traefik v3 is the default production reverse proxy** in `compose.production.yaml`, with the
   four TLS modes above selected by `SYMMETRY_TLS_MODE`. `custom-cert` is the default so an
   existing deployment keeps its operator-managed certificate until it opts into automation.
2. **Clean BYO reverse proxy opt-out:** `compose.byo-proxy.yaml` moves `edge` behind a Compose
   profile (never started) and publishes `control` strictly on
   `127.0.0.1:${SYMMETRY_BIND_PORT:-4000}`. The reverse-proxy contract (forwarded scheme, trusted
   proxies, `/socket`, security headers, untouched bodies) is documented with reference snippets.
3. **Edge security parity (zero weakening):** TLS 1.2/1.3 only; host pinning; permanent
   HTTP→HTTPS redirect that still answers the ACME HTTP-01 challenge path; all five security
   headers on every response with a CSP inline-script hash pinned to `frontend/index.html`;
   WebSocket upgrades and untouched request bodies; `X-Forwarded-Proto: https` asserted by
   Traefik itself and aligned with `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`; and
   **`forwardedHeaders.insecure` is never set** — trusted upstream CIDRs come only from
   `SYMMETRY_TRAEFIK_TRUSTED_IPS` and are empty by default.
4. **PostgreSQL 18 strictly preserved & PGlite dropped:** every mode works with real PostgreSQL
   18 (`external-pg`, `bundled-pg`, `solo`); no downgrade, no PGlite.
5. **Zero-human automated verification:** strict TypeScript + Bun under `.harness/`; no new
   `.sh`, `.js` or `.mjs` scripts; every hand-written maintained source file `<= 1,000 LOC`.

## Refinements from upstream evidence

Measured against `traefik:v3.8.2` before activation; none weakens a security boundary, and all
are encoded in the runbook and the harness:

- **Permanent redirect status.** Traefik's permanent redirect emits `301` for `GET`/`HEAD` and
  `308` for every other method (`pkg/middlewares/redirect.moveHandler`); the retired Nginx block
  emitted `308` for every method. Accepted: the redirect is always permanent, every state-changing
  method keeps its method via `308`, and the ACME challenge path stays on `:80`.
- **Strict SNI rejection (`sniStrict: true`).** Setting `minVersion: VersionTLS12` and
  `sniStrict: true` on `tls.options.default` rejects unknown or missing SNI during the TLS
  handshake with `TLSV1_ALERT_UNRECOGNIZED_NAME` (verified on `traefik:v3.8.2` for both
  `custom-cert` and ACME stores), matching the retired Nginx `ssl_reject_handshake on` behavior.
- **Static config rendering for `SYMMETRY_TRAEFIK_TRUSTED_IPS`.** Traefik v3 ignores every CLI
  flag and environment variable whenever `--configFile` is used (`--configfile`: "If specified all
  other flags are ignored"). The per-mode static configuration therefore lives in Compose `configs`
  (`static-<mode>`) so `SYMMETRY_TRAEFIK_TRUSTED_IPS`, `SYMMETRY_TRAEFIK_ACME_EMAIL`, and
  `SYMMETRY_TRAEFIK_DNS_PROVIDER` are interpolated directly into `/etc/traefik/traefik.yaml`.
- **Tailnet certificates are per router.** Traefik's tailscale provider enumerates domains only
  from HTTP/TCP routers whose `tls.certResolver` equals its resolver name
  (`pkg/provider/tailscale/provider.go`, `findDomains`) and never from
  `tls.stores.default.defaultGeneratedCert`, which only the ACME provider reads. It also dials the
  host daemon's `/var/run/tailscale/tailscaled.sock`; `TS_AUTHKEY` inside the edge container does
  nothing. The mode therefore mounts the daemon socket read-only
  (`SYMMETRY_TAILSCALE_SOCKET_DIR`), sets `certResolver: symmetry` on `routers-tailscale` only, and
  renders no TLS store at all.
- **Paerser rejects an empty standalone `tls` block** (`tls cannot be a standalone element`), so
  the tailscale TLS file carries a comment and no YAML; an empty `tls: {}` document would fail
  configuration loading for the whole file provider.

## Intended Advance

1. Operators choose gateway (Traefik default vs. BYO loopback) and database/runtime mode
   (`external-pg`, `bundled-pg`, `solo`) independently, without copy-pasting or hand-editing
   production Compose files.
2. Four TLS modes with one knob: `custom-cert` (files), `acme-http`, `acme-dns` (DNS provider
   credentials through an optional env file) and `tailscale` (host-enrolled `tailscaled`, socket
   directory mounted read-only), each rendered from Compose `configs`
   (`static-<mode>` + `routers-<mode>` + `<mode>` TLS source) while sharing
   `docker/traefik/dynamic/policy.yaml`.
3. A documented BYO reverse-proxy contract for Caddy, Nginx, Cloudflare Tunnel and Envoy in front
   of `127.0.0.1:4000`, including `X-Forwarded-Proto`, `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`,
   `/socket` upgrades and the required security headers.
4. `docker/traefik/dynamic/policy.yaml` is the single home for the middlewares, header set, CSP,
   control upstream and `tls.options.default` (`VersionTLS12` + `sniStrict: true`);
   deployment-specific values (`PHX_HOST`, `SYMMETRY_TLS_MODE`, `SYMMETRY_TRAEFIK_TRUSTED_IPS`,
   `SYMMETRY_TRAEFIK_ACME_EMAIL`, `SYMMETRY_TRAEFIK_DNS_PROVIDER`) are interpolated by Compose
   `configs`.

## Resolved Decisions (former Open Questions)

1. **Compose layering surface:** `compose.production.yaml` keeps Traefik as the default `edge`
   (no `--profile`, no extra file). `compose.byo-proxy.yaml` is the single opt-out overlay: it
   profiles `edge` out and publishes `control` on loopback. `compose.bundled.yaml` stays an
   orthogonal database overlay and stacks with either gateway choice.
2. **`docker/edge-nginx.conf`:** deleted. The BYO reference snippets (Caddy, Nginx, Cloudflare
   Tunnel, Envoy) live in `docs/runbooks/deployment.md` §10.2.
3. **Traefik patch pin:** `v3.8.2` was the latest stable v3 release at activation (GitHub
   releases, 2026-12-10). The image tag is exact — never `:latest` or a floating `:v3` — and the
   `release` audit asserts it.
4. **ACME DNS-01 credentials vs. `release-assets.ts` parity:** provider credentials arrive through
   the optional env file `SYMMETRY_TRAEFIK_ENV_FILE`
   (`./docker/traefik/edge.env`, Compose `required: false`), so arbitrary DNS variables never
   appear in `.env.production.example` or the interpolation parity set. The provider name is set by
   `SYMMETRY_TRAEFIK_DNS_PROVIDER` (default `cloudflare`) and the optional ACME contact email by
   `SYMMETRY_TRAEFIK_ACME_EMAIL`.
5. **CSP hash single source of truth:** `.harness/checks/release-assets.ts` parses
   `frontend/index.html`, hashes each inline `<script>`, and fails the `release` group when the
   Traefik CSP `script-src` list diverges in either direction (missing hash or stale hash).

## Done when

1. **Compose matrix resolves.** `docker compose … config --quiet` passes for
   `compose.production.yaml`, `+ compose.bundled.yaml`, `+ compose.byo-proxy.yaml`,
   `+ compose.bundled.yaml + compose.byo-proxy.yaml`, and `compose.solo.yaml`, and for each of the
   four `SYMMETRY_TLS_MODE` values; an unsupported mode fails resolution. Covered by
   `containers.traefik-compose`.
2. **All four TLS modes load the real configuration and attempt issuance.** `traefik:v3.8.2`
   starts each mode with the rendered static config, routers and TLS source, answers its loopback
   ping entrypoint, and reaches a certificate source without live credentials: the ACME modes log
   `Unable to obtain ACME certificate for domain` for `PHX_HOST` against an unreachable directory,
   and `tailscale` logs `Unable to fetch certificate for domain` for its `<machine>.<tailnet>.ts.net`
   host; no other `ERR` line is allowed, and a world-readable `acme.json` is refused. Covered by
   `containers.traefik-tls-modes`.
3. **`custom-cert` end-to-end passes in CI (`--group containers`).** The real
   `compose.production.yaml` + `compose.bundled.yaml` stack behind Traefik proves: TLS 1.2 and 1.3
   on `PHX_HOST`; permanent HTTP→HTTPS redirects (`301` GET, `308` POST) with the ACME challenge
   path staying on `:80`; `/healthz` and `/portal` with all five security headers, the pinned CSP
   hash (the exact `script-src` list from `frontend/index.html`) and correct asset MIME types;
   `410 protocol_retired` on `/api/v1/*`; a real `101 Switching Protocols` on `/socket` with a live
   instance credential (the same credential without `Upgrade`/`Connection` fails with `400`, so the
   upgrade demonstrably traverses the edge); a 64 KiB Azure DevOps webhook body accepted from the
   trusted edge address and a spoofed `X-Forwarded-Proto` rejected with `426 https_required` from
   an untrusted peer; unknown `Host` answered `404` on both `:80` and `:443` (no open redirect);
   unknown/missing SNI and TLS 1.1 rejected at handshake; no `forwardedHeaders.insecure`. Covered
   by `containers.traefik-edge`.
4. **BYO opt-out smoke passes.** `compose.byo-proxy.yaml` starts no Traefik container, binds
   `control` to `127.0.0.1:<port>`, serves `/healthz` and `/portal` over loopback, rejects a
   spoofed `X-Forwarded-Proto: https` from an untrusted peer, and accepts the same header from a
   peer inside `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`. Covered by `containers.byo-proxy`.
5. **Release audit and docs stay consistent.** `.env.production.example`,
   `.harness/checks/release-assets.ts`, `scripts/release/live-entra-smoke.ts`,
   `.harness/tests/live-entra-smoke.test.ts` and `docs/runbooks/deployment.md` agree:
   `SYMMETRY_TLS_MODE` is documented and validated, certificate files are required only for
   `custom-cert`, the edge CSP hash equals `frontend/index.html`, `SYMMETRY_BACKEND_SUBNET` pins the
   edge network and the template's `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` names it, and every compose
   interpolation (including `compose.byo-proxy.yaml` and `SYMMETRY_TAILSCALE_SOCKET_DIR`) is
   documented.
6. **Gates and limits.** `bun run .harness/check.ts --group release`, `--group hygiene` and
   `--group containers` pass, `bun x tsc --noEmit -p tsconfig.harness.json` and
   `bun test ./.harness/tests` pass, every hand-written maintained source file stays `<= 1,000
   LOC`, and no `.sh`, `.js` or `.mjs` script is added.
