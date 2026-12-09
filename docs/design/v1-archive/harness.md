> **ARCHIVED DESIGN (v1):** Superseded by the [Symmetry v2 Core Design](../README.md). Retained as historical architecture provenance for the v1 baseline; not an active implementation target.

# Native harness boundary

Normative target. Go adapters translate native protocols into Symmetry v1.
Do not require native CLIs to speak the existing fake-agent JSON dialect.

## Fixed transport choices

| Harness | Transport choice | v1 control policy |
| --- | --- | --- |
| Codex | `codex app-server`, stdio JSON-RPC; exact generated-schema digest gate | native thread/turn lifecycle; capability-probed steering, interrupt and approval mapping |
| Claude Code | headless CLI with documented JSON/stream-JSON output; 2.1.323 defers `system/init` until the first user frame; promotion is bound to the exact executed blob (`sha256:5064e6e0…`) plus the anchored `2.1.323 (Claude Code)` version line | process cancellation; `Open` waits only for process readiness, and every terminal requires a matching `system/init`; next-turn guidance, resume, safe pause and an interactive approval bridge stay unsupported; native model identity is reported by `system/init` and is not claimed by the projection |
| Pi | native `--mode rpc`, JSONL stdin/stdout; `agent_settled` is the settled boundary; promotion is bound to the exact pi `1.5.2` Windows blob (`sha256:40a062be…`) | prompt/steer/abort/session RPC mapping; no inferred OS pause; promoted operations are start, events, cancel and retained resume, projected under implementation identity `pi-rpc-v1` |
| Oh My Pi (OMP) | native `omp --mode rpc`, independent JSONL decoder; `ready` then negotiated v2; matching `prompt_result` plus `session_settled` are required | `18.20.0` candidate implementation; all executable capabilities remain unpromoted: positive generation evidence is unavailable under zero permitted spend and the relay's advertised nonzero rates; never inherit Pi claims |
| OmO (`oh-my-openagent`) | native `omo --mode rpc`, independent classic JSONL decoder; exact `5.1.69` Windows/Linux executable pins | start, events, cancel, retained resume and same-machine fresh handoff for the fixed `read,write` tool profile; no inherited Pi claim |
| OpenCode V2 | daemon-owned loopback `opencode serve`, V2 `/api/...` HTTP API + SSE | 2.4.1 re-anchored and partially promoted (owner ruling Q6=F2, 2026-11-25): the Windows surface (start/events/cancel) is bound to the exact release bytes; Linux admission stays fail-closed until a dispatched `linux-native-v2-acceptance` `opencode_native_health` row is green under the Linux v2 owner and binds the exact Linux ELF; unknown versions and blobs refuse before workspace/process effects; truncated provider responses, usage reconciliation, SSE reconnect/replay and retained-session recovery remain unproven and unpromoted; V1.x is skipped |

