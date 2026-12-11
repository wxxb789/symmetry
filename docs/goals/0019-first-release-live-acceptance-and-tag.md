# Goal 0019 — First Release Live Entra ID Acceptance & Tag Cut

Status: draft — external acceptance; record when decided

## Context & Purpose

Goal `0018` delivers verified production container builds, cross-platform `symmetryd` release
packaging, CI Docker gates, `.env.production.example`, `CHANGELOG.md`, and updated v2 operator
documentation. Before tagging the first public release (`v0.2.0`), the owner must perform one live
acceptance check with a real Microsoft Entra ID App Registration (which only the owner can
provision and sign into).

**Prerequisite:** Goal `0018` accepted and merged on `main`.

## Release Versioning Policy (Owner Decision, 2026-12-11)

Symmetry v2 releases start at **`0.2.0`** (tag `v0.2.0`), not `2.0.0`: "v2" names the architecture
and wire generation, never the package version. Every later release defaults to a patch bump
(`0.2.1`, `0.2.2`, ...) unless the owner decides otherwise. `control/mix.exs` carries
`version: "0.2.0"`, and `.github/workflows/release.yml` derives the `symmetryd` version, the image
tags and the `:latest` tag from the pushed tag, so the tag is the only release input. Tagging and
creating the GitHub Release are owner actions; no agent performs them.

## Acceptance Evidence (Owner-Run, Not Agent-Executed)

This goal is **external acceptance** (recorded when the owner completes verification, not executed
by an unattended agent):

1. Provision or select a real Microsoft Entra ID App Registration with PKCE SPA callback and
   `api://<ENTRA_CLIENT_ID>/Instance.Enroll` scope per the v2 deployment runbook.
2. Boot `compose.production.yaml` (or `compose.yaml`) with real Entra ID credentials and verify:
   - Browser PKCE login at `/portal` succeeds and loads the Solid 2.0 surfaces.
   - `symmetryd enroll` and `symmetryd serve` connect cleanly and appear online in Fleet Console.
   - One interactive Workroom turn completes end-to-end with live timeline streaming.
3. Push the release tag `v0.2.0` to `wxxb789/symmetry`, and confirm
   `.github/workflows/release.yml` publishes the GitHub Release (`symmetryd` binaries +
   `SHA256SUMS`) and GHCR `symmetry-control` image cleanly.
