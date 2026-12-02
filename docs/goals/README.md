# Next goals for local Codex

Goal [0010](archive/0010-refactor-program.md) was the whole-repository refactor program, recorded mid-program on
2026-11-21 under the owner's same-day mandate: a thorough refactor and quality uplift in which
protocol/schema changes without backward compatibility, framework swaps and new packages are
allowed when they measurably improve robustness, performance or engineering quality, or greatly
reduce LOC, while PostgreSQL/Elixir/Go/frontend state ownership, fences, idempotency, transaction
boundaries, credential locality, provider-owned fields and the acceptance conditions are never
traded; the only non-additive v1 change is the goal's named slice (W6-09), which carries its
`docs/design/protocol.md` and `docs/design/frontend.md` amendments in the same PR. It ran as one
GDD slice per PR across waves W1-W5 and a tail W6, planned by the
[program plan](../plans/2026-11-21-refactor-program-plan.md) (the synthesis snapshot at `a3039f0`)
and by per-slice contracts kept outside the repository; its [goal file](archive/0010-refactor-program.md)
records the owner decisions, the per-wave status and the blocked/parked/dropped items. Unlike
earlier goals whose contract bytes are frozen, goal 0010 was owner-authorized amendable under a
three-tier policy while the program ran: status refreshes are conductor-only and logged; scope, slice, Done-when and
decision changes take effect only with an independent review recorded in its append-only
Amendment log; and it archives only when its Done-when closes and the owner's verdict is
recorded — no model declares completion. It archived on 2026-12-02 with that verdict recorded and
its closure evidence record on `main`; the closing note below reserves 0011.

Goal [0007i](archive/0007i-portal-cutover.md) completed the single real-time Portal
cutover run on 2026-11-17 and stays in place (the 0007 lettered goals are not
archived; only their receipts are). The
[series release receipt](../evidence/goal-0007i-portal-cutover-series-receipt-2026-11-17.md)
binds one Subject — base revision `ca29a8e` plus this branch's delivery commit — and
maps every clause of the full-series acceptance contract, preserved verbatim, to
evidence valid for that revision, with the rendered capture set, the removed
presentation list, the migrated acceptance suites and the explicit unresolved
findings. It is **produced and awaiting the owner's verdict**: the owner's review
of the integrated deployed experience is not a condition this run can satisfy,
and no `achieve` was issued. The owner's recorded authorization removed the
classic routes, `portal.js`/CSS and the EEx workspace renderer in this same PR
after parity for every surface whose migrated suite executed, while keeping the
ordering limit (parity before removal), the audit
fence, the protocol/wire contracts, the fixtures-only provider boundary (0007d/0007e),
credential locality, every fail-closed gate and the one-time `/portal#...` hash
repair. The cutover was rebased onto `ca29a8e`, which carries goal 0007g's scoped
engineering conversation: `main`'s `/portal/chat` surface, its `chat-read`
contract family and its daemon envelope registration are the ones this revision
ships, so the conversation surface the cutover had added itself (and the
`chat-conversation` contract family it shipped with) was superseded and removed
rather than kept as a second implementation, exactly as one owner per category of
state requires. 0007g's own native-admission clause is satisfied by 0007g's
delivery, not by the cutover.
The compose surface is the named exception: its migrated suites never executed
on this host, so its removal is carried by inspection only and the receipt
records the parity limit as unmet rather than passed.
Provider behaviour is real Portal API/database behaviour with controlled provider
fixtures; no provider host was contacted. Unexecuted or host-limited checks stay
explicit in the receipt instead of being reported as passes.

Goal [0009](archive/0009-achieve-contract-amendments.md) produced its A/B/C
amendment evidence and is archived with its contract text unchanged. The
[implementation receipt](../evidence/goal-0009-achieve-contract-amendments-2026-11-15.md)
pairs every standalone Done-when clause with the amended documents/schema,
real local operator achieve/readiness/replay/event, preserved refusals,
single-required binding and approval identity, final 1,091-blob single-stream
measurements, and independent amendment review. Its result is **produced and
awaiting the owner's verdict**, not a model-signed owner acceptance. Windows
aggregate test timeouts, missing Portal assets/fresh frontend dependencies and
unexecuted qualification/browser/hosted-CI checks remain explicit; this closure
does not convert them into passes or certify a release.

