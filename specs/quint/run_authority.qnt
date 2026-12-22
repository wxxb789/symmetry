module run_authority {
  import run_authority_lib.* from "./run_authority_lib"

  pure val Instances: Set[str] = Set("inst1", "inst2")
  pure val RunIds: Set[str] = Set("r1", "r2", "r3", "r4", "r5")
  pure val WriterRuns: Set[str] = Set("r1", "r2")
  pure val ReadonlyRuns: Set[str] = Set("r3", "r5")
  pure val Worktrees: Set[str] = Set("wt1")
  pure val SwitchIds: Set[str] = Set("s1", "s2")
  pure val MaxGeneration: int = 2
  pure val LeaseTtl: int = 10
  pure val TerminalGrace: int = 8
  pure val MaxClock: int = 30
  pure val MaxMailbox: int = 2
  pure val MaxEpoch: int = 1
  pure val AdmissionTicks: Set[int] = Set(0, 11)
  pure val ClockTicks: Set[int] = Set(10, 11, 18, 19, 21, 22, 29, 30)
  pure val TerminalIds: Set[str] = Set("t1", "t2")
  pure val BodyStates: Set[str] = Set("ok", "fail")
  pure val CredentialKinds: Set[str] = Set("run_token", "instance_token")
  pure val FenceFaults: Set[str] = Set("generation", "claim", "token", "runtime_epoch", "instance", "run")
  pure val MessageKinds: Set[str] = Set("progress", "terminal", "stop_proof")
  pure val StopMechanisms: Set[str] = Set("windows_job_object", "linux_process_group", "systemd_scope")

  pure def nextClockTick(now: int): int = nextClockTickFrom(ClockTicks, MaxClock, now)

  pure def admissionTickAllows(now: int): bool = AdmissionTicks.contains(now)

  pure def peerOwnershipConsistent(peer: Claim, held: str): bool =
    held != "wt1" and (peer.ownerRunId == "" or (peer.ownerRunId == "r4" and held == "wt2"))

  // mutant:authority-peer-claim-cleared-on-clock
  pure def peerClaimClearedOnClock(peer: Claim): bool = false

  // mutant:authority-peer-revocation-cleared-on-clock
  pure def peerRevocationClearedOnClock(peer: Claim, revokedInstances: Set[str]): bool = false

  // mutant:authority-superseded-generation
  // mutant:authority-superseded-runtime-epoch
  pure def generationEpochMatches(f: Fence, r: Run): bool =
    f.generation == r.generation and f.runtimeEpoch == r.runtimeEpoch

  // mutant:authority-fence-match
  pure def fenceTupleAllows(runId: str, r: Run, f: Fence): bool =
    f.runId == runId and f.claimId == claimFor(runId, r.generation) and f.leaseToken == tokenFor(runId, r.generation) and
    f.instanceId == instanceOf(runId) and generationEpochMatches(f, r)

  // mutant:authority-restarted-runtime-epoch
  pure def currentEpochMatches(runId: str, r: Run, f: Fence, epochs: str -> int): bool =
    f.runtimeEpoch == epochs.get(instanceOf(runId)) and r.runtimeEpoch == epochs.get(instanceOf(runId))

  // mutant:authority-restart-run-token
  pure def runTokenDroppedByRestart(runId: str, r: Run, cred: Credential, epochs: str -> int): bool =
    cred.kind == "run_token" and r.runtimeEpoch < epochs.get(instanceOf(runId))

  // mutant:authority-max-attempts
  pure def maxAttemptsAllows(r: Run): bool = r.generation < MaxGeneration

  // mutant:authority-live-lease
  pure def liveLeaseAllows(r: Run, now: int): bool =
    now <= leaseExpiry(r)

  // mutant:authority-terminal-window
  pure def terminalWindowAllows(r: Run, now: int): bool =
    now <= leaseDeadline(r)

  // mutant:authority-grace-new-work
  // mutant:authority-grace-deadline-new-work
  pure def graceNewWorkAllows(r: Run, now: int): bool =
    now <= leaseExpiry(r)

  // mutant:authority-exact-replay
  // mutant:authority-body-conflict
  pure def replayBodyMatches(r: Run, digest: str): bool =
    r.terminalBodyDigest == digest

  // mutant:authority-second-terminal
  pure def distinctTerminalBlocks(r: Run): bool =
    r.terminalTransitionId != ""

  // mutant:authority-revoked-credential
  pure def revocationBlocks(runId: str, r: Run, cred: Credential, revokedInstances: Set[str]): bool =
    credentialIsRevoked(runId, r, cred, revokedInstances)

  pure def progressDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
  ): Decision = {
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred)) or cred.kind != "run_token") "unauthorized"
      else if (not(fenceTupleAllows(runId, before, fence))) fenceError(runId, before, fence)
      else if (not(currentEpochMatches(runId, before, fence, epochs))) "ownership_lost"
      else ""
    val raw =
      if (reject != "") rejectedRaw(before, reject)
      else if (before.phase == Settled) rejectedRaw(before, "terminal_already_settled")
      else if (before.phase != Active) rejectedRaw(before, "ownership_lost")
      else if (not(liveLeaseAllows(before, now))) rejectedRaw(before, "lease_expired")
      else if (before.progressed) rejectedRaw(before, "progress_cap")
      else acceptedRaw({ ...before, progressed: true })
    withViolations(raw, progressFlags(runId, before, raw, fence, cred, now, epochs, revokedInstances))
  }

  pure def terminalDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
  ): Decision = {
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred))) "unauthorized"
      else if (runTokenDroppedByRestart(runId, before, cred, epochs)) "unauthorized"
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
    withViolations(raw, terminalFlags(runId, before, raw, fence, cred, tid, digest, now, epochs, revokedInstances, runTokenDroppedByRestart(runId, before, cred, epochs)))
  }

  pure def newWorkDecision(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    epochs: str -> int,
    revokedInstances: Set[str],
  ): Decision = {
    val reject =
      if (revocationBlocks(runId, before, cred, revokedInstances)) "credential_revoked"
      else if (not(credentialOwnsRun(runId, before, cred)) or cred.kind != "run_token") "unauthorized"
      else if (not(fenceTupleAllows(runId, before, fence))) fenceError(runId, before, fence)
      else if (not(currentEpochMatches(runId, before, fence, epochs))) "ownership_lost"
      else ""
    val raw =
      if (reject != "") rejectedRaw(before, reject)
      else if (before.phase != Active) rejectedRaw(before, "ownership_lost")
      else if (not(graceNewWorkAllows(before, now))) rejectedRaw(before, "lease_expired")
      else if (before.progressed) rejectedRaw(before, "work_cap")
      else acceptedRaw({ ...before, progressed: true })
    withViolations(raw, newWorkFlags(runId, before, raw, fence, cred, now, epochs, revokedInstances))
  }

  pure def validStopMechanism(mech: str): bool = StopMechanisms.contains(mech)

  // mutant:authority-claim-clear-authority
  pure def validStopProof(p: StopProof): bool =
    p.waitStopped and validStopMechanism(p.osMechanism) and p.claimId != ""

  // mutant:authority-target-needs-stop-receipt
  pure def stopReceiptDurable(p: StopProof): bool =
    p.waitStopped and p.claimId != "" and validStopMechanism(p.osMechanism)

  // mutant:authority-late-reconnect-target-needs-stop-receipt
  pure def lateReconnectStopReceiptDurable(p: StopProof, now: int): bool =
    stopReceiptDurable(p)

  // mutant:authority-writer-mutual-exclusion
  pure def writerClaimAvailable(c: Claim): bool =
    c.ownerRunId == "" and c.activeSwitchId == "" and c.fencedUntilStopOfRunId == ""

  // mutant:authority-target-admit-during-switch
  pure def switchBypassAdmitsTarget(c: Claim): bool =
    false

  // mutant:authority-reserved-blocks-writer
  pure def reservationBlocksWriter(reserved: bool): bool = reserved

  pure def writerAdmissionError(c: Claim, reserved: bool): str =
    if (c.activeSwitchId != "" and switchBypassAdmitsTarget(c)) ""
    else if (c.activeSwitchId != "") "switch_in_progress"
    else if (not(writerClaimAvailable(c)) or reservationBlocksWriter(reserved)) "worktree_claimed"
    else ""

  // mutant:authority-readonly-never-blocked
  pure def admissionGateAllows(accessMode: str, c: Claim, reserved: bool): bool =
    accessMode == "readonly" or (writerClaimAvailable(c) and not(reservationBlocksWriter(reserved)))

  pure def readerAdmissionError(c: Claim, reserved: bool): str =
    if (admissionGateAllows("readonly", c, reserved)) "" else "worktree_claimed"

  // mutant:authority-claim-survives-outcomes
  pure def outcomeReleasesClaim(c: Claim, kind: str): bool = false

  // mutant:authority-claim-release-fence
  pure def releaseFenceMatches(c: Claim, runId: str, p: StopProof): bool =
    (c.ownerRunId == runId or c.fencedUntilStopOfRunId == runId) and
    p.claimId == c.ownerFence.claimId and p.generation == c.ownerFence.generation and
    p.runtimeEpoch == c.ownerFence.runtimeEpoch

  pure def releaseError(c: Claim, runId: str, p: StopProof): str =
    if (not(validStopProof(p))) "unproven_stop"
    else if (c.ownerRunId == "" and c.fencedUntilStopOfRunId == "") "worktree_claim_not_owned"
    else if (c.activeSwitchId != "") "switch_in_progress"
    else if (c.ownerRunId != runId and c.fencedUntilStopOfRunId != runId) "worktree_claim_not_owned"
    else if (not(releaseFenceMatches(c, runId, p))) "ownership_lost"
    else ""

  // mutant:authority-pausing-stop-proof-only
  pure def stopProofClearsPausing(proofRunId: str, pausingRunId: str): bool =
    pausingRunId == "" or proofRunId == pausingRunId

  // mutant:authority-grace-retains-stop-marker
  pure def graceClearsStopMarker(r: Run, now: int, c: Claim): bool =
    if (r.generation > 0 and now > leaseDeadline(r) and hasStopMarker(c)) false else false

  pure def instanceRevocationBlocks(inst: str, revokedInstances: Set[str]): bool =
    revocationBlocks(if (inst == "inst2") "r4" else "r1", pendingRun, { kind: "instance_token", subject: inst }, revokedInstances)

  // mutant:authority-one-active-switch
  pure def switchInitiationAllowed(activeExists: bool): bool = not(activeExists)

  pure def initiateSwitchError(switchId: str, fromRunId: str, c: Claim, hs: str -> Handoff): str = {
    val active = hasActiveHandoff(SwitchIds, hs)
    val target = hs.get(switchId)
    if (target.state != "") "switch_already_active"
    else if (c.ownerRunId != fromRunId) "worktree_claim_not_owned"
    else if (not(switchInitiationAllowed(active))) "switch_already_active"
    else ""
  }

  // mutant:authority-stale-generation-no-advance
  // mutant:authority-switch-claim-generation
  pure def stopProofGenerationMatchesRule(h: Handoff, c: Claim, p: StopProof): bool =
    stopProofGenerationMatches(h, c, p)

  pure def recordStopProofError(h: Handoff, c: Claim, p: StopProof): str =
    recordStopProofErrorAt(h, c, p, 0)

  pure def recordStopProofErrorAt(h: Handoff, c: Claim, p: StopProof, now: int): str =
    if (h.state == "") "receipt_not_found"
    else if (h.durableStopReceipt) (
      if (
        p.generation == h.stopProofGeneration and p.waitStopped == h.stopProofWaitStopped and
        p.claimId == h.fromFence.claimId and p.runtimeEpoch == h.fromFence.runtimeEpoch
      ) ""
      else "idempotency_conflict"
    )
    else if (h.state != "pending") "ownership_lost"
    else if (not(lateReconnectStopReceiptDurable(p, now))) "unproven_stop"
    else if (not(stopProofGenerationMatchesRule(h, c, p))) "ownership_lost"
    else if (not(c.ownerRunId == h.fromRunId and p.claimId == c.ownerFence.claimId and p.runtimeEpoch == c.ownerFence.runtimeEpoch)) "ownership_lost"
    else ""

  // mutant:authority-switch-blocked-disconnect
  pure def disconnectKeepsFence(switchId: str, h: Handoff, c: Claim): bool =
    h.state == "pending" and c.activeSwitchId == switchId and
      c.fencedUntilStopOfRunId == h.fromRunId and c.ownerRunId == h.fromRunId

  // mutant:authority-continuation-owner-fence
  pure def continuationOwnsClaim(c: Claim, f: Fence): bool =
    c.activeSwitchId == "" and c.fencedUntilStopOfRunId == "" and c.ownerRunId == f.runId and
    c.ownerFence == { claimId: f.claimId, generation: f.generation, runtimeEpoch: f.runtimeEpoch }

  var clock: int
  var runs: str -> Run
  var mailbox: List[int]
  var currentEpoch: str -> int
  var revokedInstances: Set[str]
  var violations: Set[str]
  var claims: str -> Claim
  var heldClaims: str -> str
  var pausingRunId: str
  var reservations: str -> bool
  var handoffs: str -> Handoff

  action keepClock: bool = clock' = clock
  action keepRuns: bool = runs' = runs
  action keepMailbox: bool = mailbox' = mailbox
  action keepCurrentEpoch: bool = currentEpoch' = currentEpoch
  action keepRevoked: bool = revokedInstances' = revokedInstances
  action keepViolations: bool = violations' = violations
  action keepClaims: bool = claims' = claims
  action keepHeldClaims: bool = heldClaims' = heldClaims
  action keepPausingRunId: bool = pausingRunId' = pausingRunId
  action keepReservations: bool = reservations' = reservations
  action keepHandoffs: bool = handoffs' = handoffs

  action init: bool = all {
    clock' = 0,
    runs' = Map("r1" -> pendingRun, "r2" -> pendingRun, "r3" -> pendingRun, "r4" -> pendingRun, "r5" -> pendingRun),
    mailbox' = List(),
    currentEpoch' = Map("inst1" -> 0, "inst2" -> 0),
    revokedInstances' = Set(),
    violations' = Set(),
    claims' = Map("wt1" -> emptyClaim, "wt2" -> { ...emptyClaim, instanceId: "inst2", worktreeId: "wt1" }),
    heldClaims' = Map("r1" -> "", "r2" -> "", "r3" -> "", "r4" -> "", "r5" -> ""),
    pausingRunId' = "",
    reservations' = Map("wt1" -> false),
    handoffs' = Map("s1" -> emptyHandoff, "s2" -> emptyHandoff),
  }

  action admit_writer_for(runId: str): bool = {
    val before = runs.get(runId)
    val inst = instanceOf(runId)
    val claimKey = claimKeyFor(runId)
    val nextGen = before.generation + 1
    val epoch = currentEpoch.get(inst)
    val claim = claims.get(claimKey)
    val reserved = if (claimKey == "wt1") reservations.get("wt1") else false
    val revoked = revokedInstances.contains(inst)
    val accepted = not(instanceRevocationBlocks(inst, revokedInstances)) and writerAdmissionError(claim, reserved) == ""
    val after = { ...before, phase: Active, generation: nextGen, runtimeEpoch: epoch, leaseExpiresAt: clock + LeaseTtl,
      progressed: false, terminalTransitionId: "", terminalBodyDigest: "" }
    val boundClaim = { ...claim, ownerRunId: runId, ownerFence: { claimId: claimFor(runId, nextGen), generation: nextGen, runtimeEpoch: epoch },
      activeSwitchId: "", fencedUntilStopOfRunId: "", warmTurn: false }
    all {
      before.phase == Pending,
      admissionTickAllows(clock) or
        (clock == 19 and runId == "r2" and
          (hasActiveHandoff(SwitchIds, handoffs) or SwitchIds.exists(s => handoffs.get(s).state == "completed"))),
      before.generation < MaxGeneration + 1, maxAttemptsAllows(before),
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepPausingRunId, keepReservations,
      runs' = if (accepted) runs.set(runId, after) else runs,
      claims' = if (accepted) claims.set(claimKey, boundClaim) else claims,
      heldClaims' = if (accepted) heldClaims.set(runId, claimKey) else heldClaims,
      handoffs' = if (accepted and claimKey == "wt1") markTargetStarted(SwitchIds, handoffs, runId) else handoffs,
      violations' = if (accepted and revoked) violations.union(Set("revoked")) else violations,
    }
  }

  action admit_writer: bool = {
    nondet runId = oneOf(WriterRuns)
    all { mailbox.length() == 0 or runId == "r1" or SwitchIds.exists(s => handoffs.get(s).state == "completed"), admit_writer_for(runId) }
  }

  action admit_peer_instance: bool = {
    all {
      mailbox.length() == 0, runs.get("r4").phase == Pending, runs.get("r4").generation == 0,
      clock == 0, not(reservations.get("wt1")), not(SwitchIds.exists(s => handoffs.get(s).state != "")),
      admit_writer_for("r4"),
    }
  }

  action release_peer_instance: bool = {
    all {
      mailbox.length() == 0, runs.get("r4").phase == Active, claims.get("wt2").ownerRunId == "r4",
      clock == 0, not(SwitchIds.exists(s => handoffs.get(s).state != "")),
      release_claim_for("r4", "valid"),
    }
  }

  action admit_reader_for(runId: str): bool = all { ReadonlyRuns.contains(runId), admit_reader_at(runId, clock, currentEpoch.get(instanceOf(runId))) }

  action admit_reader_at(runId: str, admittedAt: int, epoch: int): bool = {
    val before = runs.get(runId)
    val inst = instanceOf(runId)
    val nextGen = before.generation + 1
    val claim = claims.get("wt1")
    val reserved = reservations.get("wt1")
    val revoked = revokedInstances.contains(inst)
    val gateAllowed = readerAdmissionError(claim, reserved) == ""
    val accepted = not(instanceRevocationBlocks(inst, revokedInstances)) and gateAllowed
    val after = { ...before, phase: Active, generation: nextGen, runtimeEpoch: epoch, leaseExpiresAt: admittedAt + LeaseTtl,
      progressed: false, terminalTransitionId: "", terminalBodyDigest: "" }
    all {
      before.phase == Pending, admissionTickAllows(clock), before.generation < MaxGeneration + 1, maxAttemptsAllows(before),
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepClaims, keepHeldClaims, keepPausingRunId,
      keepReservations, keepHandoffs,
      runs' = if (accepted) runs.set(runId, after) else runs,
      violations' = violations
        .union(if (not(gateAllowed)) Set("readonly_blocked") else Set())
        .union(if (accepted and revoked) Set("revoked") else Set()),
    }
  }

  action admit_reader: bool = {
    nondet runId = oneOf(ReadonlyRuns)
    // r5 represents the extra concurrent reader. No action consumes its lease or epoch;
    // keep a canonical payload without changing when admission is attempted or authorized.
    all { mailbox.length() == 0, runId == "r3" or runs.get("r3").phase == Active,
      if (runId == "r5") admit_reader_at(runId, 0, 0) else admit_reader_for(runId) }
  }

  action crash_requeue_for(runId: str): bool = {
    val before = runs.get(runId)
    all {
      before.phase == Active, heldClaims.get(runId) == "",
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims, keepHeldClaims,
      keepPausingRunId, keepReservations, keepHandoffs,
      runs' = runs.set(runId, { ...before, phase: Pending, runtimeEpoch: 0, leaseExpiresAt: 0, progressed: false }),
    }
  }

  action crash_requeue: bool = crash_requeue_for("r1")

  action advance_clock_for(tick: int): bool = {
    val beforeClaim = claims.get("wt1")
    val fencedRunId = stopMarkerRunId(beforeClaim, handoffs)
    val fencedRun = if (fencedRunId == "") pendingRun else runs.get(fencedRunId)
    val clearByGrace = fencedRunId != "" and graceClearsStopMarker(fencedRun, tick, beforeClaim)
    val ownerRun = if (beforeClaim.ownerRunId == "") pendingRun else runs.get(beforeClaim.ownerRunId)
    val leaseExpired = beforeClaim.ownerRunId != "" and ownerRun.generation > 0 and tick > leaseExpiry(ownerRun)
    val loseOwnerOnExpiry = leaseExpired and outcomeReleasesClaim(beforeClaim, "lease_expiry")
    val liveClaim = if (leaseExpired) endWarmTurn(beforeClaim) else beforeClaim
    val claimAfterExpiry = if (loseOwnerOnExpiry) { ...liveClaim, ownerRunId: "", ownerFence: emptyOwnerFence } else liveClaim
    val afterClaim = if (clearByGrace) clearStopMarker(claimAfterExpiry) else claimAfterExpiry
    val graceFlag = hasStopMarker(beforeClaim) and not(hasStopMarker(afterClaim))
    val ownerLostFlag = beforeClaim.ownerRunId != "" and afterClaim.ownerRunId == ""
    // Preserve peer worktree ownership/heldClaims across clock ticks (no Stop Proof); canonicalize unclaimed r4/inst2 only.
    val peerClaimBefore = claims.get("wt2")
    val freezePeer = clock == 0 and runs.get("r4").generation <= MaxGeneration and peerOwnershipConsistent(peerClaimBefore, heldClaims.get("r4"))
    val clearPeerOnClock = freezePeer and peerClaimClearedOnClock(peerClaimBefore)
    val peerClaimAfter = if (clearPeerOnClock) { ...emptyClaim, instanceId: "inst2" } else peerClaimBefore
    val peerClaimUnlawful = peerClaimBefore.ownerRunId != "" and peerClaimAfter.ownerRunId == ""
    val clearPeerRevocationOnClock = freezePeer and peerRevocationClearedOnClock(peerClaimBefore, revokedInstances)
    val nextRevoked = if (freezePeer and (peerClaimAfter.ownerRunId == "" or clearPeerRevocationOnClock)) revokedInstances.exclude(Set("inst2")) else revokedInstances
    val peerRevocationErased = peerClaimBefore.ownerRunId != "" and revokedInstances.contains("inst2") and not(nextRevoked.contains("inst2"))
    // r5 is admission-only; canonicalize its unobserved payload after the last admission tick.
    val freezeReader = tick > LeaseTtl + 1 and clock <= LeaseTtl + 1 and runs.get("r5").generation <= MaxGeneration
    val nextRuns = runs
      .set("r1", elapsedLease(runs.get("r1"), tick, TerminalGrace, LeaseTtl))
      .set("r2", elapsedLease(runs.get("r2"), tick, TerminalGrace, LeaseTtl))
      .set("r3", elapsedLease(runs.get("r3"), tick, 0, LeaseTtl))
    val withPeer = if (freezePeer and peerClaimAfter.ownerRunId == "") nextRuns.set("r4", pendingRun) else nextRuns
    val nextClaims = claims.set("wt1", afterClaim).set("wt2", peerClaimAfter)
    val heldAfterWt1 = if (loseOwnerOnExpiry) heldClaims.set(beforeClaim.ownerRunId, "") else heldClaims
    val nextHeld = if (clearPeerOnClock) heldAfterWt1.set("r4", "") else heldAfterWt1
    all {
      tick > clock, keepMailbox, keepCurrentEpoch, keepPausingRunId, keepReservations, keepHandoffs, clock' = tick,
      runs' = if (freezeReader) withPeer.set("r5", pendingRun) else withPeer, claims' = nextClaims, heldClaims' = nextHeld,
      revokedInstances' = nextRevoked,
      violations' = violations.union(if (graceFlag) Set("grace_clears_stop_marker") else Set()).union(if (ownerLostFlag) Set("claim_lost_on_outcome") else Set())
        .union(if (peerClaimUnlawful) Set("claim_cleared_unlawful") else Set()).union(if (peerRevocationErased) Set("revoked") else Set()),
    }
  }

  action advance_clock: bool = advance_clock_for(nextClockTick(clock))

  action daemon_restart_for(inst: str): bool = all {
    currentEpoch.get(inst) < MaxEpoch,
    keepClock, keepRuns, keepMailbox, keepRevoked, keepViolations, keepHeldClaims,
    keepPausingRunId, keepReservations, keepHandoffs,
    claims' = if (inst == "inst1") claims.set("wt1", endWarmTurn(claims.get("wt1"))) else claims,
    currentEpoch' = currentEpoch.set(inst, currentEpoch.get(inst) + 1),
  }

  action daemon_restart: bool = daemon_restart_for("inst1")

  action revoke_instance_for(inst: str): bool = all {
    not(revokedInstances.contains(inst)),
    keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepViolations, keepHeldClaims,
    keepPausingRunId, keepReservations, keepHandoffs,
    claims' = if (inst == "inst1") claims.set("wt1", endWarmTurn(claims.get("wt1"))) else claims,
    revokedInstances' = revokedInstances.union(Set(inst)),
  }

  action revoke_instance: bool = {
    nondet inst = oneOf(Instances)
    all {
      inst == "inst1" or (runs.get("r4").phase == Active and clock == 0 and mailbox.length() == 0 and not(SwitchIds.exists(s => handoffs.get(s).state != ""))),
      revoke_instance_for(inst),
    }
  }

  action attempt_progress_valid_for(runId: str, credKind: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val res = progressDecision(runId, before, fence, cred, clock, currentEpoch, revokedInstances)
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepClaims, keepHeldClaims, keepPausingRunId,
      keepReservations, keepHandoffs,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_progress_valid: bool = {
    nondet credKind = oneOf(CredentialKinds)
    all { mailbox.length() == 0, claims.get("wt1").ownerRunId == "r1", attempt_progress_valid_for("r1", credKind) }
  }

  action attempt_progress_reader: bool = attempt_progress_valid_for("r3", "run_token")

  action attempt_progress_fault_for(runId: str, fault: str): bool = {
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val res = progressDecision(runId, before, fence, cred, clock, currentEpoch, revokedInstances)
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepClaims, keepHeldClaims, keepPausingRunId,
      keepReservations, keepHandoffs,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      violations' = violations.union(res.violations),
    }
  }

  action attempt_progress_fault: bool = {
    nondet fault = oneOf(FenceFaults)
    all { mailbox.length() == 0, claims.get("wt1").ownerRunId == "r1", attempt_progress_fault_for("r1", fault) }
  }

  action attempt_terminal_valid_for(runId: str, credKind: str, tid: str, bodyState: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val digest = bodyDigest(bodyState)
    val res = terminalDecision(runId, before, fence, cred, tid, digest, clock, currentEpoch, revokedInstances)
    all {
      before.phase != Pending, before.terminalTransitionId != "" or (tid == "t1" and bodyState == "ok"),
      apply_terminal_decision(runId, before, res),
    }
  }

  action attempt_terminal_valid: bool = {
    nondet credKind = oneOf(CredentialKinds)
    if (runs.get("r1").terminalTransitionId == "") attempt_terminal_valid_for("r1", credKind, "t1", "ok")
    else {
      nondet tid = oneOf(TerminalIds)
      nondet bodyState = oneOf(BodyStates)
      attempt_terminal_valid_for("r1", credKind, tid, bodyState)
    }
  }

  action attempt_terminal_fault: bool = {
    val before = runs.get("r1")
    all {
      before.phase == Active,
      { nondet fault = oneOf(FenceFaults)
        val res = terminalDecision("r1", before, faultedFence("r1", before, fault),
          makeCredential("r1", before, "run_token"), "t1", bodyDigest("ok"), clock, currentEpoch, revokedInstances)
        apply_terminal_decision("r1", before, res) },
    }
  }

  action apply_terminal_decision(runId: str, before: Run, res: Decision): bool = all {
    keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepHeldClaims, keepPausingRunId, keepReservations, keepHandoffs,
    claims' = retainAfterRunDecision(claims, runId, res.runAfter),
    runs' = if (res.runAfter != before) runs.set(runId, res.runAfter) else runs,
    violations' = violations.union(res.violations),
  }

  action authorize_new_work_for(runId: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, "run_token")
    val res = newWorkDecision(runId, before, fence, cred, clock, currentEpoch, revokedInstances)
    val changed = res.runAfter != before
    all {
      before.phase == Active,
      keepClock, keepMailbox, keepCurrentEpoch, keepRevoked, keepClaims, keepHeldClaims, keepPausingRunId,
      keepReservations, keepHandoffs,
      runs' = if (changed) runs.set(runId, res.runAfter) else runs,
      violations' = violations.union(res.violations),
    }
  }

  action authorize_new_work: bool = all { mailbox.length() == 0, claims.get("wt1").ownerRunId == "r1", authorize_new_work_for("r1") }

  action send_message_for(msgKind: str): bool = {
    val before = runs.get("r1")
    val request = RunRequest({ kind: msgKind, fence: currentFence("r1", before) })
    all {
      before.phase == Active,
      if (msgKind == "progress")
        clock == 0 and before.runtimeEpoch == 0 and before.generation == 1 and not(before.progressed) and claims.get("wt1").ownerRunId == "r1"
      else msgKind == "terminal",
      enqueue_message(requestKey(request)),
    }
  }

  action send_stop_proof_for(switchId: str, proofKind: str): bool = {
    val h = handoffs.get(switchId)
    all {
      h.state != "", h.state == "pending" or (h.durableStopReceipt and proofKind == "valid"),
      proofKind != "stale" or h.fromFence.generation > 1,
      enqueue_message(requestKey(SwitchStop({ switchId: switchId, proof: makeStopProof(h.fromFence, proofKind) }))),
    }
  }

  action send_message: bool = {
    all {
      mailbox.length() < MaxMailbox,
      { nondet kind = oneOf(MessageKinds)
        if (kind == "stop_proof") {
          nondet switchId = oneOf(SwitchIds)
          nondet proofKind = oneOf(Set("valid", "stale"))
          send_stop_proof_for(switchId, proofKind)
        } else send_message_for(kind) },
    }
  }

  action enqueue_message(req: int): bool = all {
    mailbox.length() < MaxMailbox,
    keepClock, keepRuns, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims, keepHeldClaims,
    keepPausingRunId, keepReservations, keepHandoffs,
    mailbox' = enqueue(mailbox, req),
  }

  action duplicate_message_for(idx: int): bool = {
    val req = if (idx < mailbox.length()) mailbox.nth(idx) else 0
    all { idx < mailbox.length(), enqueue_message(req) }
  }

  action duplicate_message: bool = all { mailbox.length() == 1, duplicate_message_for(0) }

  action drop_message_for(idx: int): bool = {
    val remaining = if (idx < mailbox.length()) removeAt(mailbox, idx) else mailbox
    all {
      idx < mailbox.length(),
      keepClock, keepRuns, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims, keepHeldClaims,
      keepPausingRunId, keepReservations, keepHandoffs,
      mailbox' = remaining,
    }
  }

  action drop_message: bool = {
    nondet idx = oneOf(distinctSlots(mailbox))
    all { drop_message_for(idx) }
  }

  action deliver_message_for(idx: int): bool = {
    val present = idx < mailbox.length()
    val request = requestFromKey(if (present) mailbox.nth(idx) else 0)
    all {
      present,
      mailbox' = if (present) removeAt(mailbox, idx) else mailbox,
      match request {
        | RunRequest(req) => deliver_run_message(req)
        | SwitchStop(req) => apply_switch_stop(req.switchId, req.proof)
      },
    }
  }

  action deliver_run_message(req: RunMessage): bool = {
    val runId = req.fence.runId
    val before = runs.get(runId)
    val cred = makeCredential(runId, before, "run_token")
    val res =
      if (req.kind == "terminal")
        terminalDecision(runId, before, req.fence, cred, "t1", bodyDigest("ok"), clock, currentEpoch, revokedInstances)
      else progressDecision(runId, before, req.fence, cred, clock, currentEpoch, revokedInstances)
    all {
      keepClock, keepCurrentEpoch, keepRevoked, keepReservations, keepHeldClaims, keepPausingRunId, keepHandoffs,
      claims' = retainAfterRunDecision(claims, runId, res.runAfter),
      runs' = if (res.runAfter != before) runs.set(runId, res.runAfter) else runs,
      violations' = violations.union(res.violations),
    }
  }

  action deliver_message: bool = {
    nondet idx = oneOf(distinctSlots(mailbox))
    all { deliver_message_for(idx) }
  }

  action record_reply_outcome_for(runId: str, kind: str): bool = {
    val beforeRun = runs.get(runId)
    val cBefore = claims.get("wt1")
    val release = outcomeReleasesClaim(cBefore, kind)
    val cAfter = if (release) emptyClaim else endWarmTurn(cBefore)
    val lost = release and (cBefore.ownerRunId != "" or hasStopMarker(cBefore))
    all {
      beforeRun.phase == Active, claims.get("wt1").ownerRunId == runId,
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepHeldClaims,
      keepPausingRunId, keepReservations, keepHandoffs,
      claims' = claims.set("wt1", cAfter),
      violations' = violations.union(if (lost) Set("claim_lost_on_outcome") else Set()),
    }
  }

  action publish_reply_for(runId: str): bool = record_reply_outcome_for(runId, "publish_reply")

  action publish_reply: bool = {
    nondet runId = oneOf(WriterRuns)
    all { mailbox.length() == 0, publish_reply_for(runId) }
  }

  action hold_stale_reply_for(runId: str): bool = record_reply_outcome_for(runId, "hold_stale_reply")

  action hold_stale_reply: bool = {
    nondet runId = oneOf(WriterRuns)
    all { mailbox.length() == 0, hold_stale_reply_for(runId) }
  }

  action pause_take_over_for(runId: str): bool = {
    all {
      runs.get(runId).phase == Active, accessModeOf(runId) == "writer", claims.get("wt1").ownerRunId == runId,
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims,
      keepHeldClaims, keepReservations, keepHandoffs,
      pausingRunId' = runId,
    }
  }

  action pause_take_over: bool = all { mailbox.length() == 0, pause_take_over_for("r1") }

  action relay_reserve_for(wt: str): bool = {
    all {
      wt == "wt1", not(reservations.get(wt)), writerClaimAvailable(claims.get(wt)),
      runs.get("r1").phase == Pending, runs.get("r2").phase == Pending,
      not(SwitchIds.exists(s => handoffs.get(s).state != "")),
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims,
      keepHeldClaims, keepPausingRunId, keepHandoffs,
      reservations' = reservations.set(wt, true),
    }
  }

  action relay_reserve: bool = all { mailbox.length() == 0, relay_reserve_for("wt1") }

  action relay_release_for(wt: str): bool = {
    all {
      wt == "wt1", reservations.get(wt),
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims,
      keepHeldClaims, keepPausingRunId, keepHandoffs,
      reservations' = reservations.set(wt, false),
    }
  }

  action relay_release: bool = all { mailbox.length() == 0, relay_release_for("wt1") }

  action release_claim_for(runId: str, proofKind: str): bool = {
    val beforeRun = runs.get(runId)
    val claimKey = claimKeyFor(runId)
    val cBefore = claims.get(claimKey)
    val proof = makeStopProof(cBefore.ownerFence, proofKind)
    val inst = instanceOf(runId)
    val revoked = revokedInstances.contains(inst)
    val accepted = not(instanceRevocationBlocks(inst, revokedInstances)) and releaseError(cBefore, runId, proof) == ""
    val unlawful = accepted and wrongStopOwner(cBefore, runId, proof)
    val clearPausing = accepted and claimKey == "wt1" and stopProofClearsPausing(runId, pausingRunId)
    val pausingAfter = if (clearPausing) "" else pausingRunId
    val pausingBad = clearPausing and pausingRunId != "" and pausingRunId != runId
    all {
      beforeRun.phase != Pending,
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepReservations, keepHandoffs,
      claims' = if (accepted) claims.set(claimKey, clearedOwner(cBefore)) else claims,
      heldClaims' = if (accepted) heldClaims.set(runId, "") else heldClaims,
      pausingRunId' = pausingAfter,
      violations' = violations.union(if (unlawful) Set("claim_cleared_unlawful") else Set())
        .union(if (pausingBad) Set("pausing_cleared_unlawfully") else Set())
        .union(if (accepted and revoked) Set("revoked") else Set()),
    }
  }

  action release_claim: bool = {
    nondet runId = oneOf(WriterRuns)
    nondet proofKind = oneOf(Set("valid", "unproven", "stale"))
    all {
      proofKind != "stale" or (claims.get("wt1").ownerRunId == runId and clock == 0 and mailbox.length() == 0),
      release_claim_for(runId, proofKind),
    }
  }

  // Non-owner or non-stop-proof pausing clear probe: verifies stopProofClearsPausing never clears
  // pausingRunId when an unrelated run (e.g. readonly r3 or peer writer) finishes without fromRun's stop proof.
  action non_owner_stop_probe: bool = {
    val clearPausing = pausingRunId != "" and stopProofClearsPausing("r2", pausingRunId)
    val pausingAfter = if (clearPausing) "" else pausingRunId
    val pausingBad = clearPausing and pausingRunId != "r2"
    all {
      mailbox.length() == 0,
      pausingRunId == "r1",
      runs.get("r2").phase == Pending,
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepClaims,
      keepHeldClaims, keepReservations, keepHandoffs,
      pausingRunId' = pausingAfter,
      violations' = violations.union(if (pausingBad) Set("pausing_cleared_unlawfully") else Set()),
    }
  }

  // Like Steering.start_turn, a warm continuation starts a new turn under the
  // original live run and process fence; it does not rebind the writer or its epoch.
  action verified_continuation_for(runId: str, fault: str): bool = {
    val before = runs.get(runId)
    val c = claims.get("wt1")
    val f = faultedFence(runId, before, fault)
    val accepted = continuationOwnsClaim(c, f) and graceNewWorkAllows(before, clock) and
      before.runtimeEpoch == currentEpoch.get(instanceOf(runId)) and not(revokedInstances.contains(instanceOf(runId)))
    val unauthorized = c.ownerRunId != runId or hasStopMarker(c) or f.claimId != c.ownerFence.claimId or
      f.generation != c.ownerFence.generation or f.runtimeEpoch != c.ownerFence.runtimeEpoch
    all {
      before.phase == Active, accessModeOf(runId) == "writer", not(c.warmTurn),
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepHeldClaims, keepPausingRunId, keepReservations, keepHandoffs,
      claims' = if (accepted) claims.set("wt1", { ...c, warmTurn: true }) else claims,
      violations' = violations.union(if (accepted and unauthorized) Set("claim_cleared_unlawful") else Set())
        .union(if (accepted and clock > leaseExpiry(before)) Set("grace_new_work", "non_terminal_expired") else Set()),
    }
  }

  action verified_continuation: bool = {
    nondet runId = oneOf(WriterRuns)
    nondet fault = oneOf(Set("none", "claim", "generation", "runtime_epoch"))
    all { mailbox.length() == 0, verified_continuation_for(runId, fault) }
  }

  action initiate_switch_for(switchId: str, toProfile: str): bool = {
    val c = claims.get("wt1")
    val accepted = initiateSwitchError(switchId, "r1", c, handoffs) == ""
    val newHandoff: Handoff = { state: "pending", fromRunId: "r1", toProfile: toProfile, fromFence: c.ownerFence,
      interrupted: false, durableStopReceipt: false, stopProofGeneration: 0, stopProofWaitStopped: false, targetStarted: false }
    all {
      c.ownerRunId == "r1",
      runs.get("r1").phase == Active,
      admissionTickAllows(clock),
      not(runs.get("r1").progressed), runs.get("r1").terminalTransitionId == "",
      not(SwitchIds.exists(s => handoffs.get(s).state == "completed" or handoffs.get(s).state == "aborted")),
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepHeldClaims,
      keepPausingRunId, keepReservations,
      claims' = if (accepted) claims.set("wt1", { ...endWarmTurn(c), activeSwitchId: switchId, fencedUntilStopOfRunId: "r1" }) else claims,
      handoffs' = if (accepted) handoffs.set(switchId, newHandoff) else handoffs,
    }
  }

  action initiate_switch: bool = {
    nondet switchId = oneOf(SwitchIds)
    // Switch IDs are interchangeable before the first initiation. Keep s2 as a competing ID.
    // Peer inst2 (wt2) is disjoint from wt1 handoffs; keep switch exploration on the unclaimed-peer slice.
    all { claims.get("wt2").ownerRunId == "", switchId == "s1" or handoffs.get("s1").state != "", initiate_switch_for(switchId, "claude_code") }
  }

  action record_stop_proof_for(switchId: str, proofKind: str): bool = {
    val h = handoffs.get(switchId)
    all { h.state == "pending", keepMailbox, apply_switch_stop(switchId, makeStopProof(h.fromFence, proofKind)) }
  }

  action apply_switch_stop(switchId: str, proof: StopProof): bool = {
    val h = handoffs.get(switchId)
    val c = claims.get("wt1")
    val revoked = h.fromRunId != "" and revokedInstances.contains(instanceOf(h.fromRunId))
    val blocked = h.fromRunId != "" and instanceRevocationBlocks(instanceOf(h.fromRunId), revokedInstances)
    val apply = h.state == "pending" and not(blocked) and recordStopProofErrorAt(h, c, proof, clock) == ""
    val newHandoff: Handoff = { ...h, state: "stop_proven", interrupted: false, durableStopReceipt: lateReconnectStopReceiptDurable(proof, clock),
      stopProofGeneration: proof.generation, stopProofWaitStopped: proof.waitStopped }
    val clearedClaim: Claim = { ...clearedOwner(c), activeSwitchId: switchId }
    val unlawful = apply and (c.activeSwitchId != switchId or wrongStopOwner(c, h.fromRunId, proof))
    val pausingAfter = if (apply) (if (stopProofClearsPausing(h.fromRunId, pausingRunId)) "" else pausingRunId) else pausingRunId
    val pausingBad = apply and pausingRunId != "" and pausingAfter == "" and pausingRunId != h.fromRunId
    all {
      keepClock, keepRuns, keepCurrentEpoch, keepRevoked, keepReservations,
      claims' = if (apply) claims.set("wt1", clearedClaim) else claims,
      heldClaims' = if (apply) heldClaims.set(h.fromRunId, "") else heldClaims,
      pausingRunId' = pausingAfter,
      handoffs' = if (apply) handoffs.set(switchId, newHandoff) else handoffs,
      violations' = violations.union(if (unlawful) Set("claim_cleared_unlawful") else Set())
        .union(if (pausingBad) Set("pausing_cleared_unlawfully") else Set())
        .union(if (apply and revoked) Set("revoked") else Set()),
    }
  }

  action record_stop_proof: bool = {
    nondet switchId = oneOf(SwitchIds)
    nondet proofKind = oneOf(Set("valid", "stale", "unproven"))
    all { record_stop_proof_for(switchId, proofKind) }
  }

  action complete_switch_for(switchId: str, outcome: str): bool = {
    val h = handoffs.get(switchId)
    val c = claims.get("wt1")
    val revoked = h.fromRunId != "" and revokedInstances.contains(instanceOf(h.fromRunId))
    val blocked = h.fromRunId != "" and instanceRevocationBlocks(instanceOf(h.fromRunId), revokedInstances)
    val accepted = not(blocked) and completeSwitchError(h, c, switchId, outcome) == ""
    val completedHandoff: Handoff = { ...h, state: outcome, interrupted: false }
    val clearedClaim = { ...c, activeSwitchId: "", fencedUntilStopOfRunId: "" }
    all {
      h.state == "pending" or h.state == "stop_proven",
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepHeldClaims,
      keepPausingRunId, keepReservations,
      claims' = if (accepted) claims.set("wt1", clearedClaim) else claims,
      handoffs' = if (accepted) handoffs.set(switchId, completedHandoff) else handoffs,
      violations' = if (accepted and revoked) violations.union(Set("revoked")) else violations,
    }
  }

  action complete_switch: bool = {
    nondet switchId = oneOf(SwitchIds)
    nondet outcome = oneOf(Set("completed", "aborted"))
    all { mailbox.length() == 0 or (handoffs.get(switchId).state == "stop_proven" and outcome == "completed"), complete_switch_for(switchId, outcome) }
  }

  action switch_disconnect_for(switchId: str): bool = {
    val h = handoffs.get(switchId)
    val c = claims.get("wt1")
    val cAfter = if (disconnectKeepsFence(switchId, h, c)) c else clearStopMarker(c)
    all {
      h.state == "pending",
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepHeldClaims,
      keepPausingRunId, keepReservations,
      claims' = claims.set("wt1", cAfter),
      handoffs' = handoffs.set(switchId, { ...h, interrupted: true }),
    }
  }

  action switch_disconnect: bool = {
    nondet switchId = oneOf(SwitchIds)
    all { switch_disconnect_for(switchId) }
  }

  action switch_timeout_for(switchId: str): bool = {
    val h = handoffs.get(switchId)
    val c = claims.get("wt1")
    val cAfter = if (disconnectKeepsFence(switchId, h, c)) c else clearStopMarker(c)
    all {
      h.state == "pending",
      keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepHeldClaims,
      keepPausingRunId, keepReservations,
      claims' = claims.set("wt1", cAfter),
      handoffs' = handoffs.set(switchId, { ...h, interrupted: true }),
    }
  }

  action switch_timeout: bool = {
    nondet switchId = oneOf(SwitchIds)
    all { switch_timeout_for(switchId) }
  }

  action wait_at_bound: bool = all {
    clock == MaxClock,
    keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims,
    keepHeldClaims, keepPausingRunId, keepReservations, keepHandoffs,
  }

  action hold: bool = all {
    keepClock, keepRuns, keepMailbox, keepCurrentEpoch, keepRevoked, keepViolations, keepClaims,
    keepHeldClaims, keepPausingRunId, keepReservations, keepHandoffs,
  }

  action step: bool = any {
    admit_writer, admit_reader, admit_peer_instance, release_peer_instance,
    crash_requeue, advance_clock, daemon_restart, revoke_instance,
    attempt_progress_valid, attempt_progress_reader, attempt_progress_fault,
    attempt_terminal_valid, attempt_terminal_fault, authorize_new_work,
    send_message, duplicate_message, drop_message, deliver_message,
    publish_reply, hold_stale_reply, pause_take_over, relay_reserve, relay_release,
    release_claim, non_owner_stop_probe, verified_continuation, initiate_switch, record_stop_proof,
    complete_switch, switch_disconnect, switch_timeout, wait_at_bound,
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
  invariant InvWriterMutualExclusion =
    not(heldClaims.get("r1") == "wt1" and heldClaims.get("r2") == "wt1") and
    not(heldClaims.get("r3") == "wt1") and not(heldClaims.get("r5") == "wt1") and
    peerOwnershipConsistent(claims.get("wt2"), heldClaims.get("r4")) and
    (claims.get("wt1").ownerRunId == "" or
      (claims.get("wt1").ownerRunId == "r1" and heldClaims.get("r1") == "wt1") or
       (claims.get("wt1").ownerRunId == "r2" and heldClaims.get("r2") == "wt1"))
  invariant InvReadonlyNeverBlockedOrClaims =
    heldClaims.get("r3") == "" and heldClaims.get("r5") == "" and
    claims.get("wt1").ownerRunId != "r3" and claims.get("wt1").ownerRunId != "r5" and
    not(violations.contains("readonly_blocked"))
  invariant InvClaimSurvivesOutcomes = not(violations.contains("claim_lost_on_outcome"))
  invariant InvClaimClearedOnlyByAuthority = not(violations.contains("claim_cleared_unlawful"))
  invariant InvPausingClearedOnlyByStopProof = not(violations.contains("pausing_cleared_unlawfully"))
  invariant InvReservedAdmitsNoWriter =
    Worktrees.forall(wt => not(reservations.get(wt)) or
      (claims.get(wt).ownerRunId == "" and WriterRuns.forall(r => heldClaims.get(r) != wt)))
  invariant InvGraceNeverClearsStopMarker = not(violations.contains("grace_clears_stop_marker"))
  invariant InvTargetNeedsStopReceipt = SwitchIds.forall(s => targetStartVerified(s, handoffs))
  invariant InvSwitchBlockedAcrossDisconnect = SwitchIds.forall(s => switchBlocked(s, handoffs, claims.get("wt1")))
  invariant InvStaleGenerationNoAdvance = SwitchIds.forall(s => staleGenerationSafe(s, handoffs))
  invariant InvOneActiveSwitch = activeSwitchCountAtMostOne(SwitchIds, handoffs)

  run revokedCompleteSwitchBlockedTest = {
    init
      .then(admit_writer_for("r1"))
      .then(initiate_switch_for("s1", "claude_code"))
      .then(record_stop_proof_for("s1", "valid"))
      .then(advance_clock_for(19))
      .then(all { assert(claims.get("wt1").activeSwitchId == "s1"), assert(handoffs.get("s1").state == "stop_proven"), hold })
      .then(revoke_instance_for("inst1"))
      .then(complete_switch_for("s1", "completed"))
      .then(all { assert(handoffs.get("s1").state == "stop_proven"), assert(claims.get("wt1").activeSwitchId == "s1"), assert(violations == Set()), hold })
  }
}
