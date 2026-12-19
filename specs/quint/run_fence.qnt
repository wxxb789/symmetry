module run_fence {
  // Bounded Run Fence safety model for Goal 0033a. Time is minutes; the lease TTL is
  // 10 minutes and the late-terminal grace window is lease_expires_at + 8 minutes.
  // The bounds select two instances, two runs, two generations, two runtime epochs,
  // two terminal ids/bodies, and two in-flight daemon messages.
  pure val Instances: Set[str] = Set("inst1", "inst2")
  pure val RunIds: Set[str] = Set("r1", "r2")
  pure val MaxGeneration: int = 2
  pure val LeaseTtl: int = 10
  pure val TerminalGrace: int = 8
  pure val MaxClock: int = 19
  pure val MaxMailbox: int = 2
  pure val ClockTicks: Set[int] = Set(11, 19)
  pure val TerminalIds: Set[str] = Set("t1", "t2")
  pure val BodyStates: Set[str] = Set("ok", "fail")
  pure val CredentialKinds: Set[str] = Set("run_token", "instance_token")
  pure val FenceFaults: Set[str] = Set("generation", "claim", "token", "runtime_epoch", "instance", "run")
  pure val MessageKinds: Set[str] = Set("progress", "terminal")

  type Phase = Pending | Active | Settled

  type Fence = {
    runId: str,
    generation: int,
    claimId: str,
    runtimeEpoch: int,
    leaseToken: str,
    instanceId: str,
  }

  type Credential = {
    kind: str,
    subject: str,
  }

  type Run = {
    phase: Phase,
    generation: int,
    runtimeEpoch: int,
    progressed: bool,
    terminalTransitionId: str,
    terminalBodyDigest: str,
  }

  type Request = {
    kind: str,
  }

  type Decision = {
    outcome: str,
    error: str,
    runAfter: Run,
    changed: bool,
    violations: Set[str],
  }

  pure def pendingRun: Run = {
    phase: Pending,
    generation: 0,
    runtimeEpoch: 0,
    progressed: false,
    terminalTransitionId: "",
    terminalBodyDigest: "",
  }

  pure def instanceOf(runId: str): str =
    if (runId == "r1") "inst1" else "inst2"

  pure def leaseExpiry(r: Run): int = LeaseTtl
  pure def leaseDeadline(r: Run): int = LeaseTtl + TerminalGrace

  pure def windowOf(r: Run, now: int): str =
    if (r.generation == 0) "none"
    else if (now <= leaseExpiry(r)) "live"
    else if (now <= leaseDeadline(r)) "grace"
    else "after_grace"

  pure def bodyDigest(tid: str, state: str): str =
    if (state == "ok") "d1" else "d2"

  pure def claimFor(runId: str, generation: int): str =
    if (runId == "r1") (
      if (generation == 1) "c1a" else if (generation == 2) "c1b" else "c1c"
    ) else (
      if (generation == 1) "c2a" else if (generation == 2) "c2b" else "c2c"
    )

  pure def tokenFor(runId: str, generation: int): str =
    if (runId == "r1") (
      if (generation == 1) "t1a" else if (generation == 2) "t1b" else "t1c"
    ) else (
      if (generation == 1) "t2a" else if (generation == 2) "t2b" else "t2c"
    )

  pure def currentFence(runId: str, r: Run): Fence = {
    runId: runId,
    generation: r.generation,
    claimId: claimFor(runId, r.generation),
    runtimeEpoch: r.runtimeEpoch,
    leaseToken: tokenFor(runId, r.generation),
    instanceId: instanceOf(runId),
  }

  pure def faultedFence(runId: str, r: Run, fault: str): Fence = {
    val base = currentFence(runId, r)
    if (fault == "generation") { ...base, generation: if (r.generation > 1) r.generation - 1 else r.generation + 1 }
    else if (fault == "claim") { ...base, claimId: "wrong-claim" }
    else if (fault == "token") { ...base, leaseToken: "wrong-token" }
    else if (fault == "runtime_epoch") { ...base, runtimeEpoch: if (r.runtimeEpoch == 0) 1 else 0 }
    else if (fault == "instance") { ...base, instanceId: if (instanceOf(runId) == "inst1") "inst2" else "inst1" }
    else if (fault == "run") { ...base, runId: if (runId == "r1") "r2" else "r1" }
    else base
  }

  pure def makeCredential(runId: str, r: Run, kind: str): Credential =
    if (kind == "run_token") { kind: "run_token", subject: runId }
    else { kind: "instance_token", subject: instanceOf(runId) }

  pure def fullFenceMatch(runId: str, r: Run, f: Fence): bool =
    f.runId == runId and f.generation == r.generation and f.claimId == claimFor(runId, r.generation) and
    f.runtimeEpoch == r.runtimeEpoch and f.leaseToken == tokenFor(runId, r.generation) and f.instanceId == instanceOf(runId)

  // mutant:superseded-generation
  // mutant:superseded-runtime-epoch
  pure def generationEpochMatches(f: Fence, r: Run): bool =
    f.generation == r.generation and f.runtimeEpoch == r.runtimeEpoch

  // mutant:fence-match
  pure def fenceTupleAllows(runId: str, r: Run, f: Fence): bool =
    f.runId == runId and f.claimId == claimFor(runId, r.generation) and f.leaseToken == tokenFor(runId, r.generation) and
    f.instanceId == instanceOf(runId) and generationEpochMatches(f, r)

  pure def fenceError(runId: str, r: Run, f: Fence): str =
    if (f.runId != runId or f.generation != r.generation or f.claimId != claimFor(runId, r.generation) or f.runtimeEpoch != r.runtimeEpoch)
      "ownership_lost"
    else "unauthorized"

  // mutant:max-attempts
  pure def maxAttemptsAllows(r: Run): bool = r.generation < MaxGeneration

  // mutant:live-lease
  pure def liveLeaseAllows(r: Run, now: int): bool =
    now <= leaseExpiry(r)

  // mutant:terminal-window
  // mutant:grace-new-work
  pure def terminalWindowAllows(r: Run, now: int): bool =
    now <= leaseDeadline(r)

  // mutant:exact-replay
  // mutant:body-conflict
  pure def replayBodyMatches(r: Run, digest: str): bool =
    r.terminalBodyDigest == digest

  // mutant:second-terminal
  pure def distinctTerminalBlocks(r: Run): bool =
    r.terminalTransitionId != ""

  pure def credentialIsRevoked(runId: str, r: Run, cred: Credential, revokedInstances: Set[str]): bool =
    (cred.kind == "instance_token" and revokedInstances.contains(cred.subject)) or
    revokedInstances.contains(instanceOf(runId))

  // mutant:revoked-credential
  pure def revocationBlocks(runId: str, r: Run, cred: Credential, revokedInstances: Set[str]): bool =
    credentialIsRevoked(runId, r, cred, revokedInstances)

  pure def credentialOwnsRun(runId: str, r: Run, cred: Credential): bool =
    (cred.kind == "run_token" and cred.subject == runId) or
    (cred.kind == "instance_token" and cred.subject == instanceOf(runId))

  pure def rejectedDecision(r: Run, error: str, violations: Set[str]): Decision = {
    outcome: "rejected",
    error: error,
    runAfter: r,
    changed: false,
    violations: violations,
  }

  pure def progressFlags(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    changed: bool,
    revokedInstances: Set[str],
  ): Set[str] =
    if (not(changed)) Set()
    else Set()
      .union(if (not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired") else Set())
      .union(if (now > leaseDeadline(before)) Set("grace_new_work") else Set())
      .union(if (credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())

  pure def progressDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    revokedInstances: Set[str],
  ): Decision = {
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred)) or cred.kind != "run_token") "unauthorized"
      else if (not(fenceTupleAllows(runId, before, fence))) fenceError(runId, before, fence)
      else ""
    if (reject != "")
      rejectedDecision(before, reject, progressFlags(runId, before, fence, cred, now, false, revokedInstances))
    else if (before.phase == Settled)
      rejectedDecision(before, "terminal_already_settled", progressFlags(runId, before, fence, cred, now, false, revokedInstances))
    else if (before.phase != Active)
      rejectedDecision(before, "ownership_lost", progressFlags(runId, before, fence, cred, now, false, revokedInstances))
    else if (not(liveLeaseAllows(before, now)))
      rejectedDecision(before, "lease_expired", progressFlags(runId, before, fence, cred, now, false, revokedInstances))
    else if (before.progressed)
      rejectedDecision(before, "progress_cap", progressFlags(runId, before, fence, cred, now, false, revokedInstances))
    else {
      val after = { ...before, progressed: true }
      {
        outcome: "accepted",
        error: "",
        runAfter: after,
        changed: true,
        violations: progressFlags(runId, before, fence, cred, now, true, revokedInstances),
      }
    }
  }

  pure def terminalFlags(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    outcome: str,
    changed: bool,
    revokedInstances: Set[str],
  ): Set[str] = {
    val authorized =
      credentialOwnsRun(runId, before, cred) and
      not(credentialIsRevoked(runId, before, cred, revokedInstances)) and
      fullFenceMatch(runId, before, fence)
    val exactStored = before.terminalTransitionId == tid and before.terminalBodyDigest == digest
    val bodyDiffers = before.terminalTransitionId == tid and before.terminalBodyDigest != digest
    val secondDistinct = before.terminalTransitionId != "" and before.terminalTransitionId != tid
    Set()
      .union(if (changed and not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (changed and (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch)) Set("superseded") else Set())
      .union(if (changed and now > leaseDeadline(before)) Set("terminal_before_grace") else Set())
      .union(if (changed and now > leaseDeadline(before)) Set("grace_new_work") else Set())
      .union(if ((changed or outcome == "replayed") and credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())
      .union(if (authorized and exactStored and outcome != "replayed") Set("exact_replay") else Set())
      .union(if (authorized and bodyDiffers and outcome != "idempotency_conflict") Set("body_conflict") else Set())
      .union(if (authorized and secondDistinct and changed) Set("second_terminal") else Set())
  }

  pure def acceptedTerminal(before: Run, tid: str, digest: str): Run =
    {
      ...before,
      phase: Settled,
      terminalTransitionId: tid,
      terminalBodyDigest: digest,
    }

  pure def terminalDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    revokedInstances: Set[str],
  ): Decision = {
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred))) "unauthorized"
      else if (not(fenceTupleAllows(runId, before, fence))) fenceError(runId, before, fence)
      else ""
    if (reject != "")
      rejectedDecision(before, reject, terminalFlags(runId, before, fence, cred, tid, digest, now, "rejected", false, revokedInstances))
    else if (before.terminalTransitionId != "")
      if (before.terminalTransitionId == tid)
        if (replayBodyMatches(before, digest)) {
          outcome: "replayed",
          error: "",
          runAfter: before,
          changed: false,
          violations: terminalFlags(runId, before, fence, cred, tid, digest, now, "replayed", false, revokedInstances),
        }
        else {
          outcome: "rejected",
          error: "idempotency_conflict",
          runAfter: before,
          changed: false,
          violations: terminalFlags(runId, before, fence, cred, tid, digest, now, "idempotency_conflict", false, revokedInstances),
        }
      else if (distinctTerminalBlocks(before))
        rejectedDecision(before, "terminal_already_settled", terminalFlags(runId, before, fence, cred, tid, digest, now, "rejected", false, revokedInstances))
      else {
        val after = acceptedTerminal(before, tid, digest)
        {
          outcome: "accepted",
          error: "",
          runAfter: after,
          changed: true,
          violations: terminalFlags(runId, before, fence, cred, tid, digest, now, "accepted", true, revokedInstances),
        }
      }
    else if (before.phase != Active)
      rejectedDecision(before, "ownership_lost", terminalFlags(runId, before, fence, cred, tid, digest, now, "rejected", false, revokedInstances))
    else if (not(terminalWindowAllows(before, now)))
      rejectedDecision(before, "terminal_grace_expired", terminalFlags(runId, before, fence, cred, tid, digest, now, "rejected", false, revokedInstances))
    else {
      val after = acceptedTerminal(before, tid, digest)
      {
        outcome: "accepted",
        error: "",
        runAfter: after,
        changed: true,
        violations: terminalFlags(runId, before, fence, cred, tid, digest, now, "accepted", true, revokedInstances),
      }
    }
  }

  pure def removeAt(msgs: List[Request], idx: int): List[Request] =
    if (idx == 0) msgs.tail()
    else if (idx == msgs.length() - 1) msgs.slice(0, idx)
    else msgs.slice(0, idx).concat(msgs.slice(idx + 1, msgs.length()))

  var clock: int
  var runs: str -> Run
  var mailbox: List[Request]
  var revokedInstances: Set[str]
  var restartedInstances: Set[str]
  var violations: Set[str]

  action init: bool = all {
    clock' = 0,
    runs' = Map("r1" -> pendingRun, "r2" -> pendingRun),
    mailbox' = List(),
    revokedInstances' = Set(),
    restartedInstances' = Set(),
    violations' = Set(),
  }

  action admit_next_for(runId: str): bool = {
    val before = runs.get(runId)
    val inst = instanceOf(runId)
    val nextGen = before.generation + 1
    val epoch = if (restartedInstances.contains(inst)) 1 else 0
    val after = {
      ...before,
      phase: Active,
      generation: nextGen,
      runtimeEpoch: epoch,
      progressed: false,
      terminalTransitionId: "",
      terminalBodyDigest: "",
    }
    all {
      before.phase == Pending,
      before.generation < MaxGeneration + 1,
      clock == 0,
      maxAttemptsAllows(before),
      clock' = clock,
      runs' = runs.set(runId, after),
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
    }
  }

  action admit_next: bool = {
    nondet runId = oneOf(RunIds)
    all { admit_next_for(runId) }
  }

  action crash_requeue_for(runId: str): bool = {
    val before = runs.get(runId)
    all {
      before.phase == Active,
      clock' = clock,
      runs' = runs.set(runId, { ...before, phase: Pending }),
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
    }
  }

  action crash_requeue: bool = {
    nondet runId = oneOf(RunIds)
    all { crash_requeue_for(runId) }
  }

  action advance_clock_for(tick: int): bool = all {
    tick > clock,
    clock' = tick,
    runs' = runs,
    mailbox' = mailbox,
    revokedInstances' = revokedInstances,
    restartedInstances' = restartedInstances,
    violations' = violations,
  }

  action advance_clock: bool = {
    nondet tick = oneOf(ClockTicks)
    all { advance_clock_for(tick) }
  }

  action daemon_restart_for(inst: str): bool = all {
    not(restartedInstances.contains(inst)),
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    revokedInstances' = revokedInstances,
    restartedInstances' = restartedInstances.union(Set(inst)),
    violations' = violations,
  }

  action daemon_restart: bool = {
    nondet inst = oneOf(Instances)
    all { daemon_restart_for(inst) }
  }

  action revoke_instance_for(inst: str): bool = all {
    not(revokedInstances.contains(inst)),
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    revokedInstances' = revokedInstances.union(Set(inst)),
    restartedInstances' = restartedInstances,
    violations' = violations,
  }

  action revoke_instance: bool = {
    nondet inst = oneOf(Instances)
    all { revoke_instance_for(inst) }
  }

  action attempt_progress_valid_for(runId: str, credKind: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val res = progressDecision(runId, before, fence, cred, clock, revokedInstances)
    all {
      clock' = clock,
      runs' = if (res.changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_progress_valid: bool = {
    nondet runId = oneOf(RunIds)
    nondet credKind = oneOf(CredentialKinds)
    all { attempt_progress_valid_for(runId, credKind) }
  }

  action attempt_progress_fault_for(runId: str, fault: str): bool = {
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val res = progressDecision(runId, before, fence, cred, clock, revokedInstances)
    all {
      clock' = clock,
      runs' = if (res.changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_progress_fault: bool = {
    nondet runId = oneOf(RunIds)
    nondet fault = oneOf(FenceFaults)
    all { attempt_progress_fault_for(runId, fault) }
  }

  action attempt_terminal_valid_for(runId: str, credKind: str, tid: str, bodyState: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val digest = bodyDigest(tid, bodyState)
    val res = terminalDecision(runId, before, fence, cred, tid, digest, clock, revokedInstances)
    all {
      clock' = clock,
      runs' = if (res.changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_terminal_valid: bool = {
    nondet runId = oneOf(RunIds)
    nondet credKind = oneOf(CredentialKinds)
    nondet tid = oneOf(TerminalIds)
    nondet bodyState = oneOf(BodyStates)
    all { attempt_terminal_valid_for(runId, credKind, tid, bodyState) }
  }

  action attempt_terminal_fault_for(runId: str, fault: str): bool = {
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val digest = bodyDigest("t1", "ok")
    val res = terminalDecision(runId, before, fence, cred, "t1", digest, clock, revokedInstances)
    all {
      clock' = clock,
      runs' = if (res.changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_terminal_fault: bool = {
    nondet runId = oneOf(RunIds)
    nondet fault = oneOf(FenceFaults)
    all { attempt_terminal_fault_for(runId, fault) }
  }

  action send_message_for(msgKind: str): bool = {
    val before = runs.get("r1")
    all {
      before.phase == Active,
      before.generation == 1,
      mailbox.length() < MaxMailbox,
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox.append({ kind: msgKind }),
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
    }
  }

  action send_message: bool = {
    nondet msgKind = oneOf(MessageKinds)
    all { send_message_for(msgKind) }
  }

  action duplicate_message_for(idx: int): bool = {
    val req = if (idx < mailbox.length()) mailbox.nth(idx) else { kind: "" }
    all {
      idx < mailbox.length(),
      mailbox.length() < MaxMailbox,
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox.append(req),
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
    }
  }

  action duplicate_message: bool = {
    nondet idx = oneOf(Set(0, 1))
    all { duplicate_message_for(idx) }
  }

  action drop_message_for(idx: int): bool = {
    val remaining = if (idx < mailbox.length()) removeAt(mailbox, idx) else mailbox
    all {
      idx < mailbox.length(),
      clock' = clock,
      runs' = runs,
      mailbox' = remaining,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
    }
  }

  action drop_message: bool = {
    nondet idx = oneOf(Set(0, 1))
    all { drop_message_for(idx) }
  }

  action deliver_message_for(idx: int): bool = {
    val inBounds = idx < mailbox.length()
    val req = if (inBounds) mailbox.nth(idx) else { kind: "" }
    val before = runs.get("r1")
    val fence = {
      runId: "r1",
      generation: 1,
      claimId: claimFor("r1", 1),
      runtimeEpoch: before.runtimeEpoch,
      leaseToken: tokenFor("r1", 1),
      instanceId: instanceOf("r1"),
    }
    val cred = { kind: "run_token", subject: "r1" }
    val res =
      if (req.kind == "terminal")
        terminalDecision("r1", before, fence, cred, "t1", bodyDigest("t1", "ok"), clock, revokedInstances)
      else
        progressDecision("r1", before, fence, cred, clock, revokedInstances)
    all {
      inBounds,
      req.kind == "progress" or req.kind == "terminal",
      clock' = clock,
      runs' = if (res.changed and inBounds) runs.set("r1", res.runAfter) else runs,
      mailbox' = if (inBounds) removeAt(mailbox, idx) else mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations.union(res.violations),
    }
  }

  action deliver_message: bool = {
    nondet idx = oneOf(Set(0, 1))
    all { deliver_message_for(idx) }
  }

  action wait_at_bound: bool = all {
    clock == MaxClock,
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    revokedInstances' = revokedInstances,
    restartedInstances' = restartedInstances,
    violations' = violations,
  }

  action step: bool = any {
    admit_next,
    crash_requeue,
    advance_clock,
    daemon_restart,
    revoke_instance,
    attempt_progress_valid,
    attempt_progress_fault,
    attempt_terminal_valid,
    attempt_terminal_fault,
    send_message,
    duplicate_message,
    drop_message,
    deliver_message,
    wait_at_bound,
  }

  invariant InvFenceMatch = not(violations.contains("fence_match"))
  invariant InvSupersededNeverMutates = not(violations.contains("superseded"))
  invariant InvPhysicalAttemptsBounded = RunIds.forall(r => runs.get(r).generation <= MaxGeneration)
  invariant InvNonTerminalLiveLease = not(violations.contains("non_terminal_expired"))
  invariant InvTerminalBeforeGrace = not(violations.contains("terminal_before_grace"))
  invariant InvExactReplayStored = not(violations.contains("exact_replay"))
  invariant InvBodyConflict = not(violations.contains("body_conflict"))
  invariant InvSecondTerminalSettled = not(violations.contains("second_terminal"))
  invariant InvRevokedNeverMutates = not(violations.contains("revoked"))
  invariant InvGraceNeverNewWork = not(violations.contains("grace_new_work"))

  action hold: bool = all {
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    revokedInstances' = revokedInstances,
    restartedInstances' = restartedInstances,
    violations' = violations,
  }

  run admitProgressSettleTest = {
    init
      .then(admit_next_for("r1"))
      .then(attempt_progress_valid_for("r1", "run_token"))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(all {
        assert(runs.get("r1").phase == Settled),
        assert(runs.get("r1").terminalTransitionId == "t1"),
        assert(runs.get("r1").terminalBodyDigest == "d1"),
        assert(runs.get("r1").progressed),
        assert(violations == Set()),
        hold,
      })
  }

  run exactReplayAndConflictTest = {
    init
      .then(admit_next_for("r1"))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "fail"))
      .then(all {
        assert(runs.get("r1").phase == Settled),
        assert(runs.get("r1").terminalBodyDigest == "d1"),
        assert(violations == Set()),
        hold,
      })
  }

  run generationRetryAndSupersededTest = {
    init
      .then(admit_next_for("r1"))
      .then(crash_requeue_for("r1"))
      .then(admit_next_for("r1"))
      .then(attempt_progress_fault_for("r1", "generation"))
      .then(all {
        assert(runs.get("r1").generation == 2),
        assert(not(runs.get("r1").progressed)),
        assert(violations == Set()),
        hold,
      })
  }

  run graceWindowTest = {
    init
      .then(admit_next_for("r1"))
      .then(advance_clock_for(11))
      .then(attempt_terminal_valid_for("r1", "instance_token", "t1", "ok"))
      .then(all {
        assert(runs.get("r1").phase == Settled),
        assert(windowOf(runs.get("r1"), clock) == "grace"),
        assert(violations == Set()),
        hold,
      })
  }

  run terminalGraceExpiredTest = {
    init
      .then(admit_next_for("r1"))
      .then(advance_clock_for(19))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(all {
        assert(runs.get("r1").phase == Active),
        assert(windowOf(runs.get("r1"), clock) == "after_grace"),
        assert(violations == Set()),
        hold,
      })
  }

  run revocationBlocksTest = {
    init
      .then(admit_next_for("r1"))
      .then(revoke_instance_for("inst1"))
      .then(attempt_progress_valid_for("r1", "run_token"))
      .then(all {
        assert(not(runs.get("r1").progressed)),
        assert(violations == Set()),
        hold,
      })
  }

  run daemonRestartEpochTest = {
    init
      .then(daemon_restart_for("inst1"))
      .then(admit_next_for("r1"))
      .then(all {
        assert(runs.get("r1").runtimeEpoch == 1),
        assert(violations == Set()),
        hold,
      })
  }
}
