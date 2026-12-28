# Goal 0045 — Default-Deny Control Drain with Operator Recovery

Status: **withdrawn 2026-12-28 (not achieved)**, owner decision e5169, Orca item 197.

[0043](../0043-retire-cutover-bridge.md) ([#497](https://github.com/wxxb789/symmetry/pull/497))
retired the one-time legacy-fleet bridge for the fresh-install product. There is no Control drain
to enter or exit, no active drain epoch, and no global drain mutation boundary to apply an allow
list to. Do not reinstate the bridge or approve an allow list for a mechanism that does not exist.

Keep the [0049c](../0049c-derived-pause-and-drain.md) residual views and existing settlement and
recovery paths. `protocol_drain_residuals` is a read-only diagnostic; `control_drained` reports a
snapshot of Control-side residuals, not a write barrier or proof that the daemon fleet has stopped.

**Decision evidence:** The inventory for Orca item 197 (`symmetry-0045-drain-inventory-task_953817197a03.md`)
is an external record. The repository evidence is the inspected source at
`1cdc53a55d48f6dbfabdb494d4c8dedcf9cc73b0`:
the [0043 retirement diff](https://github.com/wxxb789/symmetry/pull/497/files) removes the drain
routes and domain guards, the [drop migration](https://github.com/wxxb789/symmetry/blob/1cdc53a55d48f6dbfabdb494d4c8dedcf9cc73b0/control/priv/repo/migrations/20261231000000_drop_cutover_drain_state.exs#L11-L15)
removes `cutover_drain_state`, and the [retained reader](https://github.com/wxxb789/symmetry/blob/1cdc53a55d48f6dbfabdb494d4c8dedcf9cc73b0/control/lib/symmetry_control/predicates.ex#L201-L225)
only queries the derived view. This is source evidence, not a new runtime acceptance result.

**The proposal below is historical and is not authorized for delivery.**

Cycle Budget: 8-16h (justified: the mutation boundary and authenticated recovery must land together; max 24h full cycle)

**Prerequisite:** [0041](../0041-structural-drain-and-outbox-sequence.md) and the complete run-end goal
[0048c](../0048c-forfeit-lost-instance.md) accepted (P-C/P-K: zombie runs otherwise strand drain); agree on which
generated operations really mutate durable state and on the minimum drain exceptions before activation.
**Core Design:** [Zero-Secret Authentication](../../design/architecture-and-auth.md#3-zero-secret-microsoft-entra-id-authentication--credential-classes).
**Refinement note (2026-12-28):** Goal `0043` retired the `0035a`/`0035b` cutover bridge drain
endpoints and guards on the fresh-install tree. This provisional goal must define the default-deny
boundary, epoch/exit operation, and authenticated recovery it needs before activation.

## Purpose and intended advance

An active Control drain blocks new work by default at a shared mutation boundary without stranding
the drain if the operator loses their authenticated session. Retain authenticated in-flight release,
stop-proof and settlement, and the existing zero-secret login with an epoch-checked exit path this
goal defines.

## Material scope and non-goals

- Cover the current generated mutating operation inventory, including shape-valid requests that
  would change durable state absent drain. Keep explicit exceptions for authorized in-flight
  settlement and drain recovery. Revalidate the complete exception list against shipped callers
  before activation; in particular, `Auth_loginStart`, `Auth_loginSession`, and
  the drain exit operation must remain usable under drain with their existing authorization.
- Do not change the Entra credential, CSRF, or settlement fences, wire contract, or
  daemon outbox. A recovery-only goal would leave new mutations admitted; a blanket policy without
  recovery can strand the drain. Deliver the shared boundary and recovery proof together.

## Done when

- With drain active, a Control integration test enumerates the generated mutating operations.
  Each operation has either a non-vacuous request that would otherwise commit and now returns wire
  drain-active error without changing durable state, or a named exception with a test proving
  its allowed action and preserved authorization. A newly generated mutating route with no explicit
  exception cannot commit. The shared boundary replaces route-local selective checks.
- A Control integration test enters drain, expires the initiating session, performs
  `Auth_loginStart` and `Auth_loginSession` through the normal login boundary, and then invokes
  the drain exit operation with the new privileged session, CSRF, and active `drain_id`. The
  original session, missing CSRF, and a different drain epoch cannot exit. Ordinary work can commit
  after the authenticated exit. Use the test Entra boundary; this is not a live-tenant claim.
- Judging artifact: `bun run .harness/check.ts --group control --json` exits `0` on the final
  revision with both tests, and isolated negative controls fail their named test assertions. Removing
  either login exemption must break session recovery; bypassing the drain for a new mutation must
  fail the no-durable-change assertion.
- Stop and report if the generated inventory does not distinguish mutation, recovery, and read-only
  behavior well enough to establish non-vacuous coverage, or an authorization exception needs an
  owner decision. Do not activate without those facts. Stop and replan at 24 hours active; report
  external wait separately.
