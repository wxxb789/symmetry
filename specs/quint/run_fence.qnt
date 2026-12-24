module run_fence {
  // Bounded Run Fence safety model for Goal 0033a. Time is minutes; the lease TTL is
  // 10 minutes and the late-terminal grace window is lease_expires_at + 8 minutes.
  // Two instances and requests, bounded clock, and at most two in-flight daemon messages.
  // Each request is admitted once in this seam; expiry never reopens it.
  pure val Instances: Set[str] = Set("inst1", "inst2")
  pure val RunIds: Set[str] = Set("r1", "r2")
  pure val LeaseTtl: int = 10
  pure val TerminalGrace: int = 8
  pure val MaxClock: int = 30
  pure val MaxMailbox: int = 2
  // Either initial admission tick keeps the lease and grace boundaries inside MaxClock.
  pure val AdmissionTicks: Set[int] = Set(0, 11)
  pure val ClockTicks: Set[int] = Set(10, 11, 18, 19, 21, 22, 29, 30)
  pure val TerminalIds: Set[str] = Set("t1", "t2")
  pure val BodyStates: Set[str] = Set("ok", "fail")
  pure val CredentialKinds: Set[str] = Set("run_token", "instance_token")
  pure val FenceFaults: Set[str] = Set("generation", "claim", "token", "runtime_epoch", "instance", "run")
  pure val MessageKinds: Set[str] = Set("progress", "terminal")

  // The core step advances to the next boundary tick so TLC discovers every clock
  // state without redundant jump edges; advance_clock_for keeps direct jumps for tests.
  pure def nextClockTick(now: int): int =
    if (now < 10) 10
    else if (now < 11) 11
    else if (now < 18) 18
    else if (now < 19) 19
    else if (now < 21) 21
    else if (now < 22) 22
    else if (now < 29) 29
    else if (now < 30) 30
    else now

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
    leaseExpiresAt: int,
    progressed: bool,
    terminalTransitionId: str,
    terminalBodyDigest: str,
  }

  type Request = {
    runId: str,
    kind: str,
    fence: Fence,
    tid: str,
    body: str,
    credential: Credential,
  }

  type Decision = {
    outcome: str,
    error: str,
    runAfter: Run,
    storedBody: str,
    violations: Set[str],
  }

  pure def pendingRun: Run = {
    phase: Pending,
    generation: 0,
    runtimeEpoch: 0,
    leaseExpiresAt: 0,
    progressed: false,
    terminalTransitionId: "",
    terminalBodyDigest: "",
  }

  pure val emptyFence: Fence = {
    runId: "",
    generation: 0,
    claimId: "",
    runtimeEpoch: 0,
    leaseToken: "",
    instanceId: "",
  }

  pure val emptyCredential: Credential = { kind: "", subject: "" }

  pure val emptyRequest: Request = {
    runId: "r1",
    kind: "",
    fence: emptyFence,
    tid: "",
    body: "",
    credential: emptyCredential,
  }

  pure def instanceOf(runId: str): str =
    if (runId == "r1") "inst1" else "inst2"

  pure def leaseExpiry(r: Run): int = r.leaseExpiresAt
  pure def leaseDeadline(r: Run): int = r.leaseExpiresAt + TerminalGrace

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

  // A daemon can send newly minted run-token requests only while it retains the token.
  // This is not a server check: requests already in flight retain their credential.
  // mutant:restart-run-token
  pure def localRunTokenAvailable(runId: str, lost: Set[str]): bool = not(lost.contains(runId))

  pure def localSendFlags(runId: str, cred: Credential, lost: Set[str]): Set[str] =
    if (cred.kind == "run_token" and lost.contains(runId)) Set("lost_run_token") else Set()

  pure def fenceError(runId: str, r: Run, f: Fence): str =
    if (f.runId != runId or f.generation != r.generation or f.claimId != claimFor(runId, r.generation) or f.runtimeEpoch != r.runtimeEpoch)
      "ownership_lost"
    else "unauthorized"

  // mutant:lease-expiry-readmission
  pure def admissionPhaseAllows(r: Run, now: int): bool = r.phase == Pending

  // mutant:live-lease
  pure def liveLeaseAllows(r: Run, now: int): bool =
    now <= leaseExpiry(r)

  // mutant:terminal-window
  pure def terminalWindowAllows(r: Run, now: int): bool =
    now <= leaseDeadline(r)

  // mutant:grace-new-work
  pure def graceNewWorkAllows(r: Run, now: int): bool =
    now <= leaseExpiry(r)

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

  pure def admissionTickAllows(now: int): bool =
    AdmissionTicks.contains(now)

  pure def rejectedRaw(r: Run, error: str): Decision = {
    outcome: "rejected",
    error: error,
    runAfter: r,
    storedBody: "",
    violations: Set(),
  }

  pure def acceptedRaw(after: Run): Decision = {
    outcome: "accepted",
    error: "",
    runAfter: after,
    storedBody: "",
    violations: Set(),
  }

  pure def replayedRaw(r: Run, storedBody: str): Decision = {
    outcome: "replayed",
    error: "",
    runAfter: r,
    storedBody: storedBody,
    violations: Set(),
  }

  pure def withViolations(res: Decision, flags: Set[str]): Decision = {
    ...res,
    violations: flags,
  }

  pure def progressFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    now: int,
    revokedInstances: Set[str],
  ): Set[str] = {
    val changed = res.runAfter != before
    if (not(changed)) Set()
    else Set()
      .union(if (not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired") else Set())
      .union(if (credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())
  }

  pure def terminalFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    revokedInstances: Set[str],
  ): Set[str] = {
    val changed = res.runAfter != before
    val authorized =
      credentialOwnsRun(runId, before, cred) and
      not(credentialIsRevoked(runId, before, cred, revokedInstances)) and
      fullFenceMatch(runId, before, fence)
    val exactStored = before.terminalTransitionId == tid and before.terminalBodyDigest == digest
    val bodyDiffers = before.terminalTransitionId == tid and before.terminalBodyDigest != digest
    val secondDistinct = before.terminalTransitionId != "" and before.terminalTransitionId != tid
    val revoked = credentialIsRevoked(runId, before, cred, revokedInstances)
    Set()
      .union(if (changed and not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (changed and (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch)) Set("superseded") else Set())
      .union(if (changed and now > leaseDeadline(before)) Set("terminal_before_grace") else Set())
      .union(if ((changed or res.outcome == "replayed") and revoked) Set("revoked") else Set())
      .union(if (res.outcome == "replayed" and (not(authorized) or not(exactStored) or res.storedBody != before.terminalBodyDigest or changed)) Set("exact_replay") else Set())
      .union(if (authorized and exactStored and (res.outcome != "replayed" or res.storedBody != before.terminalBodyDigest)) Set("exact_replay") else Set())
      .union(if (authorized and bodyDiffers and (res.error != "idempotency_conflict" or res.outcome != "rejected" or changed)) Set("body_conflict") else Set())
      .union(if (authorized and secondDistinct and (res.error != "terminal_already_settled" or res.outcome != "rejected" or changed)) Set("second_terminal") else Set())
  }

  pure def newWorkFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    now: int,
    revokedInstances: Set[str],
  ): Set[str] = {
    val changed = res.runAfter != before
    if (not(changed)) Set()
    else Set()
      .union(if (not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired") else Set())
      .union(if (now > leaseDeadline(before)) Set("grace_new_work") else Set())
      .union(if (credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())
  }

  // First settlement uses canonical (t1, ok); t2 and fail remain available for the
  // distinct-second-terminal and body-conflict branches, keeping the TLC state space tight.
  // Settlement clears the live effect flag, which no post-settlement rule can observe.
  pure def acceptedTerminal(before: Run, tid: str, digest: str): Run =
    {
      ...before,
      phase: Settled,
      progressed: false,
      terminalTransitionId: tid,
      terminalBodyDigest: digest,
    }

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
    val raw =
      if (reject != "") rejectedRaw(before, reject)
      else if (before.phase == Settled) rejectedRaw(before, "terminal_already_settled")
      else if (before.phase != Active) rejectedRaw(before, "ownership_lost")
      else if (not(liveLeaseAllows(before, now))) rejectedRaw(before, "lease_expired")
      else if (before.progressed) rejectedRaw(before, "progress_cap")
      else acceptedRaw({ ...before, progressed: true })
    withViolations(raw, progressFlags(runId, before, raw, fence, cred, now, revokedInstances))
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
    val raw =
      if (reject != "") rejectedRaw(before, reject)
      else if (before.terminalTransitionId != "")
        if (before.terminalTransitionId == tid)
          if (replayBodyMatches(before, digest)) replayedRaw(before, before.terminalBodyDigest)
          else rejectedRaw(before, "idempotency_conflict")
        else if (distinctTerminalBlocks(before)) rejectedRaw(before, "terminal_already_settled")
        else acceptedRaw(acceptedTerminal(before, tid, digest))
      else if (before.phase != Active) rejectedRaw(before, "ownership_lost")
      else if (not(terminalWindowAllows(before, now))) rejectedRaw(before, "terminal_grace_expired")
      else acceptedRaw(acceptedTerminal(before, tid, digest))
    withViolations(raw, terminalFlags(runId, before, raw, fence, cred, tid, digest, now, revokedInstances))
  }

  pure def newWorkDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    revokedInstances: Set[str],
  ): Decision = {
    // New work is a distinct guarded action (graceNewWorkAllows) sharing the single
    // effect flag with live-lease progress so the two rules stay separate yet bounded.
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred)) or cred.kind != "run_token") "unauthorized"
      else if (not(fenceTupleAllows(runId, before, fence))) fenceError(runId, before, fence)
      else ""
    val raw =
      if (reject != "") rejectedRaw(before, reject)
      else if (before.phase != Active) rejectedRaw(before, "ownership_lost")
      else if (not(graceNewWorkAllows(before, now))) rejectedRaw(before, "lease_expired")
      else if (before.progressed) rejectedRaw(before, "work_cap")
      else acceptedRaw({ ...before, progressed: true })
    withViolations(raw, newWorkFlags(runId, before, raw, fence, cred, now, revokedInstances))
  }

  pure def removeAt(msgs: List[Request], idx: int): List[Request] =
    if (idx == 0) msgs.tail()
    else if (idx == msgs.length() - 1) msgs.slice(0, idx)
    else msgs.slice(0, idx).concat(msgs.slice(idx + 1, msgs.length()))

  var clock: int
  var runs: str -> Run
  var mailbox: List[Request]
  var lostRunTokens: Set[str]
  var stoppedTrees: Set[str]
  var revokedInstances: Set[str]
  var violations: Set[str]

  action init: bool = all {
    clock' = 0,
    runs' = Map("r1" -> pendingRun, "r2" -> pendingRun),
    mailbox' = List(),
    lostRunTokens' = Set(),
    stoppedTrees' = Set(),
    revokedInstances' = Set(),
    violations' = Set(),
  }

  action admit_next_for(runId: str): bool = {
    val before = runs.get(runId)
    val nextGen = before.generation + 1
    val after = {
      ...before,
      phase: Active,
      generation: nextGen,
      runtimeEpoch: 0,
      leaseExpiresAt: clock + LeaseTtl,
      progressed: false,
      terminalTransitionId: "",
      terminalBodyDigest: "",
      }
    all {
      admissionPhaseAllows(before, clock),
      admissionTickAllows(clock),
      clock' = clock,
      runs' = runs.set(runId, after),
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations,
    }
  }

  action admit_next: bool = {
    nondet runId = oneOf(RunIds)
    all { admit_next_for(runId) }
  }

  action advance_clock_for(tick: int): bool = all {
    tick > clock,
    clock' = tick,
    runs' = runs,
    mailbox' = mailbox,
    lostRunTokens' = lostRunTokens,
    stoppedTrees' = stoppedTrees,
    revokedInstances' = revokedInstances,
    violations' = violations,
  }

  action advance_clock: bool = {
    advance_clock_for(nextClockTick(clock))
  }

  // Restart forgets the daemon's in-memory credentials, but cannot change any
  // server lease or request. Windows Job Object close and orderly POSIX cleanup
  // stop the tree; an abrupt POSIX crash does not itself prove that stop.
  action daemon_restart_for(inst: str, osStopped: bool): bool = {
    val admitted = RunIds.filter(id => instanceOf(id) == inst and runs.get(id).phase != Pending)
    val active = admitted.filter(id => runs.get(id).phase == Active)
    all {
      admitted.exists(id => not(lostRunTokens.contains(id))),
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens.union(admitted),
      stoppedTrees' = if (osStopped) stoppedTrees.union(active) else stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations,
    }
  }

  action daemon_restart: bool = {
    nondet inst = oneOf(Instances)
    nondet osStopped = oneOf(Set(true, false))
    all { daemon_restart_for(inst, osStopped) }
  }

  action revoke_instance_for(inst: str): bool = all {
    not(revokedInstances.contains(inst)),
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    lostRunTokens' = lostRunTokens,
    stoppedTrees' = stoppedTrees,
    revokedInstances' = revokedInstances.union(Set(inst)),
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
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      cred.kind != "run_token" or localRunTokenAvailable(runId, lostRunTokens),
      clock' = clock,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(res.violations).union(localSendFlags(runId, cred, lostRunTokens)),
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
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      cred.kind != "run_token" or localRunTokenAvailable(runId, lostRunTokens),
      clock' = clock,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(res.violations).union(localSendFlags(runId, cred, lostRunTokens)),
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
    val changed = res.runAfter != before
    all {
      before.phase != Pending,
      cred.kind != "run_token" or localRunTokenAvailable(runId, lostRunTokens),
      before.terminalTransitionId != "" or (tid == "t1" and bodyState == "ok"),
      clock' = clock,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(res.violations).union(localSendFlags(runId, cred, lostRunTokens)),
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
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      cred.kind != "run_token" or localRunTokenAvailable(runId, lostRunTokens),
      clock' = clock,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(res.violations).union(localSendFlags(runId, cred, lostRunTokens)),
    }
  }

  action attempt_terminal_fault: bool = {
    nondet runId = oneOf(RunIds)
    nondet fault = oneOf(FenceFaults)
    all { attempt_terminal_fault_for(runId, fault) }
  }

  action authorize_new_work_for(runId: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, "run_token")
    val res = newWorkDecision(runId, before, fence, cred, clock, revokedInstances)
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      cred.kind != "run_token" or localRunTokenAvailable(runId, lostRunTokens),
      clock' = clock,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      mailbox' = mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(res.violations).union(localSendFlags(runId, cred, lostRunTokens)),
    }
  }

  action authorize_new_work: bool = {
    nondet runId = oneOf(RunIds)
    all { authorize_new_work_for(runId) }
  }

  action send_message_for(msgKind: str): bool = {
    val before = runs.get("r1")
    val fence = currentFence("r1", before)
    val cred = makeCredential("r1", before, "run_token")
    all {
      before.phase == Active,
      localRunTokenAvailable("r1", lostRunTokens),
      mailbox.length() < MaxMailbox,
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox.append({
        runId: "r1",
        kind: msgKind,
        fence: fence,
        tid: "t1",
        body: bodyDigest("t1", "ok"),
        credential: cred,
      }),
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations.union(localSendFlags("r1", cred, lostRunTokens)),
    }
  }

  action send_message: bool = {
    nondet msgKind = oneOf(MessageKinds)
    all { send_message_for(msgKind) }
  }

  action duplicate_message_for(idx: int): bool = {
    val req = if (idx < mailbox.length()) mailbox.nth(idx) else emptyRequest
    all {
      idx < mailbox.length(),
      mailbox.length() < MaxMailbox,
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox.append(req),
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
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
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
      violations' = violations,
    }
  }

  action drop_message: bool = {
    nondet idx = oneOf(Set(0, 1))
    all { drop_message_for(idx) }
  }

  action deliver_message_for(idx: int): bool = {
    val inBounds = idx < mailbox.length()
    val req = if (inBounds) mailbox.nth(idx) else emptyRequest
    val before = runs.get(req.runId)
    val res =
      if (req.kind == "terminal")
        terminalDecision(req.runId, before, req.fence, req.credential, req.tid, req.body, clock, revokedInstances)
      else
        progressDecision(req.runId, before, req.fence, req.credential, clock, revokedInstances)
    val changed = res.runAfter != before
    all {
      inBounds,
      req.kind == "progress" or req.kind == "terminal",
      clock' = clock,
      runs' = if (changed) runs.set(req.runId, res.runAfter) else runs,
      mailbox' = if (inBounds) removeAt(mailbox, idx) else mailbox,
      lostRunTokens' = lostRunTokens,
      stoppedTrees' = stoppedTrees,
      revokedInstances' = revokedInstances,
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
    lostRunTokens' = lostRunTokens,
    stoppedTrees' = stoppedTrees,
    revokedInstances' = revokedInstances,
    violations' = violations,
  }

  action step: bool = any {
    admit_next,
    advance_clock,
    daemon_restart,
    revoke_instance,
    attempt_progress_valid,
    attempt_progress_fault,
    attempt_terminal_valid,
    attempt_terminal_fault,
    authorize_new_work,
    send_message,
    duplicate_message,
    drop_message,
    deliver_message,
    wait_at_bound,
  }

  invariant InvFenceMatch = not(violations.contains("fence_match"))
  invariant InvSupersededNeverMutates = not(violations.contains("superseded"))
  invariant InvNoReadmission = RunIds.forall(r => runs.get(r).generation <= 1)
  invariant InvLostTokenNotSent = not(violations.contains("lost_run_token"))
  invariant InvNonTerminalLiveLease = not(violations.contains("non_terminal_expired"))
  invariant InvTerminalBeforeGrace = not(violations.contains("terminal_before_grace"))
  invariant InvExactReplayStored = not(violations.contains("exact_replay"))
  invariant InvBodyConflict = not(violations.contains("body_conflict"))
  invariant InvSecondTerminalSettled = not(violations.contains("second_terminal"))
  invariant InvRevokedNeverMutates = not(violations.contains("revoked"))
  invariant InvGraceNeverNewWork = not(violations.contains("grace_new_work"))

  // Even after a confirmed OS stop, Control can retain an active run indefinitely
  // when there is no persisted terminal to replay. Require the bound and an elapsed
  // grace window so the counterexample is not merely stopping time at expiry.
  val StuckRunning: bool = clock == MaxClock and RunIds.exists(id =>
    runs.get(id).phase == Active and stoppedTrees.contains(id) and clock > leaseDeadline(runs.get(id)))

  // Expected to fail: Control has no automatic recovery for this outcome.
  temporal EventuallyClearsStoppedRun = always(StuckRunning implies eventually(not(StuckRunning)))

  action hold: bool = all {
    clock' = clock,
    runs' = runs,
    mailbox' = mailbox,
    lostRunTokens' = lostRunTokens,
    stoppedTrees' = stoppedTrees,
    revokedInstances' = revokedInstances,
    violations' = violations,
  }

  run admitProgressSettleTest = {
    init
      .then(admit_next_for("r1"))
      .then(attempt_progress_valid_for("r1", "run_token"))
      .then(all {
        assert(runs.get("r1").progressed),
        hold,
      })
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(all {
        assert(runs.get("r1").phase == Settled),
        assert(runs.get("r1").terminalTransitionId == "t1"),
        assert(runs.get("r1").terminalBodyDigest == "d1"),
        assert(not(runs.get("r1").progressed)),
        assert(runs.get("r1").leaseExpiresAt == 10),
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

  run wrongGenerationCannotMutateTest = {
    init
      .then(admit_next_for("r1"))
      .then(attempt_progress_fault_for("r1", "generation"))
      .then(all {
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

  run restartStopsTreeWithoutSettlingControlRunTest = {
    init
      .then(admit_next_for("r1"))
      .then(daemon_restart_for("inst1", true))
      .then(advance_clock_for(MaxClock))
      .then(all {
        assert(not(localRunTokenAvailable("r1", lostRunTokens))),
        assert(runs.get("r1").runtimeEpoch == 0),
        assert(StuckRunning),
        hold,
      })
  }

  run alreadySentProgressCanArriveAtExpiryAfterRestartTest = {
    init
      .then(admit_next_for("r1"))
      .then(send_message_for("progress"))
      .then(daemon_restart_for("inst1", false))
      .then(advance_clock_for(LeaseTtl))
      .then(deliver_message_for(0))
      .then(all {
        assert(not(localRunTokenAvailable("r1", lostRunTokens))),
        assert(not(stoppedTrees.contains("r1"))),
        assert(runs.get("r1").progressed),
        assert(violations == Set()),
        hold,
      })
  }

  run instanceTokenCanSettleAfterRestartTest = {
    init
      .then(admit_next_for("r1"))
      .then(daemon_restart_for("inst1", true))
      .then(advance_clock_for(11))
      .then(attempt_terminal_valid_for("r1", "instance_token", "t1", "ok"))
      .then(all {
        assert(not(localRunTokenAvailable("r1", lostRunTokens))),
        assert(runs.get("r1").phase == Settled),
        assert(violations == Set()),
        hold,
      })
  }

  run newWorkDuringGraceRejectedTest = {
    init
      .then(admit_next_for("r1"))
      .then(advance_clock_for(11))
      .then(all {
        assert(
          newWorkDecision(
            "r1",
            runs.get("r1"),
            currentFence("r1", runs.get("r1")),
            makeCredential("r1", runs.get("r1"), "run_token"),
            clock,
            revokedInstances,
          ).outcome == "rejected"
        ),
        assert(
          newWorkDecision(
            "r1",
            runs.get("r1"),
            currentFence("r1", runs.get("r1")),
            makeCredential("r1", runs.get("r1"), "run_token"),
            clock,
            revokedInstances,
          ).error == "lease_expired"
        ),
        hold,
      })
      .then(authorize_new_work_for("r1"))
      .then(all {
        assert(not(runs.get("r1").progressed)),
        assert(violations == Set()),
        hold,
      })
  }
}