Goal [0008a](archive/0008a-auditable-acceptance-workflow.md) completed its executable
acceptance-workflow increment and is archived with its contract bytes unchanged.
The [evidence record](../evidence/goal-0008a-auditable-acceptance-workflow-2026-11-15.md)
binds one real lightweight-worker Go task, passing frozen checks and independent
source review to exact Subject `b14e8469…`, and records a real native-Windows/Linux
qualification boundary as a preserved, nonaccepted escalation. Eight disposable
copies of the accepted run produced nine observed CLI refusals for stale, missing,
weakened, incomplete and fabricated inputs. The runner, task instructions, scoped
skill and sanitized receipts live under
[`docs/evaluations/model-routing/`](../evaluations/model-routing/README.md).
Billing and price versions remain unknown, with actual model identities, usage
and explicit partial-coordinator accounting retained; no routing policy,
model-family independence, native capability or owner `achieve` is promoted.

Goal [0008d](archive/0008d-typescript-model-routing.md) closed the series with
the TypeScript carrier and the single 0008 release receipt, and is archived with
its contract bytes unchanged. The evaluation runner grew the two vitest gate
fields and the parsed structured-report cross-check in place, with regression
tests for the report, its fail-closed paths and the manifest's tool-cache
boundary; no second measurement mechanism was added. Two frozen TypeScript
classes (`ts-runtime-capability-rows` and `ts-command-receipt-truth`) each ran
once per arm against identical frozen task and packet bytes, eleven gates per
arm including the parsed vitest report and the browser suite at both widths, and
all four arms were accepted with an independent review bound to their attempt
and evidence digest. Both classes are recorded **strong-only**: the
capability-rows mixed arm is worse in every token row, in accounted wall time
and in review effort, and the command-receipt-truth mixed arm, although better
on output, cached tokens, wall time and review effort at a 4.4x lower estimate,
is worse in input tokens - so the fixed not-worse precondition fails and the
asymmetry is published rather than smoothed. The candidate policy record and its
human rendering, the four receipts, the four review records, the closure record
and the [series release receipt](../evidence/goal-0008d-series-release-receipt-2026-11-17.md)
live under
[`docs/evaluations/model-routing/`](../evaluations/model-routing/README.md) and
[`docs/evidence/goal-0008d-typescript-model-routing-2026-11-17.md`](../evidence/goal-0008d-typescript-model-routing-2026-11-17.md);
the series receipt maps all fifteen 0008a clauses to the record that carries each
one with the revision that row came from, and keeps unmet
`go-native-ownership-settlement`'s missing accepted arm, incomplete billing in
every usage-era receipt, the 0008c records' raw host paths and the browser-level
coverage boundary of the new rows. Billing and price versions remain unknown,
each class is one sample per arm, and the series result stays **produced and
awaiting the owner's verdict**: no model signs for the owner, and no routing
policy is promoted here.

A pre-publication audit then reviewed the published records rather than the tree alone and its
findings were dispositioned at the cause before this increment was offered for the owner's verdict:
the release receipt's source-subject row was recomputed from the delivered tree (it had paired the
delivered runner with a subject computed before that runner's last edit), the refusal-coverage
statement was replaced by a derived classification pinned by a new suite case, the policy's
attempt-accounting finding was corrected to the stored gate evidence, and the audit's remaining
findings - including two it confirmed and could not fix - are listed with their disposition in the
closure record's *Series-closing repair* section and in the release receipt's unresolved items.

