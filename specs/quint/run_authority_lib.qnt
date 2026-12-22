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
  }

  // Queued run requests use the canonical first terminal body and the run token
  // whose subject is fence.runId. The captured fence, not delivery state, binds it.
  type RunMessage = { kind: str, fence: Fence }

  type Request = RunRequest(RunMessage) | SwitchStop({ switchId: str, proof: StopProof })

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
    warmTurn: bool,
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

  // Mutation oracles check the write against the pre-state, not the rule that authorized it.
  pure def wrongStopOwner(c: Claim, runId: str, p: StopProof): bool =
    c.ownerRunId != runId or not(p.waitStopped) or
    not(Set("windows_job_object", "linux_process_group", "systemd_scope").contains(p.osMechanism)) or
    p.claimId != c.ownerFence.claimId or p.generation != c.ownerFence.generation or
    p.runtimeEpoch != c.ownerFence.runtimeEpoch

  pure def clearedOwner(c: Claim): Claim =
    { ...c, ownerRunId: "", ownerFence: emptyOwnerFence, fencedUntilStopOfRunId: "", warmTurn: false }

  // Turn authority may end while the physical claim stays held. Once fenced,
  // revoked, expired or settled, the old continuation cannot authorize new work.
  pure def endWarmTurn(c: Claim): Claim = if (c.warmTurn) { ...c, warmTurn: false } else c

  pure def retainAfterRunDecision(cs: str -> Claim, runId: str, after: Run): str -> Claim = {
    val c = cs.get("wt1")
    if (c.warmTurn and c.ownerRunId == runId and after.phase == Settled) cs.set("wt1", endWarmTurn(c)) else cs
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

  pure val emptyOwnerFence: OwnerFence = { claimId: "", generation: 0, runtimeEpoch: 0 }

  pure val emptyClaim: Claim = {
    instanceId: "inst1",
    worktreeId: "wt1",
    ownerRunId: "",
    ownerFence: emptyOwnerFence,
    activeSwitchId: "",
    fencedUntilStopOfRunId: "",
    warmTurn: false,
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

  pure def nextClockTickFrom(ticks: Set[int], maxTick: int, now: int): int = {
    val future = ticks.filter(t => t > now)
    if (future.size() == 0) now
    else future.fold(maxTick, (best, t) => if (t < best) t else best)
  }

  pure def instanceOf(runId: str): str =
    if (runId == "r4") "inst2" else "inst1"

  pure def accessModeOf(runId: str): str =
    if (runId == "r3" or runId == "r5") "readonly" else "writer"

  pure def leaseExpiry(r: Run): int = r.leaseExpiresAt
  pure def leaseDeadline(r: Run): int = r.leaseExpiresAt + 8

  // Once every window a run can use has elapsed, all future monotone ticks see
  // the same answers. Requeue/admission overwrite this representative as before.
  pure def elapsedLease(r: Run, tick: int, grace: int, earliestExpiry: int): Run =
    if (r.phase != Pending and r.leaseExpiresAt > earliestExpiry and tick > r.leaseExpiresAt + grace)
      { ...r, leaseExpiresAt: earliestExpiry }
    else r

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

  pure def currentFence(runId: str, r: Run): Fence = incarnationFence(runId, r.generation, r.runtimeEpoch)

  pure def incarnationFence(runId: str, generation: int, epoch: int): Fence = {
    runId: runId,
    generation: generation,
    claimId: claimFor(runId, generation),
    runtimeEpoch: epoch,
    leaseToken: tokenFor(runId, generation),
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

  // The daemon epoch at settlement is not read by any composed transition or invariant.
  pure def acceptedTerminal(before: Run, tid: str, digest: str): Run = {
    ...before,
    phase: Settled,
    progressed: false,
    terminalTransitionId: tid,
    terminalBodyDigest: digest,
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
      .union(if (now > leaseExpiry(before)) Set("non_terminal_expired", "grace_new_work") else Set())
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

  // The mailbox is a sorted two-slot bag of value keys, not a queue or a set.
  // Only r1 sends run requests or supplies switch proofs. Run claim/token/instance
  // are functions of that sender and generation. Switch proofs retain both the
  // claim's generation and the submitted generation; they need not agree.
  // The third generation fits too, so the max-attempts mutant cannot alias a key.
  pure def requestKey(msg: Request): int = match msg {
    | RunRequest(r) => (if (r.kind == "progress") 0 else 8) + 2 * (r.fence.generation - 1) + r.fence.runtimeEpoch
    | SwitchStop(s) => 16 + (if (s.switchId == "s1") 0 else 64) +
        16 * (if (s.proof.claimId == "c1a") 0 else if (s.proof.claimId == "c1b") 1 else 2) +
        4 * (s.proof.generation - 1) + 2 * s.proof.runtimeEpoch + (if (s.proof.waitStopped) 0 else 1)
  }

  pure def requestFromKey(key: int): Request =
    if (key < 16) RunRequest({ kind: if (key < 8) "progress" else "terminal",
      fence: incarnationFence("r1", (key % 8) / 2 + 1, key % 2) })
    else {
      val payload = (key - 16) % 64
      // Decode the submitted snapshot without reading the latest run or handoff.
      SwitchStop({ switchId: if (key < 80) "s1" else "s2", proof: {
        claimId: claimFor("r1", payload / 16 + 1), generation: (payload % 16) / 4 + 1,
        runtimeEpoch: (payload % 4) / 2, waitStopped: payload % 2 == 0, osMechanism: "windows_job_object",
      } })
    }

  pure def removeAt(msgs: List[int], idx: int): List[int] =
    if (idx == 0) msgs.tail() else msgs.slice(0, idx)

  // Equal slots yield the same successor whichever copy is delivered/dropped.
  pure def distinctSlots(msgs: List[int]): Set[int] = {
    val count = msgs.length()
    if (count == 0) Set()
    else if (count == 1) Set(0)
    else if (msgs.nth(0) == msgs.nth(1)) Set(0)
    else Set(0, 1)
  }

  pure def enqueue(msgs: List[int], msg: int): List[int] =
    if (msgs.length() == 0) List(msg)
    else if (msgs.head() <= msg) msgs.append(msg)
    else List(msg, msgs.head())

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
    if (not(changed) and res.outcome == "rejected" and before.terminalTransitionId == "" and tid != "") Set()
    else Set()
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

  run helperDefinitionsTest = {
    val ticks = Set(10, 11, 18, 19, 21, 22, 29, 30)
    all {
      assert(instanceOf("r1") == "inst1" and instanceOf("r4") == "inst2"),
      assert(accessModeOf("r3") == "readonly"),
      assert(bodyDigest("ok") == "d1" and bodyDigest("fail") == "d2"),
      assert(nextClockTickFrom(ticks, 30, 0) == 10 and nextClockTickFrom(ticks, 30, 29) == 30 and nextClockTickFrom(ticks, 30, 30) == 30),
      assert(claimFor("r1", 1) == "c1a" and tokenFor("r2", 2) == "t2b"),
    }
  }

  run mailboxKeysPreservePayloadTest = {
    val generations = Set(1, 2, 3)
    val epochs = Set(0, 1)
    val runs = tuples(Set("progress", "terminal"), generations, epochs).map(args =>
      RunRequest({ kind: args._1, fence: incarnationFence("r1", args._2, args._3) }))
    val stops = tuples(Set("s1", "s2"), generations, generations, epochs, Set(false, true)).map(args =>
      SwitchStop({ switchId: args._1, proof: {
        claimId: claimFor("r1", args._2), generation: args._3, runtimeEpoch: args._4,
        waitStopped: args._5, osMechanism: "windows_job_object",
      } }))
    assert(runs.union(stops).forall(req => requestFromKey(requestKey(req)) == req))
  }
}
