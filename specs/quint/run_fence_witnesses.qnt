module run_fence_witnesses {
  import run_fence.* from "./run_fence"

  // The replay's restart drops only a local token. Durable state stays owned by Control.
  type StepRecord = {
    stepAction: str,
    runId: str,
    credentialKind: str,
    fence: Fence,
    tid: str,
    digest: str,
  }

  pure val emptyStep: StepRecord = {
    stepAction: "", runId: "", credentialKind: "", fence: emptyFence, tid: "", digest: "",
  }

  var lastStep: StepRecord
  // Rejections leave durable run state unchanged; retain the decision's reply.
  var lastReply: { outcome: str, error: str }
  pure val accepted = { outcome: "accepted", error: "" }

  action init_w: bool = all {
    init,
    lastStep' = emptyStep,
    lastReply' = accepted,
  }

  action admit_next_w(runId: str): bool = {
    val before = runs.get(runId)
    val fence = currentFence(runId, { ...before, generation: before.generation + 1 })
    all {
      // Search one admitted run per trace. The witnesses select both instances.
      RunIds.forall(id => runs.get(id).phase == Pending),
      admit_next_for(runId),
      lastStep' = { ...emptyStep, stepAction: "admit_next", runId: runId, fence: fence },
      lastReply' = accepted,
    }
  }

  action clock_w: bool = {
    nondet tick = oneOf(ClockTicks)
    all {
      advance_clock_for(tick),
      lastStep' = { ...emptyStep, stepAction: "advance_clock" },
      lastReply' = accepted,
    }
  }

  action revoke_w(runId: str): bool = all {
    runs.get(runId).phase == Active,
    revoke_instance_for(instanceOf(runId)),
    lastStep' = { ...emptyStep, stepAction: "revoke_instance", runId: runId },
    lastReply' = accepted,
  }

  action restart_w(runId: str): bool = all {
    runs.get(runId).phase == Settled,
    daemon_restart_for(instanceOf(runId), true),
    lastStep' = { ...emptyStep, stepAction: "daemon_restart", runId: runId },
    lastReply' = accepted,
  }

  action progress_w(runId: str, fault: str): bool = {
    val before = runs.get(runId)
    val fence = faultedFence(runId, before, fault)
    val cred = makeCredential(runId, before, "run_token")
    val res = progressDecision(runId, before, fence, cred, clock, revokedInstances)
    all {
      not(before.progressed),
      if (fault == "") attempt_progress_valid_for(runId, "run_token") else attempt_progress_fault_for(runId, fault),
      lastStep' = { ...emptyStep, stepAction: "progress", runId: runId, credentialKind: cred.kind, fence: fence },
      lastReply' = { outcome: res.outcome, error: res.error },
    }
  }

  action terminal_w(runId: str): bool = {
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
      lastStep' = {
        ...emptyStep, stepAction: "terminal", runId: runId, credentialKind: credKind, fence: fence, tid: tid, digest: digest,
      },
      lastReply' = { outcome: res.outcome, error: res.error },
    }
  }

  action step_w: bool = any {
    clock_w,
    {
      nondet runId = oneOf(RunIds)
      any {
        admit_next_w(runId),
        revoke_w(runId),
        restart_w(runId),
        progress_w(runId, ""),
        progress_w(runId, "generation"),
        progress_w(runId, "runtime_epoch"),
        terminal_w(runId),
      }
    },
  }

  val lastRun: Run = runs.get(if (lastStep.runId == "r2") "r2" else "r1")
  val WitnessLeaseExpiryInGrace: bool = lastStep.stepAction == "terminal" and lastReply.outcome == "accepted" and
    windowOf(lastRun, clock) == "grace"
  val WitnessTerminalGraceExpired: bool = lastReply.error == "terminal_grace_expired"
  val WitnessExactReplayAfterGrace: bool = lastReply.outcome == "replayed" and lastStep.credentialKind == "run_token" and
    windowOf(lastRun, clock) == "after_grace"
  val WitnessIdempotencyConflict: bool = lastReply.error == "idempotency_conflict"
  val WitnessSecondTerminalSettled: bool = lastReply.error == "terminal_already_settled"
  val WitnessNonTerminalLeaseExpired: bool = lastStep.runId == "r2" and lastReply.error == "lease_expired"
  val WitnessWrongGeneration: bool = lastReply.error == "ownership_lost" and lastStep.fence.generation != lastRun.generation
  val WitnessWrongRuntimeEpoch: bool = lastReply.error == "ownership_lost" and lastStep.fence.runtimeEpoch != lastRun.runtimeEpoch
  val WitnessProgressAtExpiry: bool = lastStep.runId == "r1" and lastStep.stepAction == "progress" and
    lastReply.outcome == "accepted" and clock == leaseExpiry(lastRun)
  val WitnessInstanceTokenReplay: bool = lastReply.outcome == "replayed" and lastStep.credentialKind == "instance_token" and
    lostRunTokens.contains(lastStep.runId) and windowOf(lastRun, clock) == "after_grace"
  val WitnessRevocationRejected: bool = lastReply.error == "credential_revoked" and
    lastStep.fence == currentFence(lastStep.runId, lastRun) and windowOf(lastRun, clock) == "live"
}
