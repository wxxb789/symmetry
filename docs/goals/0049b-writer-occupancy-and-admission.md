# Goal 0049b — Unify Writer Occupancy and Admit at One Wire Cutover

Status: provisional — revalidate before activation
Cycle Budget: 16-24h (justified: reservation, admission key, fence, StopProof and old-daemon refusal share one wire boundary; review tail includes PG/SQLite upgrade, retries and generated consumers; max 24h full cycle)

**Prerequisite:** [0049a](0049a-replay-turn-start-and-publish.md) and [0044](0044-reconcile-historical-run-stops.md) accepted; the exact cutover and fleet drain are authorized. [0040](0040-one-wire-stop-proof.md) is acceptance on this same head, not a later bump.
**Core Design:** [D1 stage 2/D6](../adr/0005-control-daemon-execution-lifecycle.md), [writer admission and release](../design/collaboration-and-context.md#32-physical-worktree-identity--mutual-exclusion-instance_id-worktree_id), and `contracts/protocol.md` Identity, Run, Stop and Delivery tables.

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

- No writer can Admit before its local reservation; orphan reservations recover on definitive
  admission refusal without clearing another Run's lock. Lost Admit ACK/restart preserves one Run,
  one journaled key and one occupancy; exact eligible retry returns a usable fresh token and
  invalidates the old one. A different payload or instance with the same key fails without mutation.
  Replay after Start cannot mint a second incarnation or rotate a running process's token.
- Only an immutable same-Run stop fact, including authorized Forfeit, clears that checkout. Lost, reordered or wrong ACKs do not
  clear another reservation; an exact old ACK/replay does not touch a successor. Stop still reaches
  Control when optional diff evidence fails; unbound or mismatched binding and no occupancy to
  release have distinct classified outcomes, not a generic ignored conflict.
- Must-fail (P-D, P-E, P-H, G-ORD and retained P-F): restoring the source reacquire, mutable
  `pending`-only admission, any-409 tolerance, or Admit-before-Reserve fails its scoped probe.
  A busy local lock sends no Admit and creates no Control claim. Re-run the 0049a publish replay
  control at the bump. Exercise 0040's unknown-claim, never-started and validator controls.
- `bun run .harness/check.ts --group contracts --json`, `--group control --json`, and
  `--group daemon --json` exit `0` on the exact common head. On a drained upgrade test, older
  versions receive `protocol_version_mismatch` and current versions progress; verify retained
  evidence and terminal fences. Stop on an unapproved bump, unaccounted in-flight evidence, failed
  sizing premise, or 24h active; reslice before activation if this cut exceeds one day. Report
  external wait separately; no live deployment is authorized by this file.
