# Goal 0019 — First Release Live Entra ID Acceptance & Tag Cut

Status: archived 2026-12-12 — owner authorized the direct `v0.2.0` release on the automated
Layer 1 + Layer 2 verification.

## Context & Purpose

Goal `0018` ships the verified production container images, the cross-platform `symmetryd`
release packaging, `.env.production.example`, and the v2 operator documentation. The only
release fact that automated suites cannot prove is real Microsoft Entra / Azure tenant
behaviour with the owner's App Registration.

Layer 1 (single-tier suites) and Layer 2 (`bun run e2e/run.ts`, the `containers` gate) already
prove continuously against the production images:

- real browser PKCE, the login-transaction fence, CSRF/Origin checks and `410 protocol_retired`,
- real daemon device-code enrollment, heartbeat sync and live Fleet Presence,
- Workroom creation, admitted turns, tool approval, pre-egress secret scrubbing and diff projection,
- two-browser driver handoff through the `take_driver` CAS, including stale-revision rejection,
- virtualized timeline scrolling, "Jump to latest" and live `redaction_applied` quarantine,
- UI logout with immediate WebSocket disconnect, `group_revalidation_required` redirect, and
  instance revocation disconnect.

Layer 3 was therefore a ~2-minute owner smoke plus the signed tag cut, with
`scripts/release/live-entra-smoke.ts` (strict TypeScript on Bun; no shell script, no `.mjs`) as
the helper. **Owner decision (2026-12-12):** Layer 3 is retired as a release gate; the script
remains an optional diagnostic and still never cuts or pushes a tag. See
[Owner decision and acceptance record](#owner-decision-and-acceptance-record-2026-12-12).

## Release Versioning Policy (Owner Decision, 2026-12-11)

Symmetry v2 releases start at **`0.2.0`** (tag `v0.2.0`), not `2.0.0`: "v2" names the architecture
and wire generation, never the package version. Later releases default to a patch bump
(`0.2.1`, `0.2.2`, ...). `control/mix.exs` carries `version: "0.2.0"`, and
`.github/workflows/release.yml` derives the `symmetryd` version, the image tags and `:latest`
from the pushed tag, so the tag is the only release input. The smoke script refuses a version
outside `0.x.y`, including `v2.0.0` and `v2.0.0-alpha.1`.

## Prerequisites (Owner)

1. A Microsoft Entra ID App Registration configured per
   [`../../runbooks/deployment.md`](../../runbooks/deployment.md) §2: SPA redirect
   `https://<PHX_HOST>/portal/auth/callback`, public client flows, `api://<ENTRA_CLIENT_ID>`
   Application ID URI, delegated `Instance.Enroll`, and `requestedAccessTokenVersion: 2`.
2. A filled `.env.production` for `compose.production.yaml` (real database, Entra IDs, Cloak key,
   TLS certificate/key) and a running or startable deployment host with Docker Compose v2.
3. The release `symmetryd` binary on `PATH`, or pass `--daemon /path/to/symmetryd`.

## Owner Checklist (~2 Minutes, 2 Clicks)

Optional diagnostic, not a release gate — see
[Owner decision and acceptance record](#owner-decision-and-acceptance-record-2026-12-12).
Run from the repository root:

```sh
bun run scripts/release/live-entra-smoke.ts --version 0.2.0
```

Useful flags: `--help`, `--dry-run` (validate `.env.production` and print the plan only),
`--env-file`, `--compose-file`, `--daemon`, `--no-start` (require an already-running deployment),
`--wait-seconds`, `--enroll-timeout`.

The script binds the acceptance transcript to the exact checkout: it requires a clean tracked
tree, records `git rev-parse HEAD`, and prints the tag command with that commit. It also requires
the deployed Control `/healthz` to report `version: "0.2.0"` and the tested `symmetryd` to report
`0.2.0` (release build, with commit metadata) or `0.2.0-dev` (local pre-tag build). A version or
commit mismatch fails before the owner clicks, including with `--no-start`.

The script performs the following and stops on the first failure:

1. **Automated preflight.** Validates `.env.production` (required keys, no template placeholders,
   HTTPS `SYMMETRY_PUBLIC_ORIGIN` matching `PHX_HOST`, no auth bypass), verifies the clean checkout
   and `symmetryd version`, then runs
   `docker compose -f compose.production.yaml --env-file .env.production up -d` unless
   `--no-start` is given, then verifies:
   - `control-migrate` exited `0` (`SymmetryControl.Release.migrate()`),
   - `GET /healthz` returns `{"status":"ok","version":"0.2.0"}` matching `--version`,
   - `GET /api/v2/auth/config` pins `https://login.microsoftonline.com/<ENTRA_TENANT_ID>/v2.0`,
     the expected `client_id`, and `api://<ENTRA_CLIENT_ID>/Instance.Enroll`,
   - `POST /api/v1/runs` returns `410 protocol_retired` before body parsing,
   - `GET /portal` serves the built Solid shell.
2. **Owner click #1 — browser PKCE.** Opens `https://<PHX_HOST>/portal` in the message and waits
   for confirmation that the real Entra sign-in loaded the signed-in shell.
3. **Owner click #2 — daemon device code.** Runs `symmetryd enroll --state <temp>/state.db
   --hostname live-entra-smoke-<8-hex> --control https://<PHX_HOST>` into a throwaway state
   directory, prints the live device-code prompt, then verifies `symmetryd enroll` exits `0`,
   `symmetryd status` reports the instance id, and `symmetryd heartbeat` is accepted by Control.
4. **Cleanup.** Revokes the throwaway daemon instance through the running control release and
   deletes the temporary state directory, including on failure paths.
5. **Tag instruction.** Prints, but never runs:

   ```sh
   git tag -s v0.2.0 <HEAD_SHA> -m "Symmetry v0.2.0" && git push origin v0.2.0
   ```

## Remaining Irreducible Facts (Why Live-Tenant Verification Still Exists)

1. **App Registration platform & redirect URI parity:** real Azure accepts the SPA callback
   `https://<PHX_HOST>/portal/auth/callback` and returns CORS headers for the browser PKCE token
   exchange.
2. **Real delegated token shape:** real Entra issues a `ver: "2.0"` access token with
   `aud == <ENTRA_CLIENT_ID>`, `azp == <ENTRA_CLIENT_ID>`, and `scp` containing `Instance.Enroll`.
3. **Real JWKS fetch & TLS chain:** production `EntraJwks` fetches Microsoft signing keys over the
   public internet from `https://login.microsoftonline.com/<ENTRA_TENANT_ID>/discovery/v2.0/keys`.
4. **Real tenant Conditional Access / group claim format:** with `ENTRA_REQUIRED_GROUP_ID` set,
   real Entra emits `groups: [...]` rather than an overage `_claim_names.groups` reference.

## Owner Decision and Acceptance Record (2026-12-12)

The owner authorized cutting `v0.2.0` directly, without the manual live Entra click-through, on
the automated evidence below, and established the standing policy that Symmetry strict release
verification is fully automated with zero human intervention.

- **Layer 1:** control (`mix test`, prod compile, prod auth surface, runtime guards), daemon
  (`go vet`, `go test -race`), contracts (raw-JSON scan + Draft 7 parity across
  Elixir/Go/TypeScript), frontend (typecheck, lint, vitest, build), hygiene and release groups
  green on `main`.
- **Layer 2:** `bun run e2e/run.ts` — the `containers` gate — boots the production control and
  daemon images in an isolated Compose network with an ephemeral Entra-compatible identity
  provider and runs J1–J6: real browser PKCE sign-in and group policy over the production
  release; real daemon device-code enrollment and live Phoenix Fleet Presence; Workroom
  creation, admitted turn, live approval, secret scrubbing and diff projection; two-browser
  driver handoff through the real `take_driver` CAS; virtualized timeline scrolling, "Jump to
  latest" and live redaction in both browsers; UI logout, group-revalidation redirect and
  instance revocation. CI runs the same group on every pull request.
- **CI browser tests:** the `frontend` group runs Playwright Chromium and the vitest browser
  suite.
- **CI state:** `main` push run `48932418603` on commit `3ab86929` is green for control,
  daemon, contracts, frontend, containers, hygiene, release assets and the Windows process-tree
  job; the `containers` job ran the zero-human full-stack E2E. This release-prep commit is
  checked by the same groups through its pull request.

Recorded gap, not a passed fact: the real Microsoft Entra tenant click-through was **not** run.
The four irreducible facts in the previous section remain verified only against the harness
identity provider, so `0.2.0` must not be described as live-tenant accepted. Running
`bun run scripts/release/live-entra-smoke.ts --version 0.2.0` against the owner's real tenant
remains the way to close the gap, and its transcript would be recorded in a new evidence
document.

The signed `v0.2.0` tag, the GitHub Release and GHCR publication are cut by the owner from the
release commit after this goal's archive pull request merges. None of them is claimed here, and
no agent performs the tag cut.
