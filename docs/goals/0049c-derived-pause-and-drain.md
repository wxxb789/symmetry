# Goal 0049c — Derive Pause, Occupancy and Drain from Durable Facts

Status: provisional — revalidate before activation
Cycle Budget: 8-16h (justified: cutover accounting and predicate replacement must be proved before deleting stored pause targets; review tail includes restart and history; max 24h full cycle)

**Prerequisite:** [0049b + 0040](0049b-writer-occupancy-and-admission.md) and [0044](0044-reconcile-historical-run-stops.md) accepted.
**Core Design:** [D4/D8](../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Derived Predicates and Reconciliation.

## Purpose and scope

Read `live`, `occupied`, `pause_satisfied`, `resume_allowed` and `drained` from their shared
definitions in Control and SQL views. Derive pause from unstopped writer Runs admitted after the
stage-2 cutover; remove both `pausing_until_stop_of_*` fields and their target selection. Account
for pre-cutover writers without any retained evidence with `legacy_retired`, never as physical
proof or replay evidence. Require reconciled/drained history before using retirement; a real
in-flight writer is not disposable history. Preserve D8's complete evidence set and I4.

Compare heartbeat ownership reports to authoritative occupancy and request journal replay on
divergence. Heartbeat is never a stop fact. A daemon restart can submit Stop only when an OS
proof establishes that its tree is gone; abrupt POSIX death alone is not a proof. Preserve
journal attestation and open switch/relay/intent checks in drain. This cuts the Control projections
and recovery together once the underlying wire and stop facts are stable; no new bump or formal model.

## Done when

- Pause before or after a real Stop reaches the same result. With two admitted writers of one
  Task over time, the older fact never satisfies an unstopped successor. Resume additionally
  requires no live writer and no unresolved effect intent. Terminal/Expire without Stop does not
  clear the barrier or drain occupancy; an authorized Forfeit does not serve as switch seed proof.
- PostgreSQL 18 upgrade accounts for evidenced and no-evidence history without a false pause
  wedge or forged proof. The Run inventory, UI pause/resume authority and runbook queries agree
  on fixtures with pre-cutover history, post-cutover work and outstanding local ACKs. Exact historical
  replays still preserve successor ownership; removed marker columns no longer drive a decision.
- Must-fail (P-B, P-C, P-K, G-B1/G-ORD): derive from an arbitrary stored run target, count a terminal
  or divergent heartbeat as Stop, omit historical retirement, or ignore a pending local ACK. The
  relevant resume/drain assertion fails. Fault a real ACK/restart path and show heartbeat requests
  reconciliation and journal replay rather than clearing occupancy from the report.
- `bun run .harness/check.ts --group control --json` and `--group daemon --json` exit `0` on exact
  head. Stop if cutover evidence cannot distinguish history from live work, an owner input is
  missing, or active work reaches 24h; report external wait separately.
