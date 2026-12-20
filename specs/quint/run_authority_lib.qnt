module run_authority_lib {
  type Phase = Pending | Active | Settled

  type Fence = {
    runId: str,
    generation: int,
    claimId: str,
    runtimeEpoch: int,
    leaseToken: str,
    instanceId: str,
  }

  type Credential = { kind: str, subject: str }

  type Run = {
    phase: Phase,
    generation: int,
    runtimeEpoch: int,
    leaseExpiresAt: int,
    progressed: bool,
    terminalTransitionId: str,
    terminalBodyDigest: str,
    terminalSettledEpoch: int,
  }

  type Request = {
    runId: str,
    kind: str,
    fence: Fence,
    tid: str,
    body: str,
    credential: Credential,
    switchId: str,
    proofGeneration: int,
    proofWaitStopped: bool,
  }

  type Decision = {
    outcome: str,
    error: str,
    runAfter: Run,
    storedBody: str,
    violations: Set[str],
  }

  type OwnerFence = {
    claimId: str,
    generation: int,
    runtimeEpoch: int,
  }

  type Claim = {
    instanceId: str,
    worktreeId: str,
    ownerRunId: str,
    ownerFence: OwnerFence,
    activeSwitchId: str,
    fencedUntilStopOfRunId: str,
  }

  type Handoff = {
    state: str,
    fromRunId: str,
    toProfile: str,
    fromFence: OwnerFence,
    interrupted: bool,
    durableStopReceipt: bool,
    stopProofGeneration: int,
    stopProofWaitStopped: bool,
    targetStarted: bool,
  }

  pure def claimKeyFor(runId: str): str =
    if (instanceOf(runId) == "inst2") "wt2" else "wt1"

  pure def stopMarkerRunId(c: Claim, hs: str -> Handoff): str =
    if (c.fencedUntilStopOfRunId != "") c.fencedUntilStopOfRunId
    else if (c.ownerRunId != "") c.ownerRunId
    else if (c.activeSwitchId != "") hs.get(c.activeSwitchId).fromRunId
    else ""

  pure def handoffStopProven(h: Handoff): bool =
    h.state == "stop_proven" and h.durableStopReceipt and h.stopProofGeneration == h.fromFence.generation

  pure def completeSwitchError(h: Handoff, c: Claim, switchId: str, outcome: str): str =
    if (h.state == "") "switch_not_found"
    else if (outcome != "completed" and outcome != "aborted") "invalid_outcome"
    else if (not(handoffStopProven(h))) "stop_not_proven"
    else if (c.ownerRunId != "") "replacement_owner_present"
    else if (c.activeSwitchId != switchId) "switch_fence_lost"
    else ""

  pure def activeSwitchCountAtMostOne(switchIds: Set[str], hs: str -> Handoff): bool =
    not(switchIds.exists(s1 => switchIds.exists(s2 =>
      s1 != s2 and handoffActive(hs.get(s1)) and handoffActive(hs.get(s2)))))

  pure def pendingSwitchId(hs: str -> Handoff): str =
    if (hs.get("s1").state == "pending") "s1"
    else if (hs.get("s2").state == "pending") "s2"
    else ""

  pure def hasActiveHandoff(switchIds: Set[str], hs: str -> Handoff): bool =
    switchIds.exists(s => handoffActive(hs.get(s)))

  pure def markTargetStarted(switchIds: Set[str], hs: str -> Handoff, runId: str): str -> Handoff =
    switchIds.fold(hs, (acc, s) => {
      val h = acc.get(s)
      if (runId == "r2" and h.state != "" and h.state != "aborted" and h.fromRunId != runId)
        acc.set(s, { ...h, targetStarted: true })
      else acc
    })

  pure def makeStopProof(fence: OwnerFence, kind: str): StopProof = {
    val base: StopProof = { waitStopped: true, osMechanism: "windows_job_object",
      claimId: fence.claimId, generation: fence.generation, runtimeEpoch: fence.runtimeEpoch }
    if (kind == "stale") { ...base, generation: if (base.generation > 1) base.generation - 1 else base.generation + 1 }
    else if (kind == "unproven") { ...base, waitStopped: false }
    else base
  }

  type StopProof = {
    waitStopped: bool,
    osMechanism: str,
    claimId: str,
    generation: int,
    runtimeEpoch: int,
  }

  pure def pendingRun: Run = {
    phase: Pending,
    generation: 0,
    runtimeEpoch: 0,
    leaseExpiresAt: 0,
    progressed: false,
    terminalTransitionId: "",
    terminalBodyDigest: "",
    terminalSettledEpoch: -1,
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
    switchId: "",
    proofGeneration: 0,
    proofWaitStopped: false,
  }

  pure val emptyOwnerFence: OwnerFence = { claimId: "", generation: 0, runtimeEpoch: 0 }

  pure val emptyClaim: Claim = {
    instanceId: "inst1",
    worktreeId: "wt1",
    ownerRunId: "",
    ownerFence: emptyOwnerFence,
    activeSwitchId: "",
    fencedUntilStopOfRunId: "",
  }

  pure val emptyHandoff: Handoff = {
    state: "",
    fromRunId: "",
    toProfile: "",
    fromFence: emptyOwnerFence,
    interrupted: false,
    durableStopReceipt: false,
    stopProofGeneration: 0,
    stopProofWaitStopped: false,
    targetStarted: false,
  }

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

  pure def instanceOf(runId: str): str =
    if (runId == "r4") "inst2" else "inst1"

  pure def accessModeOf(runId: str): str =
    if (runId == "r3" or runId == "r5") "readonly" else "writer"

  pure def leaseExpiry(r: Run): int = r.leaseExpiresAt
  pure def leaseDeadline(r: Run): int = r.leaseExpiresAt + 8

  pure def windowOf(r: Run, now: int): str =
    if (r.generation == 0) "none"
    else if (now <= leaseExpiry(r)) "live"
    else if (now <= leaseDeadline(r)) "grace"
    else "after_grace"

  pure def bodyDigest(state: str): str =
    if (state == "ok") "d1" else "d2"

  pure def claimFor(runId: str, generation: int): str =
    if (runId == "r1") (
      if (generation == 1) "c1a" else if (generation == 2) "c1b" else "c1c"
    ) else if (runId == "r2") (
      if (generation == 1) "c2a" else if (generation == 2) "c2b" else "c2c"
    ) else if (runId == "r4") (
      if (generation == 1) "c4a" else if (generation == 2) "c4b" else "c4c"
    ) else if (runId == "r5") (
      if (generation == 1) "c5a" else if (generation == 2) "c5b" else "c5c"
    ) else (
      if (generation == 1) "c3a" else if (generation == 2) "c3b" else "c3c"
    )

  pure def tokenFor(runId: str, generation: int): str =
    if (runId == "r1") (
      if (generation == 1) "t1a" else if (generation == 2) "t1b" else "t1c"
    ) else if (runId == "r2") (
      if (generation == 1) "t2a" else if (generation == 2) "t2b" else "t2c"
    ) else if (runId == "r4") (
      if (generation == 1) "t4a" else if (generation == 2) "t4b" else "t4c"
    ) else if (runId == "r5") (
      if (generation == 1) "t5a" else if (generation == 2) "t5b" else "t5c"
    ) else (
      if (generation == 1) "t3a" else if (generation == 2) "t3b" else "t3c"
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

  pure def fenceError(runId: str, r: Run, f: Fence): str =
    if (f.runId != runId or f.generation != r.generation or f.claimId != claimFor(runId, r.generation) or f.runtimeEpoch != r.runtimeEpoch)
      "ownership_lost"
    else "unauthorized"

  pure def credentialIsRevoked(runId: str, r: Run, cred: Credential, revokedInstances: Set[str]): bool =
    (cred.kind == "instance_token" and revokedInstances.contains(cred.subject)) or
    revokedInstances.contains(instanceOf(runId))

  pure def credentialOwnsRun(runId: str, r: Run, cred: Credential): bool =
    (cred.kind == "run_token" and cred.subject == runId) or
    (cred.kind == "instance_token" and cred.subject == instanceOf(runId))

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

  pure def withViolations(res: Decision, flags: Set[str]): Decision = { ...res, violations: flags }

  pure def acceptedTerminal(before: Run, tid: str, digest: str, settledEpoch: int): Run = {
    ...before,
    phase: Settled,
    progressed: false,
    terminalTransitionId: tid,
    terminalBodyDigest: digest,
    terminalSettledEpoch: settledEpoch,
  }

  pure def progressFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
  ): Set[str] = {
    val changed = res.runAfter != before
    if (not(changed)) Set()
    else Set()
      .union(if (not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch or epochs.get(instanceOf(runId)) != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired") else Set())
      .union(if (credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())
  }

  pure def newWorkFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
  ): Set[str] = {
    val changed = res.runAfter != before
    if (not(changed)) Set()
    else Set()
      .union(if (not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch or epochs.get(instanceOf(runId)) != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired") else Set())
      .union(if (now > leaseDeadline(before)) Set("grace_new_work") else Set())
      .union(if (credentialIsRevoked(runId, before, cred, revokedInstances)) Set("revoked") else Set())
  }

  pure def validProofFor(c: Claim, p: StopProof): StopProof = {
    ...p,
    claimId: c.ownerFence.claimId,
    generation: c.ownerFence.generation,
    runtimeEpoch: c.ownerFence.runtimeEpoch,
  }

  pure def staleProofFor(c: Claim, p: StopProof): StopProof = {
    val base = validProofFor(c, p)
    { ...base, generation: if (base.generation > 1) base.generation - 1 else base.generation + 1 }
  }

  pure def unprovenProofFor(c: Claim, p: StopProof): StopProof =
    { ...validProofFor(c, p), waitStopped: false }

  pure def releaseFenceMatches(c: Claim, runId: str, p: StopProof): bool =
    (c.ownerRunId == runId or c.fencedUntilStopOfRunId == runId) and
    p.claimId == c.ownerFence.claimId and p.generation == c.ownerFence.generation and
    p.runtimeEpoch == c.ownerFence.runtimeEpoch

  pure def stopProofGenerationMatches(h: Handoff, c: Claim, p: StopProof): bool =
    p.generation == h.fromFence.generation and p.generation == c.ownerFence.generation

  pure def hasStopMarker(c: Claim): bool =
    c.activeSwitchId != "" or c.fencedUntilStopOfRunId != ""

  pure def clearStopMarker(c: Claim): Claim =
    { ...c, activeSwitchId: "", fencedUntilStopOfRunId: "" }

  pure def handoffActive(h: Handoff): bool =
    h.state == "pending" or h.state == "stop_proven"

  pure def targetStartVerified(s: str, hs: str -> Handoff): bool = {
    val h = hs.get(s)
    not(h.targetStarted) or
      (h.state == "completed" and h.durableStopReceipt and h.stopProofWaitStopped and
        h.stopProofGeneration == h.fromFence.generation)
  }

  pure def switchBlocked(s: str, hs: str -> Handoff, c: Claim): bool = {
    val h = hs.get(s)
    not(h.interrupted and h.state == "pending") or
      (c.activeSwitchId == s and c.fencedUntilStopOfRunId == h.fromRunId and c.ownerRunId == h.fromRunId)
  }

  pure def staleGenerationSafe(s: str, hs: str -> Handoff): bool = {
    val h = hs.get(s)
    h.state == "" or h.state == "pending" or h.stopProofGeneration == h.fromFence.generation
  }

  pure def removeAt(msgs: List[Request], idx: int): List[Request] =
    if (idx == 0) msgs.tail()
    else if (idx == msgs.length() - 1) msgs.slice(0, idx)
    else msgs.slice(0, idx).concat(msgs.slice(idx + 1, msgs.length()))

  pure def terminalFlags(
    runId: str,
    before: Run,
    res: Decision,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
    runTokenDropped: bool,
  ): Set[str] = {
    val changed = res.runAfter != before
    val authorized =
      credentialOwnsRun(runId, before, cred) and
      not(credentialIsRevoked(runId, before, cred, revokedInstances)) and
      not(runTokenDropped) and
      fullFenceMatch(runId, before, fence)
    val exactStored = before.terminalTransitionId == tid and before.terminalBodyDigest == digest
    val bodyDiffers = before.terminalTransitionId == tid and before.terminalBodyDigest != digest
    val secondDistinct = before.terminalTransitionId != "" and before.terminalTransitionId != tid
    val revoked = credentialIsRevoked(runId, before, cred, revokedInstances)
    Set()
      .union(if (changed and not(fullFenceMatch(runId, before, fence))) Set("fence_match") else Set())
      .union(if (changed and (fence.generation != before.generation or fence.runtimeEpoch != before.runtimeEpoch)) Set("superseded") else Set())
      .union(if ((changed or res.outcome == "replayed") and cred.kind == "run_token" and epochs.get(instanceOf(runId)) != before.runtimeEpoch) Set("superseded") else Set())
      .union(if (changed and now > leaseDeadline(before)) Set("terminal_before_grace") else Set())
      .union(if ((changed or res.outcome == "replayed") and revoked) Set("revoked") else Set())
      .union(if (res.outcome == "replayed" and (not(authorized) or not(exactStored) or res.storedBody != before.terminalBodyDigest or changed)) Set("exact_replay") else Set())
      .union(if (authorized and exactStored and (res.outcome != "replayed" or res.storedBody != before.terminalBodyDigest)) Set("exact_replay") else Set())
      .union(if (authorized and bodyDiffers and (res.error != "idempotency_conflict" or res.outcome != "rejected" or changed)) Set("body_conflict") else Set())
      .union(if (authorized and secondDistinct and (res.error != "terminal_already_settled" or res.outcome != "rejected" or changed)) Set("second_terminal") else Set())
  }

  run helperDefinitionsTest = all {
    assert(instanceOf("r1") == "inst1" and instanceOf("r4") == "inst2"),
    assert(accessModeOf("r3") == "readonly"),
    assert(bodyDigest("ok") == "d1" and bodyDigest("fail") == "d2"),
    assert(nextClockTick(0) == 10 and nextClockTick(29) == 30),
    assert(claimFor("r1", 1) == "c1a" and tokenFor("r2", 2) == "t2b"),
    assert(removeAt(List({ ...emptyRequest, runId: "r1" }, { ...emptyRequest, runId: "r2" }), 0) == List({ ...emptyRequest, runId: "r2" })),
  }
}