Goal [0008b](archive/0008b-go-model-routing.md) produced its per-class routing
evidence and is archived with its contract bytes unchanged. Two frozen Go classes
(`go-bounded-regression` and `go-native-ownership-settlement`) each ran once per
workflow arm on the Windows surface: identical frozen tasks, allowed and protected
paths, gate argv, budgets and packet text, with the strong route reviewing in a
separate invocation. Both `go-bounded-regression` arms were accepted; both
`go-native-ownership-settlement` arms ended a single bounded repair round on one
open medium finding in the same non-durable supervisor `Close` branch, so that
class stays unresolved instead of recommended. The candidate policy record
(`promote-lightweight` for the bounded-regression class, `insufficient evidence`
for the ownership class), the four receipts with their review records, the refusal
controls and the closure record live under
[`docs/evaluations/model-routing/`](../evaluations/model-routing/README.md) and
[`docs/evidence/goal-0008b-go-model-routing-2026-11-17.md`](../evidence/goal-0008b-go-model-routing-2026-11-17.md).
Billing and price versions remain unknown, single-sample comparisons are reported
as such, and the result is **produced and awaiting the owner's verdict**: no model
signs for the owner, and no routing policy is promoted here.

**0008 prerequisite text — recording note (2026-11-19).** The archived 0008d goal
document's prerequisite sentence names "the accepted 0008b and 0008c results"
(`archive/0008d-typescript-model-routing.md:13`). Archived goal documents keep
their bytes unchanged, so the sentence stays as written; the owner's verdicts,
recorded in the goal rows below as they arrive, govern: 0008b is **accepted by
the owner** (wxxb789, 2026-11-18), while 0008c's result is produced and awaiting
the owner's verdict.

Goal [0006-final](archive/0006-final.md) completed its documentation-only review
recording on 2026-11-15 and is archived with its text unchanged and its five
relative link targets rebased for the archive directory; **full-series acceptance
remains incomplete**. The
[final series-review receipt](../evidence/goal-0006-final-series-review-2026-11-15.md)
maps every contract cluster to its evidence and validity for release commit
`8ded77150ec0ae49d52355670fdad78a348bf1d5`, Git tree
`3a1dec551b0e2c630f6720d8a542343648270793`, protocol `tree_digest`
`sha256:fafc72dc79a081c0e23bf08d812462f33b6c36cc247d580eab643ee5f215de9c`.
The recorded local operator acceptance/`achieve` and hosted qualification attempts
in 0006i's later addenda supersede the pending wording in its older closure below;
this review issues no new `achieve`. Hosted native-v2 acceptance remains
environment-limited, billable provider accounting unverified, OMP unpromoted
(its original zero-spend explanation conflicts with later recorded authorized
native runs), and 0006k has no closure paragraph or archived goal file despite
PR #22, its review/fix round and CI evidence. Native support and recovery remain
bounded as the receipt specifies. Archival closes the review record, not the
missing requirements or the contract's lettered-goal prerequisites.