Primary references and installed binaries checked 2026-11-11:
[Codex app-server](https://developers.openai.com/codex/app-server/),
[Claude Code programmatic use](https://code.claude.com/docs/en/headless),
[Pi RPC](https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/rpc.md),
[OMP RPC](https://github.com/can1357/oh-my-pi/blob/main/docs/rpc.md),
[OmO CLI reference](https://github.com/code-yeongyu/oh-my-openagent/blob/dev/docs/reference/cli.md),
[OpenCode V2 API](https://opencode.ai/docs/api/).
These choose the integration architecture, not untested compatibility claims.
Implementation records exact installed CLI version and sanitized native fixtures
in `daemon/internal/harness/testdata/<kind>/<version>/`. Release support is an
explicit tested version set/range; an unknown version cannot advertise unverified
controls. Read the installed protocol/help/schema to fill exact wire DTO fields;
do not choose a different integration architecture without amendment.

Codex 0.167.2 starts every shell tool child in a detached session
(`StdioPolicy::RedirectForShellTool` calls `setsid`), so the default
process-group owner cannot prove Linux containment for a repository turn. The
Windows Job-object path is verified; Linux Codex admission stays fail-closed
until the Linux v2 cgroup owner carries the same exact-binary evidence. Do not
promote Linux from Windows evidence.

Claude Code promotion is bound the same way: the resolved `claude.exe` SHA-256,
the anchored `2.1.323 (Claude Code)` version line and the committed fixture
digests must all match, and a PATH shim that reports the same version is a
different blob that promotes nothing. Each probe command (`--version`,
`--help`) is bounded at 5 s and 64 KiB of output: the pinned 367 MB Windows
executable answered well under 1 s on an idle host but has exceeded 1 s under
host load, and because a deadline is not a tolerated sentinel a spurious expiry
would fail daemon startup instead of reporting an unavailable client. Version
and transport agreement stay necessary but never sufficient. Linux Claude admission
stays fail-closed pending the exact-binary Linux v2 qualification below. The
`claude_containment` row proves containment only; it does not qualify a Claude
turn or promote capabilities. Windows evidence is never promoted as Linux
support. Because the permission layer is not a containment boundary, the fixed
transport argv selects the narrowest native permission mode that keeps a real
repository turn possible
(`--permission-mode acceptEdits`). The measured bounds of that mode are
tool-specific and recorded per control in
`daemon/internal/harness/testdata/claude/2.1.323/`: a file-tool write inside the
session working directories was approved, a file-tool write outside them was
denied, an edit-classified shell command was approved, and a non-edit shell
command was denied as requiring approval. The mode is not a bypass flag and its
classifier is not a containment boundary; the OS process owner remains the
boundary, and repository-local settings were measured to remove tools while no
tested allow rule widened the policy.

Pi promotion is bound the same way for `1.5.2`: the anchored `1.5.2` version
line, the `--mode rpc` help transport, the resolved Windows `pi.exe` SHA-256 and
the committed fixture digests under
`daemon/internal/harness/testdata/pi/1.5.2/` must all match before start,
events, cancel and retained resume are advertised. The mise PATH shim reports
the same version line and is a different blob, so it promotes nothing. Pi
startup, events, cancel and adapter-level retained resume are proved on Windows
against that blob; handoff, native steer, safe pause, approval response,
provider access, billable usage and hard cost limits stay explicitly
unsupported, and the probe bound is five seconds because the pinned client
answers `--help` in about 1.6 s. Linux admission stays fail-closed until the
Linux v2 owner path carries exact-binary evidence, and Windows evidence is
never promoted as Linux support.

OmO promotion is independently bound to `5.1.69`, the complete
`omo 5.1.69 (engine: senpi 2026.11.10-2; scheme nodef)` version line,
`--mode <json|rpc>` help and each platform's executable SHA-256. The pins,
native transcripts, public-adapter receipts and reproduction commands are in
`daemon/internal/harness/testdata/omo/5.1.69/`. Startup additionally requires
classic protocol 1, exact server/engine versions, durable client-message IDs,
an effect ledger, explicit idle state and applied workspace permissions.
Unknown versions, bytes or protocol identities fail closed.

The OmO argv fixes `--tools read,write`; profiles cannot enable shell,
delegation, extensions or additional tools. This is a bounded repository
file-work capability, not a claim about arbitrary shell children or detached
process containment. On Linux, `omo` requires the Linux v2 cgroup owner and
the exact-binary qualification below for new runs. Each semantic result
requires a complete normal assistant message matching `agent_end`, followed by
`agent_settled` and `agent_idle`, plus a version-3 native session header matching
the exact session ID and workspace. Retained resume checks that header before
input; fresh sessions may create it on their first turn, but cannot publish a
semantic result without it. Every handoff creates a different native session;
native handles and session-directory paths remain daemon-local.

The approved Tencent relay performed real inference, but that is not Symmetry
provider-broker verification: provider access, native steer, safe pause,
approval responses and hard cost enforcement remain unsupported. Native
`costUnknown: true` remains unknown usage, never free inference. Native
rule-driven interventions are also unverified: the Windows witness observed a
`repetitive-turns` interruption of a partial result. Do not retry its already
admitted input as new work or treat an uncorrelated continuation as success.
Direct native process restart and local adapter journal reopen are distinct
from a credentialed OmO daemon/Control crash-recovery experiment.

Goal attachment acknowledgement loss is resolved by one authoritative GET using
the original Run, fence and still-live request budget. Only a validated receipt
persisted to the local session mapping can unblock the original turn. An absent,
malformed or mismatched readback keeps the exact ready outbox and unknown PUT
outcome; it grants neither a new admission nor permission to bypass cancellation
or lease expiry. Native active-turn reattachment after daemon restart remains
unsupported; restart reconciles known physical stop and its exact receipts.

Until the first prototype and release, each harness tracks the latest stable
client (owner directive 2026-11-11). Do not freeze an older pin merely because
its fixtures exist. A version jump requires a fresh probe, fixtures, capability
projection and exact-binary evidence; older observations remain historical and
do not satisfy the new pin. When release support is declared, the tested set or
range becomes explicit and an unknown version remains fail-closed.

OMP is registered separately as `omp`, with candidate implementation identity
`omp-rpc-v2`. The `18.20.0` Windows and Ubuntu observations bind their exact
executable blobs, not the mise shim or a matching version string alone. The
candidate checks the initial `ready`, negotiates protocol v2 before a prompt,
and rejects an incompatible version. On Linux, `omp` requires the Linux v2
cgroup owner and the exact-binary qualification below for new runs.
Candidate transport observations include native abort and reopening a failed
session in a second process. Neither establishes successful repository work,
retained-work recovery, compatible fresh handoff or a verified provider bridge.
The initial environment credential was refused with HTTP 401 on both platforms;
those observations do not test the virtual key in the operator's harness
configuration. The corrected configured credential passed a non-generating
authenticated relay metadata read. That read advertised nonzero token rates,
so no generation request used the corrected credential under zero permitted
spend. Credentials are passed only through process environments, never persisted.
Native zero usage counters and catalog prices do not establish zero billing.
The capability projection stays fail-closed on both platforms until the missing
success evidence is produced.
See the [OMP evidence receipt](../evidence/goal-0006j-omp-native-capability-2026-11-14.md)
and the versioned fixtures under `daemon/internal/harness/testdata/omp/18.20.0/`.

## Go API shape

Use a concrete registry with one constructor per supported harness, not a dynamic plugin loader.
The consumer interface expresses lifecycle; transport-specific DTOs stay private.

```go
type Adapter interface {
    Probe(context.Context) (Capabilities, error)
    Start(context.Context, StartRequest, EventSink) (Session, error)
}

type Session interface {
    Control(context.Context, ControlRequest) (ControlReceipt, error)
    Wait(context.Context) (TaskResult, error)
    Close(context.Context) error
}
```

StartRequest contains admission identity, local workspace, decoded context,
model profile, limits and optional validated local resume handle. It does not
contain server credentials. Session owns at most one native turn at a time.
EventSink accepts bounded typed events and returns persistence errors. Do not
acknowledge events that could not be durably journaled. Reuse existing process
runner/process-tree termination and outbox; avoid a parallel persistence path.

Capabilities are produced by executable/version probing and tested transport
behavior, not arbitrary configuration booleans. A configured `generic` adapter
remains for legacy commands/fake-agent tests, but cannot claim native resume,
guidance, approvals or usage without an explicit tested bridge.

## Session and workspace recovery

Persist launch intent before starting. After native session creation, persist
local_handle_id -> native session handle + workspace fingerprint + native version
before sending session_started. For a linked worktree the workspace fingerprint
binds machine-local canonical directory, repository identity and daemon worktree
ownership; for a Linux v2 run it binds only the A-owned launch/checkout intent
and the measured seed receipt, never B's Git metadata. A Git commit is a separate
moving artifact identity, not the session's directory key.

If a crash occurs between native creation and handle persistence, classify the
launch as uncertain; reconcile the existing process/workspace before creating a
replacement. Never start a second agent merely because an RPC timed out.
Restart recovery retains current conservative process-tree cleanup/fencing;
resume occurs as a new admitted execution after prior execution is known stopped.
Do not pretend a new daemon reattached to an unverifiable live child.

Resume requires same machine, compatible native version, same repository and
workspace fingerprint, no other active owner, retained native data, and current
goal authorization. A native "resume rejected" is typed and visible. A fresh
session handoff preserves committed work and reconstructs context. Changing model
or harness is an explicit new admission, with lineage preserved.

Default goal-managed workspaces use `git_worktree` outside the new Linux run
path. New Linux runs require `git_clone_v2` and distinct host UIDs: B owns a
disposable per-run standalone Git clone, while A exclusively owns the source
repository, launch/checkout intent, seed, artifact validation
and promotion. A must not run Git against B-owned configuration or treat B's
worktree metadata as ownership proof. The clone is prepared only after the
existing durable handoff and initial lease acknowledgement. Its checkout-ready
message originates from B and is not proof that B-owned files or Git metadata
are immutable; A binds only the exact RunKey, seed, target identity and
readback to its journal. A validates a proposed commit in A-owned quarantine
after physical stop before promoting it. Windows workspace behavior and
recovery of existing legacy Linux workspaces remain unchanged. A failed run's
only artifact cannot be cleaned up under cleanup=always; retention reason is
durable. Cross-machine handoff requires an artifact published to an authorized
Git location by a separately allowed action. A reachable authorized Git commit
is a necessary safety precondition, not a promise that cross-machine handoff
is available. The current verified scheduling path is source-machine-local;
cross-machine handoff remains unsupported unless a separately verified adapter
and capability path is present. A local commit is not globally reachable just
because its SHA is known.

A retained Linux v2 session may reuse its predecessor B clone only through a
daemon-local grant issued by the Store for the new RunKey. The grant binds the
source clone intent/seed/checkout, the exact predecessor stop certificate, the
new RunKey and the workspace fingerprint; it never transfers clone deletion
ownership. The trusted gate/bootstrap must gain a reuse mode that opens the
existing target, verifies its pinned device/inode and B identity, performs no
mkdir/checkout/delete/Git effect, and revalidates before exec. Without that
native mode, admission remains `resume_rejected`; a prior RunKey or a matching
path alone is never reuse authority.

## Linux v2 owner qualification

Amendment (2026-12-03, owner-approved; the policy half of W5-02's unblock condition).

The Linux v2 cgroup owner is mandatory for new Linux harness runs. A kind is
qualified only by **both** a green row binding its exact executable in a
protected `workflow_dispatch` run of `linux-native-v2-acceptance` on a
qualifying host **and** that dispatch succeeding as a whole: a case set that
exits 0 inside a run that failed elsewhere qualifies nothing, and a kind without
both fails closed before workspace or process effects. The ordinary Linux owner
is not a fallback. Existing legacy journals retain their recovery rules.
Containment acceptance proves launch, gate release, stop, replay and recovery
under the installed owner; it does not promote harness capabilities.

W5-02b supplies the `omo`, `omp` and `generic` rows. Until a kind's row and
dispatch exist, production routing for those kinds is unchanged: this section
states the target policy and the fail-closed rule, and W5-02b implements the
routing with the rows. Each row binds the executed
path and SHA-256, with the pinned version line for `omo` and `omp`. The
`generic` row binds the subject-built fixture only, not arbitrary commands.
W5-02b defines the runtime selection and B-side credential rules through
`config.Validate` and `VerifyLinuxOwnerInstallation`, without witness-only
exceptions.

The [Goal 0006b host requirements](../goals/archive/0006b-crash-safe-process-containment.md)
include x86-64 Linux, systemd as PID 1, unified cgroup v2 with delegated leaf
migration, exact `cgroup.kill`, `populated 0` and transient-unit stop proof,
**exclusive** cgroup delegation to the daemon/helper UID A, and an installed
root-owned transient launcher restricted to one distinct native UID B with
operator-provisioned B HOME, credentials and approved workspace/Git access;
**A and B share neither host credentials nor cgroup control permissions**.
Without host ptrace privileges, A must verify real namespace identities, read
B's `fdinfo` and duplicate the exact connected B socket with `pidfd_getfd`
after B drops credentials. Goal 0006b allows WSL2 only when it provides the same
verified systemd delegation and service lifecycle **and** passes those checks; a
kernel denying them fails closed, and systemd alone does not certify native
support.

The same protected job must pass the host probe and the installed A/B
assertions. Acceptance requires a readable AppArmor policy interface, the
unprivileged-userns restriction set to `1`, and `userns=per_program` from
both the installer and installed daemon verification. Do not disable the
restriction or substitute `not_needed`, a probe-only pass, or Windows
evidence for the installed Linux witness.

## Controls and permissions

Implement cancel using native abort when available, then bounded process-tree
termination fallback. Both are cancellation, not safe pause. Implement guidance
with native steer only when semantics are verified; otherwise store guidance for
the next turn. Pause capability is false until an adapter proves a safe retained
boundary and matching resume semantics under Symmetry's existing lifecycle.
Goal-level scheduling pause works even when native safe pause is unsupported.

Native permission requests are mapped only for adapters whose verified API has a
response path. Persist request identity and exact tool/action digest; reconnect
does not reuse approval for a different native request. No bypass flags, global
allow-all or inferred permission expansion to make unattended execution work.
For unsupported approval bridges, surface the limitation and require a native
operator interaction or an explicitly configured narrow permission policy.

OpenCode server binds loopback, uses per-daemon authentication where supported,
and is owned/terminated by the daemon. If a version cannot isolate/authenticate
that server adequately for the deployment, do not mark it supported there.
Never expose the native server as a public Symmetry API. Keep credentials local.

The [2.4.1 re-anchored evidence](../../daemon/internal/harness/testdata/opencode/2.4.1/README.md)
records, on the exact Windows PE and the native Linux ELF, success, provider
failure, interruption, continuation through the permission-reply path and
cleanup, with native `session.execution.*` terminals and matching `outcome`
readbacks. Promotion is bound to the exact `v2.4.1` release bytes
(`opencode-windows-x64.zip` `sha256:831e0080…` → extracted blob `f3da11bf…`;
`opencode-linux-x64.tar.gz` `sha256:9ddd18e3…` → extracted blob `ec93043f…`),
the readiness identity (`pid` equals the server pid and `version == "2.4.1"`)
and the re-anchored route set; an unknown version or blob refuses before
workspace/process effects. The Windows surface promotes; Linux admission stays
fail-closed until the dispatched `linux-native-v2-acceptance`
`opencode_native_health` row is green under the Linux v2 owner, and WSL native
execution is never promoted as Linux containment. Truncated provider responses
are `unavailable` (the live prompt schema exposes no output-length bound),
usage counters are native but unreconciled against provider billing, and SSE
reconnect/replay/retained-session recovery remain unproven; no capability is
claimed for them. Authenticated model discovery exposes expanded provider
settings, so its raw response must never enter a log, receipt or durable
state. The evidence witness redacts that response in memory and scans its own
isolated state before writing.

## Failure vocabulary and validation

Normalize `auth`, `quota`, `rate_limit`, `network`, `unsupported_version`,
`resume_rejected`, `context_overflow`, `missing_result`, `process_failure`,
`cancelled`, `unknown_outcome`. Retry transient failures within approved admission
limits; auth/config failures do not spin. Context overflow may require a fresh
snapshot/session, not blind replay. Agent failure usage is still accounted.

Evidence required for each supported adapter: a real small repository task,
native stream replay, malformed/interleaved events, version rejection, process
cancel/drain, session resume or explicit unavailability, duplicate event replay,
usage semantics or explicit unknown, and retained artifact recovery. Test any
advertised guidance/approval/pause independently. Golden fixtures complement,
not replace, a credentialed native smoke run. Do not check credentials into Git.

Linux and Windows must both be covered for release support; tests skipped on an
unavailable machine remain pending. Native macOS daemon support is not added by
this design. A container on macOS can run the Linux deployment as today.

## Existing chat compatibility

The current Chat start path requires generic supervisory_control. Replace that
blanket requirement for native admissions with required start/events/cancel
capabilities and operation-specific checks. Preserve the legacy `generic`
command and Chat contract. New Linux `generic` runs require the Linux v2
cgroup owner and exact-binary qualification above.
Show next-turn guidance separately from native steering, and hide or explain
unavailable run-pause controls. Scheduling a goal pause does not require native
pause. Existing chat intent and command acknowledgement tests must remain valid.

Amendment (2026-11-17, scoped engineering chat). The operation list above is
corrected in place, not silently reinterpreted: the fixed adapter-operation
vocabulary has no `result` member, so no native admission can require one. The
evidence is the contract and both producers of it — `contracts/v1/common.schema.json`
declares `AdapterOperations` with `additionalProperties: false` and no `result`
member, `daemon/internal/harness/types.go` defines no result capability, and
`startGoalAdmission` (`daemon/internal/app/goal_admission.go:249`) admits exactly
`start`/`events`/`cancel` at launch —
while the terminal result already travels on the `events` stream this sentence
requires. The smallest amendment is therefore that the admission requirement is
`start` + `events` + `cancel` with `pause: "unsupported"`, which is exactly the
map Control's pre-existing native Goal admission requires
(`Orchestration.native_goal_adapter_requirement/0`), so Chat admission and Goal
admission now demand one vocabulary. Adding a `result` operation instead would
duplicate `events` in every adapter record and needs its own contract change.
`docs/evidence/goal-0007g-scoped-engineering-chat-2026-11-17.md` records the
conflict, this amendment and the fact that no test can observe a `result`
operation, because no contract or daemon surface can produce one.
