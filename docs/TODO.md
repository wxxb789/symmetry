# TODO

Manual tasks and deferred maintenance discovered during scoped changes.

## Rules

- Done items move to `docs/archive/CLOSED-TODO.md`; this file holds only undone or in-progress items.
- When a closed part and an open residual share an item, the closed part moves to the archive and the residual stays here with a line saying where it went.
- Entries in `docs/archive/CLOSED-TODO.md` older than six months may be deleted.

A bullet that carries no `- [ ]`/`- [x]` marker is a decision note, not a tracked item: it stays
where it is and is neither moved to `docs/archive/CLOSED-TODO.md` nor deleted with it.

## Pre-v2 backlog

The whole pre-v2 backlog — items recorded 2026-09 through 2026-11 against paths Goal `0011`'s v2
cutover deleted — moved on 2026-12-11 to `docs/archive/CLOSED-TODO.md` under
`## Superseded by Goal 0011 v2 cutover`. Reopen one of those items only with a current
reproduction on `main`.

## Frontend performance

- [ ] Run Gate 4 (`pnpm --filter @symmetry/frontend test:perf`) on an idle
      reference machine. At `215bac55` on 2027-01-01 it failed three of three runs
      on a shared, non-idle Windows host (EPYC 7763), only in the upward-scroll
      scenario: p99 8.81 / 11.25 / 21.18 ms against < 8 ms (the last with the CPU
      saturated; the last two runs also dropped 1.32% and 5.66% of frames against
      < 1%). p95, anchors (0 px), heap and both soaks passed.
      No reference-host result exists, so this is not yet a confirmed
      regression; run `cf12378d` too if it fails there.

## Follow-ups from the 2027-01-01 leftover audit

Items below were verified open on `main` at `215bac55` and left out of the follow-up PR
(`fix/refactor-followups`) because they are not small or need a design. Item ids (`L0xx`)
refer to that audit.

### Daemon

- [ ] L011: `state.RecordManagedLaunch` and `RecordSwitchReceipt` have no production
      caller, so the collector never recognizes a managed-session origin or an imported seed
      and uploads those lines as `local_adhoc`. Recording the native session id after the
      child starts leaves a window; write a launch-intent row before start (harness kind,
      worktree identity, Run id) that the authority treats as proof-missing until the id
      is bound, and record the switch receipt after `WriteMarker` in the agentswitch convert
      path.
- [ ] L012: a `switch_completion` or `stop_proof` outbox row whose local settlement cannot be
      proven is re-sent and logged on every tick. Once Control has accepted the body, retry
      only the local settlement, with backoff from `outbox.attempts`; this needs
      `accepted_at`/`last_attempt_at` on the outbox row and a state schema bump.
- [ ] Replay evidence capture is still bounded at 2 s per receipt inside the 5 s heartbeat
      budget, and the same pass releases the stop, so one slow replay can drop that Diff
      evidence (L112/L117/L189). The live path now has its own 30 s budget.
- [ ] Measure the 5 s seed-acknowledgement wait and the 5 s collector Git probe limit on a
      loaded Windows host; `internal/execution` also fails intermittently there under
      full-suite load ("context deadline exceeded", "receipt at evidence time = <nil>").
- [ ] Stage commands on automation instances run as the daemon's OS user, so they can read
      the isolated token file and the parent's environment. Document or provide a separate
      OS principal for them (deployment item).
- [ ] L055: review and gate commands still reach on-disk VCS credentials (gh/az config, Git
      credential helpers) through `HOME`. Report the `shared_personal` credential profile to
      Control and show the designed Task-header disclosure; as partial hardening, drop
      `SSH_AUTH_SOCK`/`SSH_AGENT_PID` and point `GH_CONFIG_DIR`/`AZURE_CONFIG_DIR` at empty
      directories in `ReviewEnv`.
- [ ] L193(c): a supervised exit with no OS stop proof (`Run.Supervise` returning
      `ErrWorktreeReleaseNotProven` while keeping the lock) has no direct test; it needs a
      stop-failure seam in `supervise` or `proc`.
- [ ] With a forged or corrupted enrollment scope, `recover` drains the outbox before
      `openRuntimeAt` refuses the scope, because the outbox is not enrollment-scoped. Decide
      whether that order is intended, then add a `recover`-level scope test.

### Control and contracts

- [ ] L006: `mix xref graph --format cycles` still reports four runtime cycles (lengths 83,
      7, 2 and 2). Compile-connected cycles are now gated at zero.
- [ ] `RelayStageRequest.excluded_paths` is bounded by count (512) but not by length, while
      `worktree_relay_transfers.excluded_paths` is `varchar(255)[]`: a path over 255
      characters makes the insert raise inside the transaction and Control return 500. Bound
      the item length in TypeSpec (and in the daemon's collector) or widen the column.
- [ ] The Diff Projection `branch` is bounded at 256 characters by the contract
      (`maxLength: 256`) but at 256 bytes by Control (`snapshot_relay.ex`
      `byte_size(branch) > 256`), so a long non-ASCII branch name is refused as
      `invalid_diff_projection` and the daemon retires that evidence. Count code points in
      Control, or lower the contract bound.
- [ ] The derived PR-review Task title (`External PR review: <full_name>#<n>`,
      `pr_review/human_fallback.ex`) has no explicit bound; Azure repository names are not
      verified to keep it under `tasks.title varchar(255)`.
- [ ] Restore a Replay-classification witness: no Control test reads
      `contracts/generated/protocol-transitions.json` since the suite rebuild in `215bac55`,
      and the `contracts/protocol.md` section 8 table still cites the deleted witness files.
      Either add a test that checks each shipped transition's replay class, or rewrite the
      table against the current suites.
- [ ] `control/test/database/auth_cache_test.exs:50` failed once in one full run and then
      passed 200 repeats; diagnose it if it recurs.
- [ ] Add a `mix hex.audit` (or `mix deps.audit`) gate. `mix deps.get` currently reports
      `cloak 1.1.4` EEF-CVE-2026-95105 (AES-CTR without authentication) and `cloak_ecto 1.3.0`
      EEF-CVE-2026-94206 (PBKDF2 iteration count). Neither has a fixed release; Symmetry uses
      only `Cloak.Ciphers.AES.GCM` and `Cloak.Ecto.Binary`, so it is not affected. Upgrade
      when fixes ship.

### Operations and tests

- [ ] The portal has no control to revoke an instance, although the design's credential
      table lists it as a portal action; operators call the API with a session cookie and
      CSRF token (runbook `symmetryd-onboarding.md` section 6.1). `forfeit_instance` with
      `declared_lost` has no route.
- [ ] L204: the cleanup in `scripts/release/live-entra-smoke.ts` `main()` (revoke the
      instance, remove the state directory) has no test seam.
- [ ] The browser suite prints 204 `RUN_WITH_ANCESTOR_OWNER` warnings raised inside
      `@solidjs/router` 2.0.1 (not yet reported upstream) and 6 `ResizeObserver loop`
      messages from the virtualizer tests.

## SEO / repository metadata

- [ ] Upload `docs/assets/symmetry-social-preview.png` as the GitHub social
      preview. GitHub has no REST/GraphQL API for this: open
      **Settings → Social preview → Edit → Upload an image**, then confirm the
      card renders on the repository page. The image is 1280×640 and mirrors the
      README banner (`docs/assets/symmetry-banner.png`).