**Annotation (recorded 2026-11-20):** the sentence above that 0006k "has no closure paragraph
or archived goal file" is superseded for its administrative part: 0006k was administratively
archived 2026-11-17 (#55 `e72290a`) and `docs/goals/archive/0006k-omo-native-capability.md`
exists; the recording-closure note below carries its closure paragraph. The sentence above is
kept as recorded.

Goal [0006i](archive/0006i-exact-subject-release-acceptance.md) completed its
recording closure on 2026-11-15 and is archived. The Goal-0006 release candidate
is frozen as one exact Subject: commit `8ded771`, tree digest
`3a1dec551b0e2c630f6720d8a542343648270793`, proven byte-identical to the
reviewed, CI-green head `109f6037` (PR #22 squash merge) with both `^{tree}`
digests, a clean checkout and an index tree equal to the HEAD tree. CI run
`43633014138` (PR head) and run `43633946120` (the Subject itself) are both
green across 11 jobs with `linux-native-v2-acceptance` skipped as
dispatch-only, and the Codex review on the identical tree completed with no
findings; the receipt cites them instead of re-running. No release/version
marker exists by repository convention (no tags, releases or changelog), so
none was invented. The final matrix and Subject record live in
[`docs/evidence/goal-0006i-exact-subject-release-acceptance-2026-11-15.md`](../evidence/goal-0006i-exact-subject-release-acceptance-2026-11-15.md).
Pending predicates that this closure does not claim: the operator must dispatch
workflow "Linux native v2 acceptance"
(`.github/workflows/linux-native-v2-acceptance.yml`) on `main` at `8ded771` to
run the environment-gated `linux-native-v2-acceptance` job on the unchanged
Subject tree, and operator acceptance with the authorized `achieve` (bound to the
same subject hash, integration outcome and evidence IDs) remains unissued. A model
recorded the receipt; it did not grant authority or declare the goal achieved.

**Annotation (recorded 2026-11-20):** "no tags" above held at recording time; since 2026-11-17
two annotated tooling tags exist, `0008b-produced-tooling` and `0008c-produced-tooling`, which
preserve the produced-tooling revisions the 0008b/0008c receipts bind through
`evidence.tooling_sources`. They are not release or version markers, so "no release/version
marker exists by repository convention" above still holds; the sentence above is kept as
recorded.

Goal [0006h](archive/0006h-credentialed-provider-accounting.md) completed its
owner-scoped 2026-11-14 closure and is archived. Approved provider effects are
bound to the exact Subject, resource identity and payload before dispatch: a
confirmed effect is never resent, a terminal action replays from its cached
result, a payload that conflicts with a bound action is refused, and an unknown
outcome is resolved by readback instead of by re-dispatch, with a migration
adding the binding and database immutability constraints. A credentialed witness
drove the real Control broker, Auth and HTTP path against the approved
non-production fixture repository and produced a 201 create, a 422 definitive
failure, an unknown outcome resolved by readback after a real broker deadline
with exactly one mutation, whole-process restart recovery (three GETs and no
writes) and terminal replay that re-sends nothing, with no credential value in
any artifact, log or durable state. The owner ruled that a provider exposing no
monetary surface satisfies the contract's "provider explicitly unavailable"
usage branch, so the increment records `cost_microusd: null` and
`zero_or_not_billed_established: false`; billable-usage accounting stays
unverified, Azure DevOps effects were not run, and the two pre-existing Control
gate failures (a repo-wide `mix format --check-formatted` divergence and a stale
`JsonDocument` alias under `--warnings-as-errors`) were recorded in
`docs/TODO.md`; the stale `JsonDocument` alias was removed and closed in
`docs/archive/CLOSED-TODO.md` (2026-11-19).

Goal [0006f](archive/0006f-pi-native-capability.md) completed its owner-scoped
2026-11-14 Windows closure and is archived. The exact pi `1.5.2` Windows
executable blob (`sha256:40a062be…`) promotes start, events, cancel and
adapter-level retained resume under implementation identity `pi-rpc-v1`, with a
loopback repository turn (exact artifact bytes, canonical TaskResult and an
independently materialized repository Subject), cancellation that drains the
in-flight turn, a two-process retained resume, a promotion probe and the
recorded negative controls (unknown or unanchored version line, `mise` PATH shim
blob mismatch, unreadable digest, missing `--mode rpc` transport, incompatible
or stale resume handle, superseded session identity, non-Windows platform)
bound to the tested binary. Handoff, guidance, pause, approval response,
provider access, billable usage and hard cost limits stay explicitly
unsupported. The credentialed provider turn stays an unverified operation: the
contract's own prerequisite audit records that this environment has no approved
provider resource, provider identity or permitted spend (`0006h` owns that
work), and the Linux v2 owner path is unavailable, so Linux admission stays
fail-closed and no Windows observation is promoted as Linux support. Linux
evidence stays a requirement for `0006-final` under that goal's full-series
acceptance contract.

Goal [0006e](archive/0006e-claude-native-capability.md) completed its
owner-scoped 2026-11-14 Windows closure and is archived. The exact Claude Code
`2.1.323` executable blob (`sha256:5064e6e0…`) promotes start, events, cancel,
the structured-output result and its repository artifact on Windows, with the
deferred `system/init` barrier, a credentialed repository turn, cancellation and
the recorded negative controls (blob mismatch against the real PATH shim,
missing transport, terminal result without matching init, closed or superseded
session) bound to the tested binary and the observed revision. Resume, handoff,
guidance, pause, approval response, provider access, billable usage and hard
cost limits stay explicitly unsupported, and the promoted transport selects one
recorded narrow permission value (`--permission-mode acceptEdits`) because no
approval bridge is verified. Linux remains explicitly unsupported: the Linux v2
owner path needs an installed A/B systemd runtime with a delegated cgroup-v2
parent and cross-UID peer inspection, which the available hosts do not provide.
This closure is not a full-series, release, native-capability or exact-Subject
acceptance certificate; Linux evidence stays a requirement for `0006-final`
under that goal's full-series acceptance contract.

Goal [0006d](archive/0006d-codex-native-capability.md) completed its
owner-approved 2026-11-13 preserved-unsupported scope and is archived. The
exact Codex `0.168.0` executable blob promotes start, events and cancel on
Windows only, with transport containment, a credentialed repository turn,
cancellation, artifact and cumulative-counter observations bound to the tested
binary and the reviewed commit. Linux remains explicitly unsupported, so this
closure is not a full-series, release, native-capability or exact-Subject
acceptance certificate; Linux evidence stays a requirement for `0006-final`
under that goal's full-series acceptance contract.

Goal [0006b](archive/0006b-crash-safe-process-containment.md) completed its
owner-approved 2026-10-10 bounded pre-0.0.1 iteration and is archived. Its closure
is not a release, native-capability or whole-project readiness certificate.
Deferred verification remains unpassed; use that goal's amended closure contract rather than treating
every full-series acceptance requirement below as a blocker for this iteration.

Goal [0006c](archive/0006c-retained-session-continuity.md) completed its
owner-approved 2026-11-11 preserved-unsupported scope and is archived. Windows
retained resume and Linux/Windows compatible fresh handoff are locally verified;
Linux v2 retained resume remains an explicit prerequisite for 0006f and is not
a passed predicate. Its closure is not a release, native-capability or
exact-Subject acceptance certificate.

Owner directive 2026-11-11: until the first prototype and release, every
harness goal tracks the latest stable client rather than freezing an older
release. Harness goals cover Pi, Oh My Pi (OMP), Codex, Claude Code, OmO
(`oh-my-openagent`), and OpenCode V2. OpenCode V1.x is skipped; do not add or
maintain a V1 adapter. Evidence for an older binary remains historical and
cannot satisfy a newer pin. OpenCode V2's promoted pin is 2.4.1 (Windows
surface promoted under Q6=F2, 2026-11-25; Linux admission stays fail-closed
until the dispatched linux-native-v2-acceptance opencode_native_health row is
green and binds the exact Linux ELF).

Each active goal below is one independently meaningful outcome, sized for about
12 hours of the receiving agent's own work including its evidence production,
and one complete pull request. This is a feedback-window guide, not a deadline
or an automatic stop; waiting, observation and other parties' decisions do not
count toward it, and elapsed time never establishes success. Every PR must be
safe to merge by itself: the repository remains runnable, existing supported
behavior stays correct, and no unmerged sibling is required for correctness.

Each series ends with a single series release receipt, produced by that series'
last lettered goal. The receipt preserves the full-series acceptance contract
and maps every clause to evidence valid for the reviewed exact Subject; it is
not a separate `-final` goal or a second review round. Read the contract before
implementation; the closing goal reviews the integrated outcome. The archived
0006 `-final` remains a historical record of the superseded convention, with its
full-series acceptance still incomplete as recorded above.

The revised unstarted goals separate the run's evidence-producing `Done when`
from the owner's review afterward. A model cannot supply the owner's verdict.
Missing user-only input at the start means stop and report the exact item, not
start partially or replace required real evidence; remaining reversible details
take reported defaults. Closing reports pair each required item with its
evidence, exact check results and unresolved limitations.

The provider evidence boundary for 0007d/0007e is `fixtures_only`: real Portal
API and database behavior plus controlled provider fixtures; no real provider
is contacted. Missing live credentials or authorization remains unverified,
never fixture success. Provider-side resource mutation is a separate authorized
outcome, not part of these goals. The 0008 evaluations use `reuse_existing`:
the existing configured worker/reviewer routing and authorization, with actual
observed model identities, provenance and total known usage, including
exploration, implementation, verification, review, repair and failed attempts.
No new cap or savings percentage is invented. The 12 execution goals stay
separate; only their redundant series-review files are absorbed.

The 0006 order row is retained as history, not an instruction to rerun its
archived review; its unmet requirements and prerequisites remain unmet as
recorded above.

| Series | Default serial order |
| --- | --- |
| 0006 | 0006d through 0006k, then 0006-final (0006a, 0006b and 0006c archived) |
| 0007 | 0007a through 0007i; 0007i produces the series release receipt (all nine archived at the owner's verdict, 2026-11-18) |
| 0008 | 0008a through 0008d; 0008d produces the series release receipt |
| 0009 (single goal) | Independent achieve-contract amendments; prerequisite only for 0007h |

Independent goals may run in parallel once their stated prerequisites are met.
0007c and 0007f build on the 0007b views; 0007d builds on the shell; 0007e needs
the connection, work-detail and editing outcomes. 0007g builds on 0007f; 0007h
needs 0007b and the accepted 0009 amendment, not the whole 0006 series. 0008a has
no prerequisite; 0008b and 0008c independently consume it. 0008d needs those
three outcomes and the 0007c/0007f surfaces, not the whole workspace series.
0009 has no prerequisite; it does not block the other goals directly. Series
receipts reuse valid evidence, never repeat implementation or duplicate
authorized acceptance actions. Missing evidence or unresolved requirements keep
the receipt incomplete; owner verdicts are recorded separately when they arrive.

**0006g, 0006j and 0006k — administrative recording closure (2026-11-17).** These three goals are archived with the rest of the series. This is recording closure only and **does not satisfy the completion contract**: 0006g's delivered outcome is the unsupported decision recorded at `daemon/internal/harness/testdata/opencode/2.3.0/README.md:1-3`; 0006j's receipt states `Status: incomplete; no operational capability promoted on either platform` (`docs/evidence/goal-0006j-omp-native-capability-2026-11-14.md:3`) with a later addendum recording an authorized Windows acceptance and a Linux partial; 0006k's implementation reached the release Subject via PR #22, but no goal receipt or credentialed Control/daemon witness execution was recorded, and its closure paragraph was missing until this line. Their unmet requirements remain unmet. That unsupported outcome was superseded on 2026-11-25 by the owner-approved Q6=F2 promotion (docs/design/harness.md OpenCode V2 row; 0010 D1/W6-04); the 2.3.0 receipts remain historical evidence.

**0007a-0007i - archived at the owner's verdict (2026-11-18).** All nine goals are merged; `0007i` carries the series release receipt, whose rows name the revision their evidence came from and list their non-green attempts honestly. The limits that receipt records stand as recorded: the locally observed `pwsh` host limitation in the full Control run, the live work-detail matrix and the live scoped-conversation walk not re-run on the final revision, and native admission observed at the Control layer only. The goals' own documents moved into `archive/`; their content is unchanged.

## Durable engineering work

| Goal | Desired outcome |
| --- | --- |
| [0006d](archive/0006d-codex-native-capability.md) | Evidence-bounded Codex native capability |
| [0006e](archive/0006e-claude-native-capability.md) | Evidence-bounded Claude Code native capability |
| [0006f](archive/0006f-pi-native-capability.md) | Evidence-bounded pi native continuity |
| [0006g](archive/0006g-opencode-support-decision.md) | Evidence-backed OpenCode V2 support decision |
| [0006h](archive/0006h-credentialed-provider-accounting.md) | Credentialed provider reconciliation and accounting |
| [0006i](archive/0006i-exact-subject-release-acceptance.md) | Exact-subject release and authorized acceptance |
| [0006j](archive/0006j-omp-native-capability.md) | Evidence-bounded Oh My Pi native capability |
| [0006k](archive/0006k-omo-native-capability.md) | Evidence-bounded OmO native capability |
| [0006-final](archive/0006-final.md) | Archived series-review record; **accepted by the owner** (wxxb789, 2026-11-17) with recorded incompleteness: the series' own findings F1-F8 stay unmet and no claim is made that the completion contract is satisfied |

## Modern workspace

| Goal | Desired outcome |
| --- | --- |
| [0007a](archive/0007a-deployable-workspace-shell.md) | Deployable authenticated workspace shell |
| [0007b](archive/0007b-readable-work-views.md) | Readable project, board and work-detail views |
| [0007c](archive/0007c-safe-work-planning.md) | Safe project and work-item editing |
| [0007d](archive/0007d-connection-management.md) | GitHub and Azure DevOps connection management |
| [0007e](archive/0007e-resource-binding-and-sync.md) | Project resource binding and truthful synchronization |
| [0007f](archive/0007f-runtime-control.md) | Runtime visibility and trustworthy execution control |
| [0007g](archive/0007g-scoped-engineering-chat.md) | Scoped, recoverable engineering conversation |
| [0007h](archive/0007h-goal-attention-workspace.md) | Goal, attention and decision workspace |
| [0007i](archive/0007i-portal-cutover.md) | Single real-time Portal cutover and the 0007 series release receipt; **accepted by the owner** (wxxb789, 2026-11-18) |

## Model-independent quality

| Goal | Desired outcome |
| --- | --- |
| [0008a](archive/0008a-auditable-acceptance-workflow.md) | Auditable model-independent acceptance workflow |
| [0008b](archive/0008b-go-model-routing.md) | Archived per-class Go routing evidence; **accepted by the owner** (wxxb789, 2026-11-18); the class-B finding it kept open was fixed by #56 |
| [0008c](archive/0008c-elixir-model-routing.md) | Evidence-based Elixir model routing |
| [0008d](archive/0008d-typescript-model-routing.md) | Archived TypeScript routing evidence and the 0008 series release receipt; **accepted by the owner** (wxxb789, 2026-11-17) with the limits its receipt records |

## Achieve-contract amendments

| Goal | Desired outcome |
| --- | --- |
| [0009](archive/0009-achieve-contract-amendments.md) | Produced achieve authority, single-item integration and single-stream Subject amendments A/B/C; **accepted by the owner** (wxxb789, 2026-11-17) |

## Refactor program

| Goal | Desired outcome |
| --- | --- |
| [0010](archive/0010-refactor-program.md) | Whole-repository refactor program under the owner's 2026-11-21 mandate, **archived 2026-12-02** with the owner's recorded verdict and the closure evidence record on `main`; its blocked carries (W5-02, W6-04, W6-05, W6-06b) and the open W4-23 question remain in `docs/TODO.md` |

Read [fixed design](../design/README.md) and root `AGENTS.md` before executing.
Goal payloads define completion, not implementation plans. A dependency listed
inside a goal is a prerequisite for starting it, never permission to merge a
partial or knowingly broken state.

Native credentialed verification requires the named binary, credentials,
provider identity and permitted spend. Missing external inputs remain explicit
blockers; synthetic evidence must not be promoted. The explicit fixture-only
0007d/0007e boundary above is not native credentialed verification. Historical
goals 0001–0005 remain untouched under `archive/`. The next unsuffixed goal
number is 0011.
