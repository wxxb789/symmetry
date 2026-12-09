# Goal 0017 — GDD Autonomous Pipeline, Native `git`/`gh`/`az` Publication & Isolated External PR Review Automation

Status: provisional — refine before activation

## Context & Purpose

Completing Symmetry v2's execution continuum ([`daemon-harness-and-automation.md`](../design/daemon-harness-and-automation.md) §3, [`architecture-and-auth.md`](../design/architecture-and-auth.md) §5), this goal adds:
1. **Mode 2 (GDD Autonomous Pipeline)** on top of interactive Workrooms—adopting dirty interactive worktrees via checkpoint commit, freezing an immutable Git commit OID at `cross_review` / `verify_gates` / `open_pr`, running independent cross-family review and checks on a clean disposable checkout, supporting atomic **`Pause & Take Over`** + **`Resume GDD`**, and verifying live remote PR source refs via native `git`, `gh`, and `az` (`az devops invoke` Git Refs API).
2. **Mode 3 (External Webhook & Cron Automation)**—handling GitHub HMAC-SHA256 and Azure DevOps HTTPS Basic Service Hook deliveries with two-layer delivery + semantic deduplication, executing external PR reviews **strictly** inside an externally isolated profile (tool-free API call over exported bounded diff/context packet, or separate unprivileged container with zero access to daemon IPC/state/personal `$HOME`/shared Git objects/posting creds), and posting commit-bound review comments through an atomically `'pending' -> 'dispatch_admitted'` takeover-fenced deterministic poster (falling back to a human-review Inbox Task if no qualified isolated runner is available).

**Prerequisite:** Goals 0012 and 0013 accepted (Goal 0014 optional for `exportable_to_pr_review` doc/memory integration; Goal 0016 surfaces the Mode 2/3 controls in UI).

## Intended Advance

1. **GDD Autonomous Pipeline (`Mode 2`)**:
   - Durable `gdd_stage_intents` state machine (`pending | dispatch_admitted | running | succeeded | already_issued | potentially_issued | aborted_before_send | failed | unknown_needs_readback | superseded`) binding `(task_id, mode_generation, contract_rev, check_policy_sha256, bundle_revision_id, subject_commit_oid, action_key)`.
   - Clean disposable checkout (`$TEMP/symmetry-verify-<run_id>`) for `cross_review` and `verify_gates`; honest publication boundary distinguishing dedicated isolated VCS credentials from shared personal OS accounts (requiring human confirmation before publishing on shared personal accounts).
   - Native `git`, `gh`, and `az` deterministic publication with all-state (`open`/`closed`/`merged`/`abandoned`) `action_key` reconciliation, GitHub `headRefOid` check, and Azure DevOps live `sourceRefName` `objectId` check in `PR.forkSource.repository.id` when `forkSource` is present (or rejecting fork PRs for managed GDD publication; never using `lastMergeSourceCommit.commitId`).
2. **External PR Review & Cron Automation (`Mode 3`)**:
   - GitHub raw-body HMAC (`X-Hub-Signature-256`, `X-GitHub-Hook-ID`, `X-GitHub-Delivery`) and Azure DevOps Service Hook HTTPS Basic (`subscriptionId`, `notificationId`) webhook ingestion with transactional `webhook_deliveries` + `Oban.insert/2`.
   - Bounded, read-only exported evidence packet builder (diff + selected head blobs + `exportable_to_pr_review` docs + quoted `<untrusted-pr-data>` metadata; zero `.git` objects, zero repo `.mcp.json`/hooks/skills).
   - Default tool-free API reviewer profile + optional unprivileged isolated container automation profile, paired with the separate deterministic commit-bound poster (`gh api .../pulls/{number}/reviews -f commit_id=...` and `az devops invoke ... pullRequestThreads --api-version 7.1` iteration-bound) fenced by atomic `'pending' -> 'dispatch_admitted'` PG admission.

## Open Questions to Refine Before Activation

- Confirm whether Phase 1 ships with the **tool-free structured-output API reviewer** as the primary Mode 3 profile (recommended as simplest/safest zero-infrastructure path) or also requires a Docker/containerized automation runner image in the same goal.
- Confirm which real test GitHub and/or Azure DevOps sandbox repository credentials the owner will provide for live end-to-end verification (versus mocked provider API harnesses for CI).

## Provisional Acceptance Basis

Before activating this goal, refine into a standalone `Done when` section verified by:
- End-to-end Mode 2 tests proving dirty worktree adoption, immutable `subject_commit_oid` disposable verification, atomic `Pause & Take Over` invalidating stale stage receipts, all-state `action_key` crash readback (retaining `unknown_needs_readback` when ambiguous), GitHub `headRefOid` + Azure DevOps `forkSource.repository.id` live ref mismatch rejection, and shared-account human confirmation gate.
- End-to-end Mode 3 tests covering both same-team and external-fork PR webhooks (GitHub HMAC + ADO Basic), verifying: untrusted fork `.mcp.json`/hooks/PR prompt injection cannot reach daemon IPC, personal `$HOME`, or posting credentials; atomic takeover before `'dispatch_admitted'` yields `superseded` with zero HTTP send, whereas takeover after `'dispatch_admitted'` yields `potentially_issued` / `unknown_needs_readback` until reconciled; fallback creates an Inbox human-review Task when no isolated runner is configured.
- `mix test` and `go test -race ./...` pass cleanly.
