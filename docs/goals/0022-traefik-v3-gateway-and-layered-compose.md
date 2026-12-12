# Goal 0022 — Traefik v3 Default Gateway & Layered Production Compose

Status: provisional — refine before activation

## Context & Purpose

Symmetry v2's `compose.production.yaml` currently hardcodes an Nginx `edge` container
(`nginx:1.27.5-alpine` with `docker/edge-nginx.conf`) that requires operators to manage and mount
static TLS certificate/key files (`SYMMETRY_TLS_CERT_FILE`, `SYMMETRY_TLS_KEY_FILE`) by hand. It
provides no automated ACME issuance — particularly DNS-01 for intranet deployments that must never
expose port 80 publicly — and offers no clean opt-out for teams that already standardize on Caddy,
Nginx, Cloudflare Tunnel, or Envoy.

This goal upgrades Symmetry's default production edge proxy to **Traefik v3** (`v3.8.2` pinned)
with four first-class TLS modes (`acme-http`, `acme-dns`, `tailscale`, `custom-cert`), paired with
a clean **BYO reverse proxy opt-out** and layered Compose profiles that compose cleanly with Goal
`0020` (cloud-managed PG 18) and Goal `0021` (`symmetry-solo` / bundled PG 18).

**Prerequisite:** Goal `0021` accepted (builds on `0021`'s multi-mode Docker/Compose layout and
`symmetry-solo`; integrates cleanly with Goal `0020`'s external PG 18 configuration when used).
Refine this document against Goal `0021`'s landed Compose layout and update `Status:` to `ready`
before activation.

## Confirmed Owner Decisions & Material Bounds

1. **Traefik v3 (pinned to latest stable `v3.8.2`) is the default production reverse proxy** in
   `compose.production.yaml`, supporting four explicit TLS modes:
   - `acme-http`: automated ACME HTTP-01 TLS issuance for publicly reachable hosts;
   - `acme-dns`: automated ACME DNS-01 TLS issuance for **intranet HTTPS without public internet
     exposure**;
   - `tailscale`: Tailscale certificate resolver for private tailnet deployments;
   - `custom-cert`: operator-provided certificate and key files.
2. **Clean BYO reverse proxy opt-out:** Operators who prefer Caddy, Nginx, Cloudflare Tunnel, or
   Envoy can opt out of Traefik cleanly (e.g., Compose profile `--profile traefik` or an explicit
   override binding `control` strictly to `127.0.0.1:4000` with no Traefik container started),
   backed by a documented reverse-proxy contract covering `X-Forwarded-Proto`,
   `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`, WebSocket `/socket` upgrades, and required edge security
   headers.
3. **Edge security parity (zero weakening):** Traefik v3 MUST enforce at least every boundary
   currently provided by `docker/edge-nginx.conf`:
   - TLS 1.2 / 1.3 only, host-pinned to `PHX_HOST` (rejecting mismatched `Host` / unknown SNI);
   - HTTP to HTTPS redirect (`308`, while allowing the ACME HTTP-01 challenge path in `acme-http`
     mode);
   - all five security headers (`Strict-Transport-Security`, `X-Content-Type-Options: nosniff`,
     `X-Frame-Options: DENY`, `Referrer-Policy: strict-origin-when-cross-origin`, and
     `Content-Security-Policy` preserving the exact Solid 2.0 theme-boot inline script hash) on
     every response;
   - WebSocket upgrade forwarding for `/socket` without buffering;
   - accurate `X-Forwarded-Proto: https` forwarding aligned with `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`
     so **Azure DevOps** webhook transport-security checks (`ingest_azure/3` in
     `control/lib/symmetry_control/webhooks.ex`) succeed through Traefik while still rejecting
     spoofed headers from untrusted peers, and untouched raw-body forwarding so **GitHub** webhook
     HMAC-SHA256 verification (`ingest_github/2`) validates cleanly;
   - **forbid `forwardedHeaders.insecure: true`** on Traefik entryPoints so external clients cannot
     spoof `X-Forwarded-Proto` or other forwarded headers (trust upstream forwarded headers only
     from explicitly configured CIDRs when nested behind another proxy).
4. **PostgreSQL 18 strictly preserved & PGlite dropped:** Layered Compose modes work with real
   PostgreSQL 18 (`external-pg`, `bundled-pg`, and `solo`); never downgrade PG or add PGlite.
5. **Zero-human automated verification & harness conventions:** All validation and container smoke
   tests run 100% automatically in CI via strict TypeScript + Bun under `.harness/` (no new
   `.sh`, `.js`, or `.mjs` scripts; every hand-written maintained source file `<= 1,000 LOC`).

## Intended Advance

1. **Layered Compose ergonomics:** Operators can combine orthogonal choices — gateway (`traefik`
   default vs. `byo-proxy` loopback binding) and database/runtime mode (`external-pg` vs.
   `bundled-pg` vs. `solo` from Goal `0021`) — without copy-pasting or hand-editing production
   Compose files.
2. **Four TLS modes in Traefik v3:** Operators switch between `acme-http`, `acme-dns`,
   `tailscale`, and `custom-cert` via documented configuration without maintaining bespoke reverse
   proxy templates, with clear separation of ACME storage permissions and read-only cert mounts.
3. **Documented BYO reverse-proxy contract:** Clear reference guidance in
   `docs/runbooks/deployment.md` for bringing Caddy, Nginx, Cloudflare Tunnel, or Envoy in front of
   `127.0.0.1:4000`, explicitly specifying `X-Forwarded-Proto`, `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`,
   `/socket` WebSocket timeouts/upgrades, and the required CSP/security headers.

## Provisional Basis for Acceptance

Before activation, tighten these provisional criteria into a standalone `Done when` section:

1. **Compose configuration matrix validates cleanly.** Every supported Compose layer/profile
   combination (`traefik` across all four TLS modes, BYO proxy loopback opt-out, and database
   modes from Goal `0021`) validates cleanly via `docker compose ... config --quiet` with
   `.env.production.example` (and mode-specific fixture envs) and passes
   `bun run .harness/check.ts --group release`.
2. **Traefik v3 end-to-end TLS, routing & header smoke passes in CI (`--group containers`).** A
   strict TypeScript + Bun container smoke test boots Traefik `v3.8.2` in front of `control` with
   ephemeral test certificates (`custom-cert` mode) and proves:
   - TLS 1.2/1.3 termination on `PHX_HOST`, HTTP-to-HTTPS redirect, and rejection of unknown
     `Host`/SNI;
   - `/healthz`, `/portal` (with all five security headers and asset MIME types), WebSocket
     `/socket` upgrade reachability, and `410 protocol_retired` on `/api/v1/*`;
   - Azure DevOps webhook ingress accepts `X-Forwarded-Proto: https` when forwarded from Traefik's
     trusted proxy CIDR (`SYMMETRY_WEBHOOK_TRUSTED_PROXIES`) while rejecting spoofed headers from
     untrusted peers (and Traefik entryPoints never set `forwardedHeaders.insecure: true`).
3. **All four TLS mode configurations load cleanly in Traefik `v3.8.2`.** Automated checks verify
   Traefik `v3.8.2` parses and initializes the static/dynamic configuration for `acme-http`,
   `acme-dns`, `tailscale`, and `custom-cert` with zero config errors (without requiring live
   Let's Encrypt, DNS provider, or Tailscale credentials in CI).
4. **BYO reverse-proxy opt-out smoke passes in CI (`--group containers`).** Automated smoke proves
   opting out of Traefik starts `control` bound strictly to `127.0.0.1:4000` (no Traefik container
   running), serves `/healthz` and `/portal` over loopback, and enforces the documented
   `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` contract.
5. **Release audit, docs & repo gates pass.** `.env.production.example`,
   `.harness/checks/release-assets.ts`, `scripts/release/live-entra-smoke.ts`,
   `.harness/tests/live-entra-smoke.test.ts` (updating required-key validation when Traefik
   replaces static `SYMMETRY_TLS_CERT_FILE`/`SYMMETRY_TLS_KEY_FILE` as universally required keys),
   and `docs/runbooks/deployment.md` stay fully consistent; `bun run .harness/check.ts --group
   release`, `--group hygiene`, and `--group containers` pass; every hand-written maintained source
   file stays `<= 1,000 LOC`.

## Open Questions & Refinement Needed Before Activation

Resolve these items against Goal `0021`'s accepted result before flipping `Status:` to `ready`:

1. **Compose layering surface:** Decide whether gateway selection (`traefik` vs. BYO) and
   database/solo selection from Goal `0021` use Compose `--profile` flags in one
   `compose.production.yaml`, composable `compose.*.yaml` overlays, or a hybrid — ensuring default
   `docker compose -f compose.production.yaml ... up -d` starts Traefik by default while keeping
   BYO opt-out a single documented flag/override.
2. **Disposition of `docker/edge-nginx.conf`:** Decide whether to delete `docker/edge-nginx.conf`
   cleanly upon Traefik cutover (moving a minimal BYO Nginx snippet into
   `docs/runbooks/deployment.md`) or keep it as an explicit BYO reference file.
3. **Traefik patch pin:** Confirm at activation time whether `v3.8.2` remains the latest stable
   Traefik v3 release or whether to pin a newer `v3.8.x` patch.
4. **ACME DNS-01 provider env vars vs. `release-assets.ts` parity:** Confirm how arbitrary
   DNS-provider credential env vars (e.g., Cloudflare, Route53, Azure DNS, Alidns) pass into
   Traefik without breaking `.harness/checks/release-assets.ts`'s strict parity check between
   `compose.production.yaml` interpolations and `.env.production.example`.
5. **CSP hash single source of truth:** Decide whether the Solid 2.0 theme-boot inline script
   SHA-256 hash should be asserted in `.harness/` against `frontend/index.html` so Traefik CSP
   headers can never silently drift from the frontend bundle.
