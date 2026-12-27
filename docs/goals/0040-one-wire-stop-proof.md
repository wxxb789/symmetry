# Goal 0040 (M5) — One StopProof on the Wire

Status: provisional — refined 2026-12-27; ships in the 0049b PR on the same `2.2.0` wire bump
Cycle Budget: shared 24h maximum full cycle with 0049b (one wire boundary, one PR)

**Prerequisite:** [0049b](0049b-writer-occupancy-and-admission.md)'s prerequisites and authorization
for that same bump. This contract ships in the 0049b PR, not as a second bump.

**Refinement (2026-12-27):** This acceptance shares the single `2.1.0` → `2.2.0` wire bump with
0049b and lands in the same PR as one combined cut; no separate activation or bump is required.
All proof consumers (`WorktreeRelease`, `SwitchReceipt`, `SwitchCompletion`,
`RoomEventSwitchReceiptPayload`) reference the one four-field `StopProof`; `NoLaunchStop` is a
separate transition/model and never references `StopProof`. The refinement needs no decision
outside D0–D9 or owner decision e5080.

**Owner authorization (2026-12-27, Orca item 194, event e5132):** the wire version bump is
authorized to merge to `main`. Code only: no deployment, tag or release. There is no running
older deployment to migrate, so this is a fresh-install cutover: no drain or migration procedure
is required beyond `protocol_version_mismatch` rejection and the retained-evidence tests.

## Purpose and bounds

Keep one required `StopProof` for actual `WaitStopped` in direct release, switch stop, switch
completion, and any room-event proof reference. The wire proof identifies a Run and its daemon-minted
claim; it is neither a run outcome nor the historical replay evidence set owned by
[0044](0044-reconcile-historical-run-stops.md).

[Owner decision e5080, 2026-12-25](../adr/0005-control-daemon-execution-lifecycle.md): the proof
means actual OS stop (`wait_stopped: true` and an OS mechanism). Verified `NoLaunchStop` is a
separate fenced, replayable transition for an admitted attempt that never started. It cannot satisfy
switch I4 and carries no OS `StopProof`.

## Done when

- `git grep -nE '^[[:space:]]*model [[:alnum:]_]*StopProof' -- contracts/spec` returns one
  declaration, referenced by all proof consumers. It has exactly four required fields: `run_id`,
  `claim_id`, `os_mechanism`, and `wait_stopped`. No `launch_id`, `receipt_id`, `owner_session_id`,
  `generation`, or `runtime_epoch` in a proof or other mutating wire echo. No synthetic
  session/launch/receipt defaults on the wire. `contracts/scripts/protocol.test.ts` enforces the
  single model/shape, retired-field absence on proof and mutating schemas, and exact fixture parity.
- Must-fail (P-A/P-D identity class): a shape-valid proof naming an unknown `claim_id` is rejected
  without changing occupancy, the stop fact, or switch state; the otherwise identical proof with
  the correct claim settles. Missing a required field or adding a retired one fails the shared
  Elixir, Go, and Bun/TypeScript validators. `control/test/stop_proof_0040_test.exs` and
  `contracts/scripts/protocol.test.ts` judge structured verdicts and durable state.
- Must-fail (P-A/P-D fence/replay class): presenting never-started evidence as `WaitStopped` cannot
  seed a switch. `NoLaunchStop` for a started Run or the wrong claim is refused without mutation.
  On daemon restart, a journaled `NoLaunchStop` for the verified never-started Run settles once
  with the current owning instance credential, without the in-memory run token
  (`daemon/cmd/symmetryd/stop_proof_0040_test.go`). Withhold delivery in a second case until
  `Expire` ends the Run beyond lease plus grace: the stop still settles once without reopening the
  Run (`control/test/stop_proof_0040_test.exs`). In both cases exact replay returns the same
  acknowledgement, cannot clear a successor, and cannot enable a switch. Restoring a live-lease
  requirement for authenticated stop recovery must fail the expiry case. NoLaunchStop records its
  separate immutable fact (no `run_stops`/`WaitStopped` row), clears only matching occupancy, and
  never satisfies switch I4; Forfeit never satisfies `WaitStopped` and Expiry retains occupancy.
- `bun run .harness/check.ts --group contracts --json`, `--group control`, and `--group daemon`
  exit `0` on the common cutover head; zero P0–P2 independent review findings and no unresolved
  threads. Stop on an unapproved bump, missing authority, an invalid premise, a decision outside
  D0–D9/e5080, or 24 hours active in the parent slice; report external wait separately; no live
  deployment is authorized by this file.
