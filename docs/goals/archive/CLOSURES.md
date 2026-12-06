# Archived Goal Closures

Historical closure paragraphs and owner annotations moved verbatim from
[`docs/goals/README.md`](../README.md) so the active goals index stays concise.
Relative links are rebased for `docs/goals/archive/`; no closure wording,
owner annotation, or evidence claim is altered.

## Goal 0010

Goal [0010](0010-refactor-program.md) was the whole-repository refactor program, recorded mid-program on
2026-11-21 under the owner's same-day mandate: a thorough refactor and quality uplift in which
protocol/schema changes without backward compatibility, framework swaps and new packages are
allowed when they measurably improve robustness, performance or engineering quality, or greatly
reduce LOC, while PostgreSQL/Elixir/Go/frontend state ownership, fences, idempotency, transaction
boundaries, credential locality, provider-owned fields and the acceptance conditions are never
traded; the only non-additive v1 change is the goal's named slice (W6-09), which carries its
`docs/design/protocol.md` and `docs/design/frontend.md` amendments in the same PR. It ran as one
GDD slice per PR across waves W1-W5 and a tail W6, planned by the
[program plan](../../plans/2026-11-21-refactor-program-plan.md) (the synthesis snapshot at `a3039f0`)
and by per-slice contracts kept outside the repository; its [goal file](0010-refactor-program.md)
records the owner decisions, the per-wave status and the blocked/parked/dropped items. Unlike
earlier goals whose contract bytes are frozen, goal 0010 was owner-authorized amendable under a
three-tier policy while the program ran: status refreshes are conductor-only and logged; scope, slice, Done-when and
decision changes take effect only with an independent review recorded in its append-only
Amendment log; and it archives only when its Done-when closes and the owner's verdict is
recorded — no model declares completion. It archived on 2026-12-02 with that verdict recorded and
its closure evidence record on `main`; the closing note in `docs/goals/README.md` reserves 0011.

## Goal 0007i

Goal [0007i](0007i-portal-cutover.md) completed the single real-time Portal
cutover run on 2026-11-17 and stays in place (the 0007 lettered goals are not
archived; only their receipts are). The
[series release receipt](../../evidence/goal-0007i-portal-cutover-series-receipt-2026-11-17.md)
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

**0007a-0007i - archived at the owner's verdict (2026-11-18).** All nine goals are merged; `0007i` carries the series release receipt, whose rows name the revision their evidence came from and list their non-green attempts honestly. The limits that receipt records stand as recorded: the locally observed `pwsh` host limitation in the full Control run, the live work-detail matrix and the live scoped-conversation walk not re-run on the final revision, and native admission observed at the Control layer only. The goals' own documents moved into `archive/`; their content is unchanged.

## Goal 0009

Goal [0009](0009-achieve-contract-amendments.md) produced its A/B/C
amendment evidence and is archived with its contract text unchanged. The
[implementation receipt](../../evidence/goal-0009-achieve-contract-amendments-2026-11-15.md)
pairs every standalone Done-when clause with the amended documents/schema,
real local operator achieve/readiness/replay/event, preserved refusals,
single-required binding and approval identity, final 1,091-blob single-stream
measurements, and independent amendment review. Its result is **produced and
awaiting the owner's verdict**, not a model-signed owner acceptance. Windows
aggregate test timeouts, missing Portal assets/fresh frontend dependencies and
unexecuted qualification/browser/hosted-CI checks remain explicit; this closure
does not convert them into passes or certify a release.

## Goal 0008a

Goal [0008a](0008a-auditable-acceptance-workflow.md) completed its executable
acceptance-workflow increment and is archived with its contract bytes unchanged.
The [evidence record](../../evidence/goal-0008a-auditable-acceptance-workflow-2026-11-15.md)
binds one real lightweight-worker Go task, passing frozen checks and independent
source review to exact Subject `b14e8469…`, and records a real native-Windows/Linux
qualification boundary as a preserved, nonaccepted escalation. Eight disposable
copies of the accepted run produced nine observed CLI refusals for stale, missing,
weakened, incomplete and fabricated inputs. The runner, task instructions, scoped
skill and sanitized receipts live under
[`docs/evaluations/model-routing/`](../../evaluations/model-routing/README.md).
Billing and price versions remain unknown, with actual model identities, usage
and explicit partial-coordinator accounting retained; no routing policy,
model-family independence, native capability or owner `achieve` is promoted.

## Goal 0008d

