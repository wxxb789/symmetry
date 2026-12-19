module run_fence_witnesses {
  import run_fence.* from "./run_fence"

  // Recorded step observation for the Elixir conformance replay: instrumentation only,
  // never consulted by any transition policy.
  type StepRecord = {
    stepAction: str,
    runId: str,
    instanceId: str,
    credentialKind: str,
    fence: Fence,
    fault: str,
    tid: str,
    digest: str,
    outcome: str,
    error: str,
  }

  pure val emptyStep: StepRecord = {
    stepAction: "",
    runId: "",
    instanceId: "",
    credentialKind: "",
    fence: emptyFence,
    fault: "",
    tid: "",
    digest: "",
    outcome: "",
    error: "",
  }

  // Witness instrumentation shadows no transition policy: every wrapper action calls the
  // same parameterized core action and records the observed branch for reachability targets.
  pure def progressWitnessCode(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    now: int,
    res: Decision,
    epochs: str -> int,
  ): str =
    if (res.error == "credential_revoked" and before.phase == Active and fullFenceMatch(runId, before, fence) and
        credentialOwnsRun(runId, before, cred) and cred.kind == "run_token" and now <= leaseExpiry(before) and
        not(before.progressed) and epochs.get(instanceOf(runId)) == before.runtimeEpoch)
      "witness_revocation_rejected"
    else if (res.error == "ownership_lost" and before.phase == Active and fence.generation < before.generation and
        fence.runtimeEpoch == before.runtimeEpoch and epochs.get(instanceOf(runId)) == before.runtimeEpoch)
      "witness_superseded_generation"
    else if (res.error == "ownership_lost" and before.phase == Active and fullFenceMatch(runId, before, fence) and
        credentialOwnsRun(runId, before, cred) and epochs.get(instanceOf(runId)) > before.runtimeEpoch)
      "witness_superseded_runtime_epoch"
    else if (res.error == "lease_expired" and before.phase == Active and fullFenceMatch(runId, before, fence) and
        credentialOwnsRun(runId, before, cred) and now > leaseExpiry(before) and not(before.progressed) and
        epochs.get(instanceOf(runId)) == before.runtimeEpoch)
      "witness_non_terminal_lease_expired"
    else "none"

  pure def terminalWitnessCode(
    runId: str,
    before: Run,
    fence: Fence,
    cred: Credential,
    tid: str,
    digest: str,
    now: int,
    res: Decision,
    epochs: str -> int,
  ): str = {
    val exactStored = before.terminalTransitionId == tid and before.terminalBodyDigest == digest
    val wouldAuthorize =
      before.phase == Active and fullFenceMatch(runId, before, fence) and credentialOwnsRun(runId, before, cred) and
      not(runTokenDroppedByRestart(runId, before, cred, epochs)) and terminalWindowAllows(before, now) and
      before.terminalTransitionId == ""
    if (res.error == "credential_revoked" and wouldAuthorize)
      "witness_revocation_rejected"
    else if (res.error == "terminal_grace_expired" and before.phase == Active and fullFenceMatch(runId, before, fence) and
        credentialOwnsRun(runId, before, cred) and not(runTokenDroppedByRestart(runId, before, cred, epochs)) and
        before.terminalTransitionId == "" and now > leaseDeadline(before))
      "witness_terminal_grace_expired"
    else if (res.error == "idempotency_conflict" and before.terminalTransitionId == tid and before.terminalBodyDigest != digest and
        fullFenceMatch(runId, before, fence) and credentialOwnsRun(runId, before, cred) and
        not(runTokenDroppedByRestart(runId, before, cred, epochs)))
      "witness_idempotency_conflict"
    else if (res.error == "terminal_already_settled" and before.terminalTransitionId != "" and before.terminalTransitionId != tid and
        fullFenceMatch(runId, before, fence) and credentialOwnsRun(runId, before, cred) and
        not(runTokenDroppedByRestart(runId, before, cred, epochs)))
      "witness_terminal_already_settled"
    else if (res.error == "ownership_lost" and before.phase == Active and fence.generation < before.generation and
        fence.runtimeEpoch == before.runtimeEpoch and epochs.get(instanceOf(runId)) == before.runtimeEpoch)
      "witness_superseded_generation"
    else if (res.outcome == "accepted" and windowOf(before, now) == "grace" and before.phase == Active and
        fullFenceMatch(runId, before, fence) and credentialOwnsRun(runId, before, cred) and
        not(runTokenDroppedByRestart(runId, before, cred, epochs)) and before.terminalTransitionId == "")
      "witness_lease_expiry_in_grace"
    else if (res.outcome == "replayed" and windowOf(before, now) == "after_grace" and cred.kind == "run_token" and
        epochs.get(instanceOf(runId)) == before.runtimeEpoch and before.phase == Settled and exactStored and
        res.storedBody == before.terminalBodyDigest and fullFenceMatch(runId, before, fence))
      "witness_exact_replay_after_grace"
    else if (res.outcome == "replayed" and cred.kind == "instance_token" and before.phase == Settled and
        before.terminalSettledEpoch == before.runtimeEpoch and epochs.get(instanceOf(runId)) > before.runtimeEpoch and
        fence.runtimeEpoch == before.runtimeEpoch and fullFenceMatch(runId, before, fence) and exactStored and
        res.storedBody == before.terminalBodyDigest)
      "witness_restart_instance_token_replay"
    else "none"
  }

  var lastCode: str
  var lastStep: StepRecord

  action init_w: bool = all {
    init,
    lastCode' = "init",
    lastStep' = emptyStep,
  }

  action admit_next_w: bool = {
    val before = runs.get("r1")
    all {
      admit_next_for("r1"),
      lastCode' = if (before.generation + 1 == 2) "witness_generation_two_retry" else "none",
      lastStep' = {
        ...emptyStep,
        stepAction: "admit_next",
        runId: "r1",
        instanceId: instanceOf("r1"),
        credentialKind: "instance_token",
        outcome: "accepted",
      },
    }
  }

  action crash_requeue_w: bool = {
    all {
      crash_requeue_for("r1"),
      lastCode' = "none",
      lastStep' = {
        ...emptyStep,
        stepAction: "crash_requeue",
        runId: "r1",
        instanceId: instanceOf("r1"),
        outcome: "accepted",
      },
    }
  }

  action advance_clock_w: bool = {
    nondet tick = oneOf(ClockTicks)
    all {
      runs.get("r1").phase != Pending,
      advance_clock_for(tick),
      lastCode' = "none",
      lastStep' = {
        ...emptyStep,
        stepAction: "advance_clock",
        runId: "r1",
        instanceId: instanceOf("r1"),
        outcome: "accepted",
      },
    }
  }

  action daemon_restart_w: bool = {
    val before = runs.get("r1")
    all {
      before.phase != Pending,
      daemon_restart_for("inst1"),
      lastCode' = "none",
      lastStep' = {
        ...emptyStep,
        stepAction: "daemon_restart",
        runId: "r1",
        instanceId: "inst1",
        outcome: "accepted",
      },
    }
  }

  action revoke_instance_w: bool = {
    val before = runs.get("r1")
    all {
      before.phase == Active,
      revoke_instance_for("inst1"),
      lastCode' = "none",
      lastStep' = {
        ...emptyStep,
        stepAction: "revoke_instance",
        runId: "r1",
        instanceId: "inst1",
        outcome: "accepted",
      },
    }
  }

  action attempt_progress_valid_w: bool = {
    val before = runs.get("r1")
    val fence = currentFence("r1", before)
    val cred = makeCredential("r1", before, "run_token")
    val res = progressDecision("r1", before, fence, cred, clock, currentEpoch, revokedInstances)
    all {
      attempt_progress_valid_for("r1", "run_token"),
      lastCode' = progressWitnessCode("r1", before, fence, cred, clock, res, currentEpoch),
      lastStep' = {
        ...emptyStep,
        stepAction: "progress",
        runId: "r1",
        instanceId: fence.instanceId,
        credentialKind: "run_token",
        fence: fence,
        outcome: res.outcome,
        error: res.error,
      },
    }
  }

  action attempt_progress_fault_w: bool = {
    val before = runs.get("r1")
    val fence = faultedFence("r1", before, "generation")
    val cred = makeCredential("r1", before, "run_token")
    val res = progressDecision("r1", before, fence, cred, clock, currentEpoch, revokedInstances)
    all {
      before.generation == MaxGeneration,
      attempt_progress_fault_for("r1", "generation"),
      lastCode' = progressWitnessCode("r1", before, fence, cred, clock, res, currentEpoch),
      lastStep' = {
        ...emptyStep,
        stepAction: "progress",
        runId: "r1",
        instanceId: fence.instanceId,
        credentialKind: "run_token",
        fence: fence,
        fault: "generation",
        outcome: res.outcome,
        error: res.error,
      },
    }
  }

  action attempt_terminal_valid_w: bool = {
    val credKind = if (currentEpoch.get("inst1") == runs.get("r1").runtimeEpoch) "run_token" else "instance_token"
    nondet tid = oneOf(TerminalIds)
    nondet bodyState = oneOf(BodyStates)
    val before = runs.get("r1")
    val fence = currentFence("r1", before)
    val cred = makeCredential("r1", before, credKind)
    val digest = bodyDigest(tid, bodyState)
    val res = terminalDecision("r1", before, fence, cred, tid, digest, clock, currentEpoch, revokedInstances)
    all {
      attempt_terminal_valid_for("r1", credKind, tid, bodyState),
      lastCode' = terminalWitnessCode("r1", before, fence, cred, tid, digest, clock, res, currentEpoch),
      lastStep' = {
        ...emptyStep,
        stepAction: "terminal",
        runId: "r1",
        instanceId: fence.instanceId,
        credentialKind: credKind,
        fence: fence,
        tid: tid,
        digest: digest,
        outcome: res.outcome,
        error: res.error,
      },
    }
  }

  action wait_at_bound_w: bool = all {
    wait_at_bound,
    lastCode' = lastCode,
    lastStep' = {
      ...emptyStep,
      stepAction: "wait_at_bound",
      runId: "r1",
      instanceId: instanceOf("r1"),
      outcome: "accepted",
    },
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
      currentEpoch' = currentEpoch,
      revokedInstances' = revokedInstances,
      violations' = violations,
      lastCode' = lastCode,
      lastStep' = lastStep,
    })
  }
}
