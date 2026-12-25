# Goal 0047a — Explicit Worktree Bind and Fail-Closed Writer Admission

Status: ready
Cycle Budget: 8-16h (justified: Bind authority and all unbound writer entry points must be proven together without shipping a portal with no working writer path; max 24h full cycle)

**Prerequisite:** [0039](0039-immutable-run-stops.md) and [0034e](0034e-quint-snapshot-relay-handoff.md) accepted; may run alongside `0046` under D0.
**Core Design:** [D2/D7](../adr/0005-control-daemon-execution-lifecycle.md) and [Initial Bind](../design/collaboration-and-context.md#6-consented-human-relay--safe-same-worktree-agent-switching).

## Purpose and intended advance

Bring a Task from no host to a driver-chosen registered worktree through the portal. Until Bind
commits, refuse all interactive/GDD writer admission and `resume_gdd` with `binding_required`.
Existing unbound pause guards stay fail-closed; a terminal does not become stop evidence.

## Material scope and non-goals

Use current credential/driver CAS boundaries; Bind is initial-only, Snapshot Relay is the only
rebind. Supply the typed operation and error without a protocol version bump or removing existing
daemon fields. No occupancy ordering, relaunch, renewal or terminal redesign. Bind-only would leave
unbound writer paths open; a standalone refusal would leave the portal unable to start writers.
Deliver both in one independently usable slice.

## Done when

- In a portal integration journey, the current driver selects their enrolled instance and a
  registered worktree, binds a real Task and admits a writer there without SQL binding. A stale
  revision, non-driver, another user's instance, unregistered/mismatching checkout or second Bind
  cannot alter the binding. Exercise the existing Relay path from that bound Task, with former-host
  writer fencing. Run an applicable admitted writer case for each of `0034a`–`0034c`'s collaboration
  invariants (freshness/steer, I2, room sync/redaction); no synthetic multi-turn product claim.
- Must-fail (G-E2E, G-CWD, P-N, P-B): a fresh unbound task returns `binding_required` at interactive
  Admit, GDD writer Admit and `resume_gdd`; no Run, claim, local lock or writer process is created.
  Unbound GDD work is not offered as a runnable writer stage. Mutating any one guard re-exposes its
  probe. Flip/rename the `gdd_takeover_test.exs` pin of the 0039 defect to assert prevention on new
  tasks; keep separate coverage that existing unbound pauses do not accept a terminal as Stop.
- `bun run .harness/check.ts --group control --json`, `--group contracts --json`,
  `--group frontend --json`, `--group storybook --json`, and `--group daemon --json` are green on the final head. Record
  actual browser interaction and the production admission/refusal path. If `0046` is present,
  bind the new transition rows to its conformance seam; otherwise `0046` inventories the landed
  route, and the two transitions are checked together before `0048a` starts.
- Stop on a missing owner input, a required breaking wire change, an invalid premise, or 24h active.
  Report external wait separately; no unbound-writer fallback.
