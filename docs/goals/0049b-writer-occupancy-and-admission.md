# Goal 0049b — Unify Writer Occupancy and Admit at One Wire Cutover

Status: provisional — refined 2026-12-27; ready for activation with [0040](0040-one-wire-stop-proof.md)
Cycle Budget: 24h maximum combined full cycle with 0040 (shared wire boundary; one PR)

**Prerequisite:** [0049a](0049a-replay-turn-start-and-publish.md) and [0044](0044-reconcile-historical-run-stops.md) accepted; the exact cutover and wire bump are authorized. [0040](0040-one-wire-stop-proof.md) is acceptance on this same head, not a later bump.
**Core Design:** [D1 stage 2/D6](../adr/0005-control-daemon-execution-lifecycle.md), [writer admission and release](../design/collaboration-and-context.md#32-physical-worktree-identity--mutual-exclusion-instance_id-worktree_id), and `contracts/protocol.md` Identity, Run, Stop and Delivery tables.

**Refinement (2026-12-27):** The combined `0049b` + `0040` cut ships exactly one wire bump,
`protocol_version` `2.1.0` → `2.2.0`, in this PR. Splitting `NoLaunchStop` or reservation from
the fence/`StopProof` cut was rejected: it would require a second bump or leave two
acquisition/proof authorities live. The scope is sized at the 24h maximum; internal commits
split contracts, Control, daemon and tests, not goal scope. `0046` protocol tables, `0047a`–`0047c`,
`0048a`–`0048c`, `0049a`, `0041`, and `0044` are on main (`310491e5` plus this branch).
`0049c` owns derived pause/drain and `legacy_retired`; Forfeit never satisfies `WaitStopped`;
Expiry retains occupancy; `run_stops` and `run_stops_legacy` remain intact. No refinement
decision outside D0–D9 or owner decision e5080 is required.

**Owner authorization (2026-12-27, Orca item 194, event e5132):** this wire version bump is
authorized to merge to `main`. Code only: no deployment, tag or release. The owner states
there is no running older deployment to migrate, so treat the cutover as a fresh install:
no drain or migration procedure is required beyond `protocol_version_mismatch` rejection and
the retained-evidence tests. The cutover test still proves an older `2.1.0` HTTP request and
channel join are refused while `2.2.0` requests progress and retained stop evidence/terminal
fences remain intact.

**Deferred permanently-refused turn rows (decision in this cut):** `0049a` left definitive
non-refreshable turn rejections pending for a later tick. Because this cut is a fresh-install
wire bump, those rows have no cross-version recovery target; the daemon retires definitive
permanently refused turn rows from the outbox (`AckOutbox`) after recording the delivery
attempt so they cannot accumulate forever, while ambiguous/refreshable failures remain
pending and replayable in sequence. `workroom_turn_receipt_recovery_test.go` pins the
retirement/retention split; no pre-cutover migration is required.

## Purpose and scope

For every writer entry point (interactive, GDD and switch target), durably journal the daemon's
UUIDv7 `claim_id`, reserve the registered worktree locally, then Admit with that same key and its
physical `local_worktree_id`. Control commits its claim in the admission transaction. Resolve
writer workdirs from the physical identity, not `display_path` or the daemon's CWD. Retries return
the same admission; while still admitted, recover an in-memory token by rotating its stored hash.
Stopping and ending are independent: commit at most one immutable stop for a new Run, and keep
its local lock until its exact Stop ACK. A daemon releasing a Run that never started uses verified
`NoLaunchStop`, a separate fenced, replayable transition. It is not OS stop evidence and cannot
satisfy switch I4; [0040](0040-one-wire-stop-proof.md#purpose-and-bounds) reserves `StopProof` for
actual `WaitStopped`. Diff publication failure cannot indefinitely suppress Stop.

Remove the stand-alone `POST /instances/{id}/worktree-claims` acquisition, `launch_id`, `receipt_id`,
`runtime_epoch`, `generation` and redundant incarnation echoes from the mutating wire, plus the
synthetic defaults. Preserve the database generation, CHECK and unique attempt index, credential
binding and exact-replay evidence. Use 0040's one StopProof; historical D8 evidence stays distinct
from the one-stop-per-Run rule. Retire old daemon wire versions, not historical evidence. Replace
generic 409 handling with documented error codes and retry actions. Heartbeat reconciliation and
derived pause are `0049c`; this cut ships and preserves the then-current pause semantics on its own.
Keeping either legacy or new identities as simultaneous acquisition authorities is not a safe cut.

## Done when

- `control/test/writer_occupancy_0049b_test.exs` proves over public HTTP on PostgreSQL 18 with
  committed rows:
  - The wire fence carries only `claim_id` (plus path `run_id`, bearer lease/instance credentials);
    `launch_id`, `receipt_id`, `runtime_epoch` and `generation` are absent from every mutating
    request/terminal/receipt/proof model; the old `POST /instances/{id}/worktree-claims` route is
    retired (`404`) and no second acquisition path exists.
  - A bound writer Admit with a daemon UUIDv7 `claim_id` and matching `local_worktree_id` creates
    exactly one Run/lease/request transition and binds `worktree_claims` in that transaction;
    unbound Admit refuses `binding_required`; a mismatched `local_worktree_id` refuses
    `binding_mismatch`; missing `claim_id` fails schema validation; `runs.claim_id` is globally
    unique; no synthetic session/launch/receipt default is stored or returned.
  - Exact eligible Admit replay for the same `claim_id`, instance and payload while the Run is
    still `claimed` returns the same Run/claim with a fresh usable `run_token` and invalidates the
    old token (old token rejected, new token accepted), without a second Run, lease, request
    transition or claim version bump. A different payload or foreign instance with the same key
    fails `idempotency_conflict` without mutation. Replay after Start returns `run_already_active`,
    mints no second incarnation and leaves the running lease hash/token unchanged.
  - Direct release accepts only the four-field `StopProof` naming the same Run and `claim_id`;
    a shape-valid proof naming an unknown/wrong claim fails `stop_proof_mismatch` without changing
    occupancy, `run_stops` or the Run; a valid proof commits exactly one immutable stop fact for a
    new Run; a different proof for the same Run fails without mutation. No occupancy to release
    returns `worktree_claim_not_found`, another owner returns `worktree_claim_not_owned`, an active
    switch fence returns `switch_in_progress`, and an invalid proof returns `unproven_stop`; none
    collapse to a generic `worktree_claim_conflict`. Exact replay returns the same ACK and never
    clears a successor; an old ACK/replay leaves a successor reservation and stop facts unchanged.
- `control/test/stop_proof_0040_test.exs` and `control/test/wire_cutover_0049b_test.exs` prove:
  - `StopProof` is the single proof model with exactly `run_id`, `claim_id`, `os_mechanism`,
    `wait_stopped` required; a switch stop naming an unknown `claim_id` is rejected without
    changing occupancy, the stop fact or switch state; the correct claim settles once and atomically
    ends the source Run; missing/retired proof fields fail the shared Elixir, Go and Bun/TS
    validators.
  - `NoLaunchStop` settles only a verified never-started admitted Run with the matching Run/claim:
    it records the separate immutable no-launch fact (no `run_stops`/`WaitStopped` row), clears
    only matching occupancy, exact replay returns the same ACK without mutation, and it settles
    once after End/Expiry beyond terminal grace without reopening the Run. A started Run or wrong
    claim is refused without mutation; `NoLaunchStop` cannot satisfy switch I4, and Forfeit never
    satisfies `WaitStopped`. Expiry alone retains occupancy.
  - A shape-valid `WaitStopped` stop cannot be replaced by never-started evidence; an old `2.1.0`
    HTTP request and channel join receive `protocol_version_mismatch` while `2.2.0` progresses;
    seeded retained `run_stops`/`run_stops_legacy` evidence and terminal fences stay byte-identical
    across new operations (fresh-install cutover; no drain procedure).
- `daemon/cmd/symmetryd/writer_occupancy_test.go` proves through the real daemon admission,
  execution, SQLite journal and contract-validating fake Control:
  - Interactive, GDD writer and switch-target entries mint a UUIDv7 `claim_id`, journal the exact
    scrubbed Admit body before Reserve/Admit, reserve the registered physical worktree locally
    before Admit, and send the same `claim_id` plus `local_worktree_id`. A busy local lock sends
    zero Control requests and creates no Control claim (G-ORD). A definitive admission refusal
    removes only that claim's orphan reservation and never clears another Run's lock.
  - Lost Admit ACK and daemon restart replay the exact journaled body/key; one Run, one journaled
    key and one occupancy survive, the exact retry obtains a fresh token, and the local reservation
    binds the same Run. Release keeps the stopped local lock/journal until the exact Stop ACK;
    an old ACK does not clear a successor; diff-projection failure does not suppress Stop.
  - Failures before any child starts use the separate `NoLaunchStop` body (not a `StopProof`),
    journaled/replayable with the owning instance token after restart; a started Run never sends
    or settles it. GDD/writer workdirs resolve from the registered `local_worktree_id` mapping,
    never `display_path` or the daemon's CWD. Retired release errors are classified, not ignored
    as any 409.
- Must-fail (run each mutation on the final tree, record exact failing test names and
  assertions in the PR):
  - P-D: restoring the retired `POST /instances/{id}/worktree-claims` acquisition or allowing a
    stopped/same-Run reacquire fails the route/reacquire proof in
    `writer_occupancy_0049b_test.exs` and `execution_protocol_conformance_test.exs`.
  - P-E: making admission mutable/`pending`-only (dropping the exact `claim_id` replay receipt or
    consuming the request on retry) fails the Admit replay/token-rotation assertions in
    `writer_occupancy_0049b_test.exs` and `writer_occupancy_test.go`.
  - P-H: restoring any-409 tolerance or the generic release conflict collapse fails the release
    classification/no-suppress assertions in `writer_occupancy_0049b_test.exs`,
    `stop_proof_0040_test.exs` and `writer_occupancy_test.go`.
  - G-ORD: moving Reserve after Admit or skipping the reservation fails the busy-local-lock
    zero-Control-call assertion in `writer_occupancy_test.go`.
  - P-F retained: discarding Control's immutable Publish receipt fails exact Publish replay in
    `execution_protocol_conformance_test.exs` and `workroom_turn_receipt_test.go` at the bump.
  - 0040 controls: ignoring the proof `claim_id` fails unknown-claim rejection; accepting a
    never-started fact as `WaitStopped` or switch seed fails switch I4; accepting `NoLaunchStop`
    for a started Run/wrong claim fails its refusal assertion; restoring a live-lease requirement
    for authenticated stop recovery fails the post-Expire/grace case; accepting missing/retired
    proof fields fails the shared validator tests.
- `bun run .harness/check.ts --group contracts --json`, `--group control --json`, and
  `--group daemon --json` exit `0` on the exact common head; zero P0–P2 independent review
  findings and no unresolved threads. Stop on an unapproved bump, unaccounted in-flight evidence,
  failed sizing premise, a decision outside D0–D9/e5080, or 24h active; report external wait
  separately; no live deployment is authorized by this file.
