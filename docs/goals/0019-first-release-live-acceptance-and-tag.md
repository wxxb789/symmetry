# Goal 0019 — First Release Live Entra ID Acceptance & Tag Cut

Status: draft — external acceptance; record when decided

## Context & Purpose

Goal `0018` delivers verified production container builds, cross-platform `symmetryd` release
packaging, CI Docker gates, `.env.production.example`, `CHANGELOG.md`, and updated v2 operator
documentation. Before tagging the first public release (`v2.0.0-alpha.1` or `v2.0.0`), the owner
must perform one live acceptance check with a real Microsoft Entra ID App Registration (which only
the owner can provision and sign into).

**Prerequisite:** Goal `0018` accepted and merged on `main`.

## Acceptance Evidence (Owner-Run, Not Agent-Executed)

This goal is **external acceptance** (recorded when the owner completes verification, not executed
by an unattended agent):

1. Provision or select a real Microsoft Entra ID App Registration with PKCE SPA callback and
   `api://<ENTRA_CLIENT_ID>/Instance.Enroll` scope per the v2 deployment runbook.
2. Boot `compose.production.yaml` (or `compose.yaml`) with real Entra ID credentials and verify:
   - Browser PKCE login at `/portal` succeeds and loads the Solid 2.0 surfaces.
   - `symmetryd enroll` and `symmetryd serve` connect cleanly and appear online in Fleet Console.
   - One interactive Workroom turn completes end-to-end with live timeline streaming.
3. Choose the release tag (e.g., `v2.0.0-alpha.1` or `v2.0.0`), push the tag to `wxxb789/symmetry`,
   and confirm `.github/workflows/release.yml` publishes the GitHub Release (`symmetryd` binaries +
   `SHA256SUMS`) and GHCR `symmetry-control` image cleanly.
