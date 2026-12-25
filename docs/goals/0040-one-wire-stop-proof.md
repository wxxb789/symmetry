# Goal 0040 (M5) — One StopProof on the Wire

Status: provisional — revalidate before activation
Cycle Budget: 16-24h (shared with 0049b's single wire cutover; max 24h full cycle)

**Prerequisite:** [0049b](0049b-writer-occupancy-and-admission.md)'s prerequisites and authorization
for that same bump. This contract ships in the 0049b PR, not as a second bump.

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
  `generation`, or `runtime_epoch` in a proof. No synthetic session/launch/receipt defaults on the wire.
- Must-fail (P-A/P-D identity class): a shape-valid proof naming an unknown `claim_id` is rejected
  without changing occupancy, the stop fact, or switch state; the otherwise identical proof with
  the correct claim settles. Missing a required field or adding a retired one fails the shared
  Elixir, Go, and Bun/TypeScript validators. Judge structured verdicts and durable state.
- Must-fail (P-A/P-D fence/replay class): presenting never-started evidence as `WaitStopped` cannot
  seed a switch. `NoLaunchStop` for a started Run or the wrong claim is refused without mutation.
  On daemon restart, a journaled `NoLaunchStop` for the verified never-started Run settles once
  with the current owning instance credential, without the in-memory run token. Withhold delivery
  in a second case until `Expire` ends the Run beyond lease plus grace: the stop still settles
  once without reopening the Run. In both cases exact replay returns the same acknowledgement,
  cannot clear a successor, and cannot enable a switch. Restoring a live-lease requirement for
  authenticated stop recovery must fail the expiry case.
- `bun run .harness/check.ts --group contracts --json`, `--group control`, and `--group daemon`
  exit `0` on the common cutover head. Stop on an unapproved bump, missing authority, an invalid
  premise, or 24 hours active in the parent slice; report external wait separately.