Goal [0008d](0008d-typescript-model-routing.md) closed the series with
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
and the [series release receipt](../../evidence/goal-0008d-series-release-receipt-2026-11-17.md)
live under
[`docs/evaluations/model-routing/`](../../evaluations/model-routing/README.md) and
[`docs/evidence/goal-0008d-typescript-model-routing-2026-11-17.md`](../../evidence/goal-0008d-typescript-model-routing-2026-11-17.md);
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

## Goal 0008b

Goal [0008b](0008b-go-model-routing.md) produced its per-class routing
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
[`docs/evaluations/model-routing/`](../../evaluations/model-routing/README.md) and
[`docs/evidence/goal-0008b-go-model-routing-2026-11-17.md`](../../evidence/goal-0008b-go-model-routing-2026-11-17.md).
Billing and price versions remain unknown, single-sample comparisons are reported
as such, and the result is **produced and awaiting the owner's verdict**: no model
signs for the owner, and no routing policy is promoted here.

**0008 prerequisite text — recording note (2026-11-19).** The archived 0008d goal
document's prerequisite sentence names "the accepted 0008b and 0008c results"
(`docs/goals/archive/0008d-typescript-model-routing.md:13`). Archived goal documents keep
their bytes unchanged, so the sentence stays as written; the owner's verdicts,
recorded in the goal rows in `docs/goals/README.md` as they arrive, govern: 0008b is **accepted by
the owner** (wxxb789, 2026-11-18), while 0008c's result is produced and awaiting
the owner's verdict.

## Goal 0006-final

Goal [0006-final](0006-final.md) completed its documentation-only review
recording on 2026-11-15 and is archived with its text unchanged and its five
relative link targets rebased for the archive directory; **full-series acceptance
remains incomplete**. The
[final series-review receipt](../../evidence/goal-0006-final-series-review-2026-11-15.md)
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

## Goal 0006g, 0006j and 0006k

**0006g, 0006j and 0006k — administrative recording closure (2026-11-17).** These three goals are archived with the rest of the series. This is recording closure only and **does not satisfy the completion contract**: 0006g's delivered outcome is the unsupported decision recorded at `daemon/internal/harness/testdata/opencode/2.3.0/README.md:1-3`; 0006j's receipt states `Status: incomplete; no operational capability promoted on either platform` (`docs/evidence/goal-0006j-omp-native-capability-2026-11-14.md:3`) with a later addendum recording an authorized Windows acceptance and a Linux partial; 0006k's implementation reached the release Subject via PR #22, but no goal receipt or credentialed Control/daemon witness execution was recorded, and its closure paragraph was missing until this line. Their unmet requirements remain unmet. That unsupported outcome was superseded on 2026-11-25 by the owner-approved Q6=F2 promotion (`docs/design/harness.md` OpenCode V2 row; 0010 D1/W6-04); the 2.3.0 receipts remain historical evidence.

## Goal 0006i

Goal [0006i](0006i-exact-subject-release-acceptance.md) completed its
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
[`docs/evidence/goal-0006i-exact-subject-release-acceptance-2026-11-15.md`](../../evidence/goal-0006i-exact-subject-release-acceptance-2026-11-15.md).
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

## Goal 0006h

Goal [0006h](0006h-credentialed-provider-accounting.md) completed its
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

## Goal 0006f

Goal [0006f](0006f-pi-native-capability.md) completed its owner-scoped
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

## Goal 0006e

Goal [0006e](0006e-claude-native-capability.md) completed its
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

## Goal 0006d

Goal [0006d](0006d-codex-native-capability.md) completed its
owner-approved 2026-11-13 preserved-unsupported scope and is archived. The
exact Codex `0.168.0` executable blob promotes start, events and cancel on
Windows only, with transport containment, a credentialed repository turn,
cancellation, artifact and cumulative-counter observations bound to the tested
binary and the reviewed commit. Linux remains explicitly unsupported, so this
closure is not a full-series, release, native-capability or exact-Subject
acceptance certificate; Linux evidence stays a requirement for `0006-final`
under that goal's full-series acceptance contract.

## Goal 0006b

Goal [0006b](0006b-crash-safe-process-containment.md) completed its
owner-approved 2026-10-10 bounded pre-0.0.1 iteration and is archived. Its closure
is not a release, native-capability or whole-project readiness certificate.
Deferred verification remains unpassed; use that goal's amended closure contract rather than treating
every full-series acceptance requirement as a blocker for this iteration.

## Goal 0006c

Goal [0006c](0006c-retained-session-continuity.md) completed its
owner-approved 2026-11-11 preserved-unsupported scope and is archived. Windows
retained resume and Linux/Windows compatible fresh handoff are locally verified;
Linux v2 retained resume remains an explicit prerequisite for 0006f and is not
a passed predicate. Its closure is not a release, native-capability or
exact-Subject acceptance certificate.
