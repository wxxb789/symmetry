# Goal 0047b — Explicit Driver-Consented Worktree Bind

Status: provisional — revalidate before activation
Cycle Budget: 8-12h (justified: portal consent, binding CAS and admission-to-Relay proof use the same host authority boundary; max 24h full cycle)

**Prerequisite:** [0047a](0047a-reject-unbound-writers.md) and [0034e](0034e-quint-snapshot-relay-handoff.md) accepted; may run alongside `0046` under D0.
**Core Design:** [D2/D7](../adr/0005-control-daemon-execution-lifecycle.md) and [Initial Bind](../design/collaboration-and-context.md#6-consented-human-relay--safe-same-worktree-agent-switching).

## Purpose and intended advance

Bring a Task from no host to a driver-chosen registered worktree through the portal. Keep D7's
unbound refusals until Bind commits. Existing unbound pause guards stay fail-closed; a terminal
does not become stop evidence.

## Material scope and non-goals

Use current credential/driver CAS boundaries; Bind is initial-only, Snapshot Relay is the only
rebind. Supply the typed operation without a protocol version bump or removing existing daemon
fields. No occupancy ordering, relaunch, renewal or terminal redesign. The standalone D7 guard
already removes the unsafe unbound paths; this slice proves an authorized product writer path.

## Done when

- In a portal integration journey, the current driver selects their enrolled instance and a
  registered worktree, binds a real Task and admits a writer there without SQL binding. A stale
  revision, non-driver, another user's instance, unregistered/mismatching checkout or second Bind
  cannot alter the binding. Exercise the existing Relay path from that bound Task, with former-host
  writer fencing. Run an applicable admitted writer case for each of `0034a`–`0034c`'s collaboration
  invariants (freshness/steer, I2, room sync/redaction); no synthetic multi-turn product claim.
- Must-fail (P-N, G-CWD, G-E2E): bypass driver consent or bind the first polling instance and
  the authorization and unchanged-binding assertions fail. Removing the product Bind leaves
  the positive admission case at `binding_required`; bypassing admission with a SQL fixture is
  not a pass. Re-run the 0047a unbound guard probes unchanged.
- `bun run .harness/check.ts --group control --json`, `--group contracts --json`,
  `--group frontend --json`, `--group storybook --json`, and `--group daemon --json` are green on the final head. Record
  actual browser interaction and the production admission/refusal path. If `0046` is present,
  bind the new transition rows to its conformance seam; otherwise `0046` inventories the landed
  route, and the two transitions are checked together before `0048a` starts.
- Stop on a missing owner input, a required breaking wire change, an invalid premise, or 24h active.
  Report external wait separately; no unbound-writer fallback.
