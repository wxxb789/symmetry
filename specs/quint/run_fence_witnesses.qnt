module run_fence_witnesses {
  import run_fence.* from "./run_fence"

  // Witness instrumentation shadows no transition policy: every wrapper action calls the
  // same parameterized core action and records the observed branch for reachability targets.
  pure def progressWitnessCode(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    res: Decision,
  ): str =
    if (res.error == "credential_revoked") "witness_revocation_rejected"
    else if (res.error == "ownership_lost" and fence.generation < before.generation) "witness_superseded_generation"
    else if (res.error == "ownership_lost" and fence.runtimeEpoch < before.runtimeEpoch) "witness_superseded_runtime_epoch"
    else if (res.error == "lease_expired") "witness_non_terminal_lease_expired"
    else "none"

  pure def terminalWitnessCode(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    res: Decision,
    restartedInstances: Set[str],
  ): str =
    if (res.error == "credential_revoked") "witness_revocation_rejected"
    else if (res.error == "terminal_grace_expired") "witness_terminal_grace_expired"
    else if (res.error == "idempotency_conflict") "witness_idempotency_conflict"
    else if (res.error == "terminal_already_settled") "witness_terminal_already_settled"
    else if (res.error == "ownership_lost" and fence.generation < before.generation) "witness_superseded_generation"
    else if (res.error == "ownership_lost" and fence.runtimeEpoch < before.runtimeEpoch) "witness_superseded_runtime_epoch"
    else if (res.outcome == "accepted" and windowOf(before, now) == "grace") "witness_lease_expiry_in_grace"
    else if (res.outcome == "replayed" and windowOf(before, now) == "after_grace") "witness_exact_replay_after_grace"
    else if (res.outcome == "replayed" and cred.kind == "instance_token" and restartedInstances.contains(instanceOf(runId))) "witness_restart_instance_token_replay"
    else "none"

  var lastCode: str

  action init_w: bool = all {
    init,
    lastCode' = "init",
  }

  action admit_next_w: bool = {
    nondet runId = oneOf(RunIds)
    val before = runs.get(runId)
    val nextGen = before.generation + 1
    all {
      admit_next_for(runId),
      lastCode' = if (nextGen == 2) "witness_generation_two_retry" else "none",
    }
  }

  action crash_requeue_w: bool = {
    nondet runId = oneOf(RunIds)
    all {
      crash_requeue_for(runId),
      lastCode' = "none",
    }
  }

  action advance_clock_w: bool = {
    nondet tick = oneOf(ClockTicks)
    all {
      advance_clock_for(tick),
      lastCode' = "none",
    }
  }

  action daemon_restart_w: bool = {
    nondet inst = oneOf(Instances)
    all {
      daemon_restart_for(inst),
      lastCode' = "none",
    }
  }

  action revoke_instance_w: bool = {
    nondet inst = oneOf(Instances)
    all {
      revoke_instance_for(inst),
      lastCode' = "none",
    }
  }

  action attempt_progress_valid_w: bool = {
    nondet runId = oneOf(RunIds)
    nondet credKind = oneOf(CredentialKinds)
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val res = progressDecision(runId, before, fence, cred, clock, revokedInstances)
    all {
      attempt_progress_valid_for(runId, credKind),
      lastCode' = progressWitnessCode(runId, before, fence, cred, clock, res),
    }
  }

  action attempt_progress_fault_w: bool = {
    nondet runId = oneOf(RunIds)
    nondet fault = oneOf(FenceFaults)
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val res = progressDecision(runId, before, fence, cred, clock, revokedInstances)
    all {
      attempt_progress_fault_for(runId, fault),
      lastCode' = progressWitnessCode(runId, before, fence, cred, clock, res),
    }
  }

  action attempt_terminal_valid_w: bool = {
    nondet runId = oneOf(RunIds)
    nondet credKind = oneOf(CredentialKinds)
    nondet tid = oneOf(TerminalIds)
    nondet bodyState = oneOf(BodyStates)
    val before = runs.get(runId)
    val fence = currentFence(runId, before)
    val cred = makeCredential(runId, before, credKind)
    val digest = bodyDigest(tid, bodyState)
    val res = terminalDecision(runId, before, fence, cred, tid, digest, clock, revokedInstances)
    all {
      attempt_terminal_valid_for(runId, credKind, tid, bodyState),
      lastCode' = terminalWitnessCode(runId, before, fence, cred, clock, res, restartedInstances),
    }
  }

  action attempt_terminal_fault_w: bool = {
    nondet runId = oneOf(RunIds)
    nondet fault = oneOf(FenceFaults)
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val digest = bodyDigest("t1", "ok")
    val res = terminalDecision(runId, before, fence, cred, "t1", digest, clock, revokedInstances)
    all {
      attempt_terminal_fault_for(runId, fault),
      lastCode' = terminalWitnessCode(runId, before, fence, cred, clock, res, restartedInstances),
    }
  }

  action send_message_w: bool = {
    nondet msgKind = oneOf(MessageKinds)
    all {
      send_message_for(msgKind),
      lastCode' = "none",
    }
  }

  action duplicate_message_w: bool = {
    nondet idx = oneOf(Set(0, 1))
    all {
      duplicate_message_for(idx),
      lastCode' = "none",
    }
  }

  action drop_message_w: bool = {
    nondet idx = oneOf(Set(0, 1))
    all {
      drop_message_for(idx),
      lastCode' = "none",
    }
  }

  action deliver_message_w: bool = {
    nondet idx = oneOf(Set(0, 1))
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
    val nextCode =
      if (req.kind == "terminal")
        terminalWitnessCode("r1", before, fence, cred, clock, res, restartedInstances)
      else
        progressWitnessCode("r1", before, fence, cred, clock, res)
    all {
      deliver_message_for(idx),
      lastCode' = if (inBounds) nextCode else "none",
    }
  }

  action wait_at_bound_w: bool = all {
    wait_at_bound,
    lastCode' = lastCode,
  }

  action step_w: bool = any {
    admit_next_w,
    crash_requeue_w,
    advance_clock_w,
    daemon_restart_w,
    revoke_instance_w,
    attempt_progress_valid_w,
    attempt_progress_fault_w,
    attempt_terminal_valid_w,
    attempt_terminal_fault_w,
    send_message_w,
    duplicate_message_w,
    drop_message_w,
    deliver_message_w,
    wait_at_bound_w,
  }

  val WitnessLeaseExpiryInGrace: bool = lastCode == "witness_lease_expiry_in_grace"
  val WitnessTerminalGraceExpired: bool = lastCode == "witness_terminal_grace_expired"
  val WitnessExactReplayAfterGrace: bool = lastCode == "witness_exact_replay_after_grace"
  val WitnessIdempotencyConflict: bool = lastCode == "witness_idempotency_conflict"
  val WitnessSecondTerminalSettled: bool = lastCode == "witness_terminal_already_settled"
  val WitnessNonTerminalLeaseExpired: bool = lastCode == "witness_non_terminal_lease_expired"
  val WitnessSupersededGeneration: bool = lastCode == "witness_superseded_generation"
  val WitnessGenerationTwoRetry: bool = lastCode == "witness_generation_two_retry"
  val WitnessRestartInstanceTokenReplay: bool = lastCode == "witness_restart_instance_token_replay"
  val WitnessRevocationRejected: bool = lastCode == "witness_revocation_rejected"
  val WitnessSupersededRuntimeEpoch: bool = lastCode == "witness_superseded_runtime_epoch"

  run witnessInitTest = {
    init_w.then(all {
      assert(clock == 0),
      assert(not(WitnessLeaseExpiryInGrace)),
      clock' = clock,
      runs' = runs,
      mailbox' = mailbox,
      revokedInstances' = revokedInstances,
      restartedInstances' = restartedInstances,
      violations' = violations,
      lastCode' = lastCode,
    })
  }
}
