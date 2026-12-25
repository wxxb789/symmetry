# Goal 0048a — Settle Interactive and Switch-Source Runs

Status: provisional — revalidate before activation
Cycle Budget: 8-12h (justified: Run/Request settlement and switch stop transaction must agree across daemon recovery and Control; max 24h full cycle)

**Prerequisite:** [0046](0046-written-protocol-and-conformance.md) and [0047c](0047c-one-launch-per-run.md) accepted, with the merged Bind conformance case.
**Core Design:** [D3/D9](../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Run, Request and switch transitions.

## Purpose and scope

One interactive Run per turn. Report durable End after reply settlement (published, held, or
silent); settle failures and admitted-but-never-started attempts. An authenticated switch-source
Stop settles that Run in the same transaction. Pause/switch/abort cannot move `stopping` back to
`running`. Preserve exact terminal replay, grace and instance-token recovery on the existing wire.
Request end states are `done` and `held_for_human`; preserve an already superseded request and
expire pending approvals. Type Run and Request states with `Ecto.Enum` plus PostgreSQL CHECKs;
do not automatically requeue. Expiry and lost-instance settlement follow in `0048b/c`; neither
worktree reservation nor StopProof changes here. Independent completion is observable through
normal product turns, before needing timed or administrative settlement.

## Done when

- Product interactive outcomes end their admitted Runs and Requests exactly once; dropped End ACK
  and daemon restart return the exact stored result without a second reply or Run. Switch stop
  commits the source End before completion can admit the target. With no remaining occupancy or
  unresolved intents, Resume GDD and the cutover inventory no longer see successfully ended Runs.
- Must-fail (P-C, P-K, P-M): omit interactive End, omit switch-stop End, or re-enable Start/publish
  moving an ending Run back to running. The matching tests fail on Run/Request, switch, resume or
  drain state, not a fabricated terminal or SQL setup failure. An End without Stop still does not
  free occupancy, and failed runs do not supply a new runnable generation.
- `bun run .harness/check.ts --group control --json` and `--group daemon --json` exit `0` on the
  exact head. Stop if an existing wire fence cannot retain the grace/replay guarantee, a premise or
  authority fails, or 24h active is reached; report external wait separately.
