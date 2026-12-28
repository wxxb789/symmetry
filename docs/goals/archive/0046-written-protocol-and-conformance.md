# Goal 0046 — Written Control–Daemon Protocol and Conformance

Status: completed in [#481](https://github.com/wxxb789/symmetry/pull/481)
Cycle Budget: 8-12h (justified: transition inventory, metadata, and bidirectional checks must land together; max 24h full cycle)

**Prerequisite:** [0039](0039-immutable-run-stops.md) and [0041](0041-structural-drain-and-outbox-sequence.md) accepted; no dependency on `0047`.
**Core Design:** [D0/D5](../../adr/0005-control-daemon-execution-lifecycle.md) and [protocol analysis §6](../../evidence/symmetry-protocol-analysis-2026-12-25.md#6-protocol-spec-where-it-lives-and-what-it-contains).

## Purpose and intended advance

Put protocol semantics in `contracts/protocol.md` beside the TypeSpec wire shapes. Separate what
is shipped, including defects, from the approved target and the Goal that activates each change.
The distinction must remain valid whichever of `0046` and `0047` lands first.

## Material scope and non-goals

Document authority, identity minter/format/library/scope/uniqueness/reuse and wire carriers;
transition tables and diagrams for Run, request, stop, occupancy, switch, relay and intent;
`live`, `occupied`, `pause_satisfied`, `resume_allowed` and `drained` with their owning query and
SQL view (planned where not yet shipped); delivery key/receipt/journal/ordering and error action
by operation; product entry points and transition sequences including restart and loss; invariants
I1–I4 and target E1 (every Run ends) / E2 (eventual free under stated fairness); conformance; and
a PR/Goal changelog. Mark SQL-only and retired/operator-only paths as such. Link the spec from
`contracts/README.md`, `docs/design/README.md`, and the goals index. Future cross-boundary goals cite
the spec sections they affect; semantic changes get independent review like wire changes.

No runtime or version change. A prose-only slice cannot detect drift; modeling or changing runtime
before the table exists conflates current defects with the target. Land the spec and the coverage
check together; do not require that this slice deliver Bind or any other planned operation.

## Done when

- Every shipped daemon operation has TypeSpec `x-transition` and `x-idempotency-key` covering an
  actual table row and its durable key or an explicit read-only/no-durable-key classification.
  Every shipped wire row resolves to a public operation. Control-only actions and planned rows are
  marked separately; a dormant helper is not a shipped route. `--group contracts` checks both
  directions against generated metadata, not an independent hand-maintained endpoint count.
- One PostgreSQL 18 ExUnit conformance suite walks the shipped execution transition rows through
  public seams and checks outcomes and durable state. Shipped writer paths must enter via the actual
  binding/admission path when available, never SQL-created bindings; until Bind ships, witness the
  real unbound outcome and mark bound-only behavior not product-reachable. `0047b` carries the
  product-bound case and must adopt this seam when both land. Planned transitions stay explicitly unverified.
- Must-fail: remove a route annotation or add a shipped wire row without a route (the dormant
  `record_progress` identified in analysis S1-2/F9) and the contracts check rejects the mismatch. Claim durable
  Admit replay (P-E) or Start-after-Publish protection (P-J) as shipped before their fixes and the
  applicable conformance/coverage assertion fails; unreachable SQL fixtures cannot certify either.
- `bun run .harness/check.ts --group contracts --json` and `--group control --json` exit `0` on the
  final head; record the failing controls separately with assertion names and structured outcomes.
  Stop if a current/target classification cannot be established, owner input is missing, or active
  work reaches 24h; report external wait separately. This documentation and conformance slice merges alone.
