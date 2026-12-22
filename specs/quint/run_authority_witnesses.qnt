module run_authority_witnesses {
  import run_authority.* from "./run_authority"
  import run_authority_lib.* from "./run_authority_lib"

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
    switchId: str,
    toProfile: str,
    switchOutcome: str,
    proofKind: str,
    proofGeneration: int,
    proofWaitStopped: bool,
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
    switchId: "",
    toProfile: "",
    switchOutcome: "",
    proofKind: "",
    proofGeneration: 0,
    proofWaitStopped: false,
  }

  var witnessMode: str
  var witnessLog: Set[str]
  var lastCode: str
  var lastStep: StepRecord

  pure def baseProofFor(c: Claim): StopProof = {
    waitStopped: true,
    osMechanism: "windows_job_object",
    claimId: c.ownerFence.claimId,
    generation: c.ownerFence.generation,
    runtimeEpoch: c.ownerFence.runtimeEpoch,
  }

  pure def proofForKind(c: Claim, kind: str): StopProof = {
    val base = baseProofFor(c)
    if (kind == "stale") staleProofFor(c, base)
    else if (kind == "unproven") unprovenProofFor(c, base)
    else base
  }

  action recordStep(ok: bool, code: str, step: StepRecord, log: Set[str]): bool = all {
    ok,
    lastCode' = code,
    lastStep' = step,
    witnessMode' = witnessMode,
    witnessLog' = log,
  }

  action init_w: bool = {
    nondet mode = oneOf(Set("contention", "reserved", "claim_survives", "pausing", "seed_b", "disconnect", "stale", "peer_claim"))
    all {
      init,
      witnessMode' = mode,
      witnessLog' = Set(),
      lastCode' = "init",
      lastStep' = emptyStep,
    }
  }

  action contention_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "contention", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("r1_admitted")),
    }
  }

  action contention_admit_r2: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "contention", witnessLog.contains("r1_admitted"), not(witnessLog.contains("r2_done")),
      runs.get("r2").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r2"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r2", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("r2_done"))),
    }
  }

  action contention_admit_r3: bool = {
    val error = readerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "contention", witnessLog.contains("r2_done"), not(witnessLog.contains("r3_done")),
      ReadonlyRuns.contains("r3"), runs.get("r3").phase == Pending, admissionTickAllows(clock),
      admit_reader_for("r3"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_reader", runId: "r3", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("r3_done"))),
    }
  }

  action contention_admit_r5: bool = {
    val error = readerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "contention", witnessLog.contains("r3_done"), not(witnessLog.contains("r5_done")),
      ReadonlyRuns.contains("r5"), runs.get("r5").phase == Pending, admissionTickAllows(clock),
      admit_reader_for("r5"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_reader", runId: "r5", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("r5_done"))),
    }
  }

  action contention_progress_r3: bool = {
    val before = runs.get("r3")
    val fence = currentFence("r3", before)
    val cred = makeCredential("r3", before, "run_token")
    val res = progressDecision("r3", before, fence, cred, clock, currentEpoch, revokedInstances)
    val code =
      if (res.outcome == "accepted" and claims.get("wt1").ownerRunId == "r1" and
          heldClaims.get("r1") == "wt1" and heldClaims.get("r3") == "" and
          runs.get("r5").phase == Active and heldClaims.get("r5") == "")
        "witness_writer_contention_readers_proceed"
      else "none"
    all {
      witnessMode == "contention", witnessLog.contains("r5_done"), not(witnessLog.contains("done")),
      runs.get("r3").phase == Active,
      attempt_progress_valid_for("r3", "run_token"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "progress", runId: "r3", instanceId: "inst1",
        credentialKind: "run_token", fence: fence, outcome: res.outcome, error: res.error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action reserved_relay_reserve: bool = all {
    witnessMode == "reserved", witnessLog == Set(),
    not(reservations.get("wt1")), writerClaimAvailable(claims.get("wt1")),
    relay_reserve_for("wt1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "relay_reserve", runId: "", instanceId: "inst1", outcome: "accepted",
    }, Set("reserved")),
  }

  action reserved_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    val code =
      if (not(accepted) and error == "worktree_claimed" and reservations.get("wt1"))
        "witness_reserved_rejects_writer"
      else "none"
    all {
      witnessMode == "reserved", witnessLog.contains("reserved"), not(witnessLog.contains("rejected")),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("rejected"))),
    }
  }

  action claim_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "claim_survives", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("admitted")),
    }
  }

  action claim_publish_reply: bool = all {
    witnessMode == "claim_survives", witnessLog.contains("admitted"), not(witnessLog.contains("published")),
    runs.get("r1").phase == Active, claims.get("wt1").ownerRunId == "r1",
    publish_reply_for("r1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "publish_reply", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("published"))),
  }

  action claim_hold_stale_reply: bool = all {
    witnessMode == "claim_survives", witnessLog.contains("published"), not(witnessLog.contains("held")),
    runs.get("r1").phase == Active, claims.get("wt1").ownerRunId == "r1",
    hold_stale_reply_for("r1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "hold_stale_reply", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("held"))),
  }

  action claim_advance_expired: bool = all {
    witnessMode == "claim_survives", witnessLog.contains("held"), not(witnessLog.contains("expired")),
    clock < 19,
    advance_clock_for(19),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "advance_clock", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("expired"))),
  }

  action claim_progress_expired: bool = {
    val before = runs.get("r1")
    val fence = currentFence("r1", before)
    val cred = makeCredential("r1", before, "run_token")
    val res = progressDecision("r1", before, fence, cred, clock, currentEpoch, revokedInstances)
    val nextLog =
      if (res.outcome == "rejected" and res.error == "lease_expired" and res.runAfter == before)
        witnessLog.union(Set("lease_rejected"))
      else witnessLog
    all {
      witnessMode == "claim_survives", witnessLog.contains("expired"), not(witnessLog.contains("lease_rejected")),
      runs.get("r1").phase == Active,
      attempt_progress_valid_for("r1", "run_token"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "progress", runId: "r1", instanceId: "inst1",
        credentialKind: "run_token", fence: fence, outcome: res.outcome, error: res.error,
      }, nextLog),
    }
  }

  action claim_release_valid: bool = {
    val c = claims.get("wt1")
    val proof = proofForKind(c, "valid")
    val error = releaseError(c, "r1", proof)
    val accepted = error == ""
    val code =
      if (accepted and c.ownerRunId == "r1" and c.activeSwitchId == "" and
          witnessLog.contains("published") and witnessLog.contains("held") and
          witnessLog.contains("expired") and witnessLog.contains("lease_rejected") and
          runs.get("r1").leaseExpiresAt < clock)
        "witness_claim_survives_outcomes"
      else "none"
    all {
      witnessMode == "claim_survives", witnessLog.contains("lease_rejected"), not(witnessLog.contains("done")),
      runs.get("r1").phase != Pending,
      release_claim_for("r1", "valid"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "release_claim", runId: "r1", instanceId: "inst1",
        proofKind: "valid", proofGeneration: c.ownerFence.generation, proofWaitStopped: true,
        outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action pausing_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "pausing", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("admitted")),
    }
  }

  action pausing_pause: bool = all {
    witnessMode == "pausing", witnessLog.contains("admitted"), not(witnessLog.contains("paused")),
    runs.get("r1").phase == Active, accessModeOf("r1") == "writer", claims.get("wt1").ownerRunId == "r1",
    pause_take_over_for("r1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "pause_take_over", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("paused"))),
  }

  action pausing_release_unproven: bool = {
    val c = claims.get("wt1")
    val proof = proofForKind(c, "unproven")
    val error = releaseError(c, "r1", proof)
    val accepted = error == ""
    all {
      witnessMode == "pausing", witnessLog.contains("paused"), not(witnessLog.contains("unproven")),
      runs.get("r1").phase != Pending,
      release_claim_for("r1", "unproven"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "release_claim", runId: "r1", instanceId: "inst1",
        proofKind: "unproven", proofGeneration: c.ownerFence.generation, proofWaitStopped: false,
        outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("unproven"))),
    }
  }

  action pausing_release_valid: bool = {
    val c = claims.get("wt1")
    val proof = proofForKind(c, "valid")
    val error = releaseError(c, "r1", proof)
    val accepted = error == ""
    val code =
      if (accepted and pausingRunId == "r1" and c.activeSwitchId == "")
        "witness_pausing_cleared_by_stop_proof"
      else "none"
    all {
      witnessMode == "pausing", witnessLog.contains("unproven"), not(witnessLog.contains("done")),
      pausingRunId == "r1", runs.get("r1").phase != Pending,
      release_claim_for("r1", "valid"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "release_claim", runId: "r1", instanceId: "inst1",
        proofKind: "valid", proofGeneration: c.ownerFence.generation, proofWaitStopped: true,
        outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action seed_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "seed_b", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("admitted")),
    }
  }

  action seed_initiate_s1: bool = {
    val c = claims.get("wt1")
    val error = initiateSwitchError("s1", "r1", c, handoffs)
    val accepted = error == ""
    all {
      witnessMode == "seed_b", witnessLog.contains("admitted"), not(witnessLog.contains("initiated")),
      runs.get("r1").phase == Active, c.ownerRunId == "r1",
      initiate_switch_for("s1", "claude_code"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "initiate_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", toProfile: "claude_code", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("initiated"))),
    }
  }

  action seed_complete_premature: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val error = completeSwitchError(h, c, "s1", "completed")
    val accepted = error == ""
    all {
      witnessMode == "seed_b", witnessLog.contains("initiated"), not(witnessLog.contains("premature")),
      h.state == "pending",
      complete_switch_for("s1", "completed"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "complete_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", switchOutcome: "completed", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("premature"))),
    }
  }

  action seed_record_stop_proof: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val proof = proofForKind(c, "valid")
    val error = recordStopProofError(h, c, proof)
    val accepted = error == ""
    all {
      witnessMode == "seed_b", witnessLog.contains("premature"), not(witnessLog.contains("proved")),
      h.state == "pending", c.ownerRunId == "r1",
      record_stop_proof_for("s1", "valid"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "record_stop_proof", runId: "r1", instanceId: "inst1",
        switchId: "s1", proofKind: "valid", proofGeneration: proof.generation,
        proofWaitStopped: proof.waitStopped, outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("proved"))),
    }
  }

  action seed_complete: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val error = completeSwitchError(h, c, "s1", "completed")
    val accepted = error == ""
    all {
      witnessMode == "seed_b", witnessLog.contains("proved"), not(witnessLog.contains("completed_switch")),
      h.state == "stop_proven",
      complete_switch_for("s1", "completed"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "complete_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", switchOutcome: "completed", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("completed_switch"))),
    }
  }

  action seed_admit_r2: bool = {
    val h = handoffs.get("s1")
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    val code =
      if (accepted and h.state == "completed" and h.fromRunId != "r2")
        "witness_switch_seed_b"
      else "none"
    all {
      witnessMode == "seed_b", witnessLog.contains("completed_switch"), not(witnessLog.contains("done")),
      runs.get("r2").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r2"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "admit_writer", runId: "r2", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action blocked_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("admitted")),
    }
  }

  action blocked_initiate_s1: bool = {
    val c = claims.get("wt1")
    val error = initiateSwitchError("s1", "r1", c, handoffs)
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("admitted"), not(witnessLog.contains("initiated")),
      runs.get("r1").phase == Active, c.ownerRunId == "r1",
      initiate_switch_for("s1", "claude_code"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "initiate_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", toProfile: "claude_code", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("initiated"))),
    }
  }

  action blocked_complete_premature: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val error = completeSwitchError(h, c, "s1", "completed")
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("initiated"), not(witnessLog.contains("premature")),
      h.state == "pending",
      complete_switch_for("s1", "completed"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "complete_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", switchOutcome: "completed", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("premature"))),
    }
  }

  action blocked_disconnect: bool = all {
    witnessMode == "disconnect", witnessLog.contains("premature"), not(witnessLog.contains("disconnected")),
    handoffs.get("s1").state == "pending",
    switch_disconnect_for("s1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "switch_disconnect", runId: "r1", instanceId: "inst1",
      switchId: "s1", outcome: "accepted",
    }, witnessLog.union(Set("disconnected"))),
  }

  action blocked_admit_r2: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("disconnected"), not(witnessLog.contains("r2_rejected")),
      runs.get("r2").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r2"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r2", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("r2_rejected"))),
    }
  }

  action blocked_initiate_s2: bool = {
    val c = claims.get("wt1")
    val error = initiateSwitchError("s2", "r1", c, handoffs)
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("r2_rejected"), not(witnessLog.contains("s2_attempt")),
      handoffs.get("s2").state == "", c.ownerRunId == "r1",
      initiate_switch_for("s2", "codex"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "initiate_switch", runId: "r1", instanceId: "inst1",
        switchId: "s2", toProfile: "codex", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("s2_attempt"))),
    }
  }

  action blocked_advance_timeout: bool = all {
    witnessMode == "disconnect", witnessLog.contains("s2_attempt"), not(witnessLog.contains("timed_out")),
    advance_clock_for(19),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "advance_clock", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("timed_out"))),
  }

  action blocked_timeout: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    all {
      witnessMode == "disconnect", witnessLog.contains("timed_out"), not(witnessLog.contains("timeout_marked")),
      h.state == "pending",
      switch_timeout_for("s1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "switch_timeout", runId: "r1", instanceId: "inst1",
        switchId: "s1", outcome: "accepted",
      }, witnessLog.union(Set("timeout_marked"))),
    }
  }

  action blocked_admit_r2_after_timeout: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val error = writerAdmissionError(c, reservations.get("wt1"))
    val accepted = error == ""
    val code =
      if (not(accepted) and error == "switch_in_progress" and
          c.activeSwitchId == "s1" and c.fencedUntilStopOfRunId == "r1" and c.ownerRunId == "r1" and
          h.state == "pending" and h.interrupted and witnessLog.contains("r2_rejected") and
          witnessLog.contains("s2_attempt") and clock > leaseDeadline(runs.get("r1")))
        "witness_switch_blocked_across_disconnect"
      else "none"
    all {
      witnessMode == "disconnect", witnessLog.contains("timeout_marked"), not(witnessLog.contains("after_timeout")),
      runs.get("r2").phase == Pending,
      admit_writer_for("r2"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "admit_writer", runId: "r2", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("after_timeout"))),
    }
  }

  action blocked_reconnect_stop_proof: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val proof = proofForKind(c, "valid")
    val error = recordStopProofError(h, c, proof)
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("after_timeout"), not(witnessLog.contains("proved")),
      h.state == "pending", c.ownerRunId == "r1",
      record_stop_proof_for("s1", "valid"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "record_stop_proof", runId: "r1", instanceId: "inst1",
        switchId: "s1", proofKind: "valid", proofGeneration: proof.generation,
        proofWaitStopped: proof.waitStopped, outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("proved"))),
    }
  }

  action blocked_reconnect_complete: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val error = completeSwitchError(h, c, "s1", "completed")
    val accepted = error == ""
    all {
      witnessMode == "disconnect", witnessLog.contains("proved"), not(witnessLog.contains("completed_switch")),
      h.state == "stop_proven",
      complete_switch_for("s1", "completed"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "complete_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", switchOutcome: "completed", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("completed_switch"))),
    }
  }

  action blocked_reconnect_admit_r2: bool = {
    val h = handoffs.get("s1")
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    val code =
      if (accepted and clock == 19 and clock > leaseDeadline(runs.get("r1")) and
          h.state == "completed" and h.fromRunId != "r2")
        "witness_switch_late_reconnect_target_admitted"
      else "none"
    all {
      witnessMode == "disconnect", witnessLog.contains("completed_switch"), not(witnessLog.contains("done")),
      runs.get("r2").phase == Pending,
      admit_writer_for("r2"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "admit_writer", runId: "r2", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action stale_admit_r1: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "stale", witnessLog == Set(),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("admitted")),
    }
  }

  action stale_release_r1: bool = {
    val c = claims.get("wt1")
    val proof = proofForKind(c, "valid")
    val error = releaseError(c, "r1", proof)
    val accepted = error == ""
    all {
      witnessMode == "stale", witnessLog.contains("admitted"), not(witnessLog.contains("released")),
      c.ownerRunId == "r1",
      release_claim_for("r1", "valid"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "release_claim", runId: "r1", instanceId: "inst1",
        proofKind: "valid", proofGeneration: proof.generation, proofWaitStopped: proof.waitStopped,
        outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("released"))),
    }
  }

  action stale_crash_requeue_r1: bool = all {
    witnessMode == "stale", witnessLog.contains("released"), not(witnessLog.contains("requeued")),
    runs.get("r1").phase == Active, heldClaims.get("r1") == "",
    crash_requeue_for("r1"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "crash_requeue", runId: "r1", instanceId: "inst1", outcome: "accepted",
    }, witnessLog.union(Set("requeued"))),
  }

  action stale_admit_r1_gen2: bool = {
    val error = writerAdmissionError(claims.get("wt1"), reservations.get("wt1"))
    val accepted = error == ""
    all {
      witnessMode == "stale", witnessLog.contains("requeued"), not(witnessLog.contains("gen2")),
      runs.get("r1").phase == Pending, admissionTickAllows(clock),
      admit_writer_for("r1"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r1", instanceId: "inst1",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("gen2"))),
    }
  }

  action stale_initiate_s1: bool = {
    val c = claims.get("wt1")
    val error = initiateSwitchError("s1", "r1", c, handoffs)
    val accepted = error == ""
    all {
      witnessMode == "stale", witnessLog.contains("gen2"), not(witnessLog.contains("initiated")),
      runs.get("r1").phase == Active, runs.get("r1").generation == 2, c.ownerRunId == "r1",
      initiate_switch_for("s1", "claude_code"),
      recordStep(true, "none", {
        ...emptyStep, stepAction: "initiate_switch", runId: "r1", instanceId: "inst1",
        switchId: "s1", toProfile: "claude_code", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("initiated"))),
    }
  }

  action stale_record_stop_proof: bool = {
    val h = handoffs.get("s1")
    val c = claims.get("wt1")
    val proof = proofForKind(c, "stale")
    val error = recordStopProofError(h, c, proof)
    val accepted = error == ""
    val code =
      if (not(accepted) and error == "ownership_lost" and h.state == "pending" and
          proof.generation == 1 and h.fromFence.generation == 2)
        "witness_stale_generation_receipt_rejected"
      else "none"
    all {
      witnessMode == "stale", witnessLog.contains("initiated"), not(witnessLog.contains("done")),
      h.state == "pending", c.ownerRunId == "r1",
      record_stop_proof_for("s1", "stale"),
      recordStep(true, code, {
        ...emptyStep, stepAction: "record_stop_proof", runId: "r1", instanceId: "inst1",
        switchId: "s1", proofKind: "stale", proofGeneration: proof.generation,
        proofWaitStopped: proof.waitStopped, outcome: if (accepted) "accepted" else "rejected", error: error,
      }, witnessLog.union(Set("done"))),
    }
  }

  action peer_admit_r4: bool = {
    val error = writerAdmissionError(claims.get("wt2"), false)
    val accepted = error == ""
    all {
      witnessMode == "peer_claim", witnessLog == Set(),
      runs.get("r4").phase == Pending, runs.get("r4").generation == 0, clock == 0,
      admit_peer_instance,
      recordStep(true, "none", {
        ...emptyStep, stepAction: "admit_writer", runId: "r4", instanceId: "inst2",
        credentialKind: "instance_token", outcome: if (accepted) "accepted" else "rejected", error: error,
      }, Set("r4_admitted")),
    }
  }

  action peer_revoke_inst2: bool = all {
    witnessMode == "peer_claim", witnessLog.contains("r4_admitted"), not(witnessLog.contains("inst2_revoked")),
    clock == 0, claims.get("wt2").ownerRunId == "r4", not(revokedInstances.contains("inst2")),
    revoke_instance_for("inst2"),
    recordStep(true, "none", {
      ...emptyStep, stepAction: "revoke_instance", runId: "r4", instanceId: "inst2", outcome: "accepted",
    }, witnessLog.union(Set("inst2_revoked"))),
  }

  action peer_advance_clock_preserves_claim: bool = {
    val code =
      if (claims.get("wt2").ownerRunId == "r4" and heldClaims.get("r4") == "wt2" and
          revokedInstances.contains("inst2") and
          not(peerClaimClearedOnClock(claims.get("wt2"))) and
          not(peerRevocationClearedOnClock(claims.get("wt2"), revokedInstances)))
        "witness_peer_claim_preserved_across_clock"
      else "none"
    all {
      witnessMode == "peer_claim", witnessLog.contains("inst2_revoked"), not(witnessLog.contains("done")),
      clock == 0, claims.get("wt2").ownerRunId == "r4", heldClaims.get("r4") == "wt2",
      revokedInstances.contains("inst2"),
      advance_clock,
      recordStep(true, code, {
        ...emptyStep, stepAction: "advance_clock", runId: "r4", instanceId: "inst2", outcome: "accepted",
      }, witnessLog.union(Set("done"))),
    }
  }

  action step_w: bool = any {
    contention_admit_r1, contention_admit_r2, contention_admit_r3, contention_admit_r5, contention_progress_r3,
    reserved_relay_reserve, reserved_admit_r1,
    claim_admit_r1, claim_publish_reply, claim_hold_stale_reply, claim_advance_expired,
    claim_progress_expired, claim_release_valid,
    pausing_admit_r1, pausing_pause, pausing_release_unproven, pausing_release_valid,
    seed_admit_r1, seed_initiate_s1, seed_complete_premature, seed_record_stop_proof, seed_complete, seed_admit_r2,
    blocked_admit_r1, blocked_initiate_s1, blocked_complete_premature, blocked_disconnect,
    blocked_admit_r2, blocked_initiate_s2, blocked_advance_timeout, blocked_timeout, blocked_admit_r2_after_timeout,
    blocked_reconnect_stop_proof, blocked_reconnect_complete, blocked_reconnect_admit_r2,
    stale_admit_r1, stale_release_r1, stale_crash_requeue_r1, stale_admit_r1_gen2,
    stale_initiate_s1, stale_record_stop_proof,
    peer_admit_r4, peer_revoke_inst2, peer_advance_clock_preserves_claim,
  }

  val WitnessWriterContentionReadersProceed: bool = lastCode == "witness_writer_contention_readers_proceed"
  val WitnessReservedRejectsWriter: bool = lastCode == "witness_reserved_rejects_writer"
  val WitnessClaimSurvivesOutcomes: bool = lastCode == "witness_claim_survives_outcomes"
  val WitnessPausingClearedByStopProof: bool = lastCode == "witness_pausing_cleared_by_stop_proof"
  val WitnessSwitchSeedB: bool = lastCode == "witness_switch_seed_b"
  val WitnessSwitchBlockedAcrossDisconnect: bool = lastCode == "witness_switch_blocked_across_disconnect"
  val WitnessStaleGenerationReceiptRejected: bool = lastCode == "witness_stale_generation_receipt_rejected"
  val WitnessSwitchLateReconnectTargetAdmitted: bool = lastCode == "witness_switch_late_reconnect_target_admitted"
  val WitnessPeerClaimPreservedAcrossClock: bool = lastCode == "witness_peer_claim_preserved_across_clock"

  run postReleaseDirectTerminalInGraceTest = {
    init
      .then(admit_writer_for("r1"))
      .then(release_claim_for("r1", "valid"))
      .then(advance_clock_for(18))
      .then(attempt_terminal_valid_for("r1", "run_token", "t1", "ok"))
      .then(all {
        assert(claims.get("wt1").ownerRunId == ""),
        assert(runs.get("r1").phase == Settled and windowOf(runs.get("r1"), clock) == "grace"),
        assert(violations == Set()), hold,
      })
  }

  run postReleaseQueuedTerminalInGraceTest = {
    init
      .then(admit_writer_for("r1"))
      .then(release_claim_for("r1", "valid"))
      .then(advance_clock_for(11))
      .then(send_message_for("terminal"))
      .then(advance_clock_for(18))
      .then(deliver_message_for(0))
      .then(all {
        assert(claims.get("wt1").ownerRunId == ""),
        assert(runs.get("r1").phase == Settled and windowOf(runs.get("r1"), clock) == "grace"),
        assert(violations == Set()), hold,
      })
  }

  run staleSwitchProofDirectAndReorderedTest = {
    val stale = makeStopProof({ claimId: "c1b", generation: 2, runtimeEpoch: 1 }, "stale")
    init
      .then(admit_writer_for("r1"))
      .then(release_claim_for("r1", "valid"))
      .then(crash_requeue_for("r1"))
      .then(daemon_restart_for("inst1"))
      .then(advance_clock_for(11))
      .then(admit_writer_for("r1"))
      .then(initiate_switch_for("s1", "claude_code"))
      .then(record_stop_proof_for("s1", "stale"))
      .then(all { assert(InvClaimClearedOnlyByAuthority and handoffs.get("s1").state == "pending"), hold })
      .then(send_stop_proof_for("s1", "stale"))
      .then(send_stop_proof_for("s1", "valid"))
      .then(advance_clock_for(18))
      .then(all { assert(requestFromKey(mailbox.nth(0)) == SwitchStop({ switchId: "s1", proof: stale })), hold })
      .then(deliver_message_for(0))
      .then(all {
        assert(InvClaimClearedOnlyByAuthority and handoffs.get("s1").state == "pending"),
        assert(claims.get("wt1").ownerFence.generation == 2 and mailbox.length() == 1), hold,
      })
      .then(send_stop_proof_for("s1", "stale"))
      .then(deliver_message_for(1))
      .then(deliver_message_for(0))
      .then(all {
        assert(InvClaimClearedOnlyByAuthority and handoffs.get("s1").state == "stop_proven"),
        assert(handoffs.get("s1").stopProofGeneration == 2 and mailbox.length() == 0), hold,
      })
  }

  run oldSwitchProofSurvivesRestartAndReadmissionTest = {
    val old = makeStopProof({ claimId: "c1a", generation: 1, runtimeEpoch: 0 }, "valid")
    init
      .then(admit_writer_for("r1"))
      .then(initiate_switch_for("s1", "claude_code"))
      .then(send_stop_proof_for("s1", "valid"))
      .then(duplicate_message_for(0))
      .then(deliver_message_for(0))
      .then(complete_switch_for("s1", "completed"))
      .then(crash_requeue_for("r1"))
      .then(daemon_restart_for("inst1"))
      .then(advance_clock_for(11))
      .then(admit_writer_for("r1"))
      .then(send_stop_proof_for("s1", "valid"))
      .then(all {
        assert(mailbox.length() == 2 and mailbox.nth(0) == mailbox.nth(1)),
        assert(requestFromKey(mailbox.nth(0)) == SwitchStop({ switchId: "s1", proof: old })),
        assert(claims.get("wt1").ownerFence == { claimId: "c1b", generation: 2, runtimeEpoch: 1 }), hold,
      })
      .then(deliver_message_for(1))
      .then(deliver_message_for(0))
      .then(all {
        assert(claims.get("wt1").ownerFence == { claimId: "c1b", generation: 2, runtimeEpoch: 1 }),
        assert(handoffs.get("s1").state == "completed" and mailbox.length() == 0),
        assert(violations == Set()), hold,
      })
  }

  run warmContinuationRequiresOwnerFenceTest = {
    init
      .then(admit_writer_for("r1"))
      .then(publish_reply_for("r1"))
      .then(verified_continuation_for("r1", "claim"))
      .then(verified_continuation_for("r1", "generation"))
      .then(verified_continuation_for("r1", "runtime_epoch"))
      .then(all { assert(not(claims.get("wt1").warmTurn) and InvClaimClearedOnlyByAuthority), hold })
      .then(verified_continuation_for("r1", "none"))
      .then(all {
        assert(claims.get("wt1").warmTurn and claims.get("wt1").ownerRunId == "r1"),
        assert(claims.get("wt1").ownerFence == { claimId: "c1a", generation: 1, runtimeEpoch: 0 }),
        assert(heldClaims.get("r1") == "wt1" and violations == Set()), hold,
      })
      .then(hold_stale_reply_for("r1"))
      .then(all { assert(not(claims.get("wt1").warmTurn) and claims.get("wt1").ownerRunId == "r1"), hold })
  }

  run switchAndQueuedMessageRaceTest = {
    init
      .then(admit_reader_for("r3")).then(admit_reader_for("r5"))
      .then(admit_writer_for("r1"))
      .then(send_message_for("terminal"))
      .then(release_claim_for("r1", "stale"))
      .then(all { assert(claims.get("wt1").ownerRunId == "r1"), hold })
      .then(release_claim_for("r1", "valid"))
      .then(crash_requeue_for("r1"))
      .then(admit_writer_for("r1"))
      .then(deliver_message_for(0))
      .then(all { assert(runs.get("r1").generation == 2), assert(runs.get("r1").phase == Active), assert(mailbox.length() == 0), hold })
      .then(initiate_switch_for("s1", "claude_code"))
      .then(complete_switch_for("s1", "completed"))
      .then(all { assert(handoffs.get("s1").state == "pending"), assert(claims.get("wt1").activeSwitchId == "s1"), hold })
      .then(send_stop_proof_for("s1", "valid"))
      .then(duplicate_message_for(0))
      .then(deliver_message_for(0))
      .then(complete_switch_for("s1", "completed"))
      .then(admit_writer_for("r2"))
      .then(deliver_message_for(0))
      .then(advance_clock)
      .then(all { assert(clock == 10), assert(runs.get("r5").phase == Active), assert(claims.get("wt1").ownerRunId == "r2"), assert(handoffs.get("s1").state == "completed"), assert(recordStopProofError(handoffs.get("s1"), claims.get("wt1"), makeStopProof(handoffs.get("s1").fromFence, "valid")) == ""), assert(handoffs.get("s1").targetStarted), assert(violations == Set()), hold })
  }

  run lateReconnectAfterGraceTargetAdmittedTest = {
    init
      .then(admit_writer_for("r1"))
      .then(initiate_switch_for("s1", "claude_code"))
      .then(advance_clock_for(19))
      .then(switch_timeout_for("s1"))
      .then(record_stop_proof_for("s1", "valid"))
      .then(complete_switch_for("s1", "completed"))
      .then(admit_writer_for("r2"))
      .then(all {
        assert(clock == 19),
        assert(runs.get("r2").phase == Active),
        assert(claims.get("wt1").ownerRunId == "r2"),
        assert(handoffs.get("s1").state == "completed"),
        assert(handoffs.get("s1").targetStarted),
        assert(InvTargetNeedsStopReceipt and violations == Set()),
        hold,
      })
  }

  run revokedPeerDoesNotBlockPrimaryMailboxTest = {
    init
      .then(admit_peer_instance)
      .then(admit_writer_for("r1"))
      .then(revoke_instance_for("inst2"))
      .then(release_peer_instance)
      .then(all {
        assert(claims.get("wt1").ownerRunId == "r1" and claims.get("wt2").ownerRunId == "r4"),
        assert(InvRevokedNeverMutates and InvWriterMutualExclusion), hold,
      })
      .then(release_claim_for("r1", "valid"))
      .then(send_message_for("terminal"))
      .then(advance_clock).then(advance_clock)
      .then(deliver_message_for(0))
      .then(all {
        assert(runs.get("r1").phase == Settled and windowOf(runs.get("r1"), clock) == "grace"),
        assert(claims.get("wt1").ownerRunId == "" and claims.get("wt2").ownerRunId == "r4" and heldClaims.get("r4") == "wt2"),
        assert(revokedInstances.contains("inst2")),
        assert(violations == Set()), hold,
      })
  }
}
