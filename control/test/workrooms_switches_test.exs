defmodule SymmetryControl.Workrooms.SwitchesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.WriterLock

  @proof %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}

  defp fenced_proof(run) do
    Map.merge(@proof, %{
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "owner_session_id" => "session-" <> run.run_id,
      "launch_id" => "launch-" <> run.run_id,
      "receipt_id" => "rcpt-" <> run.run_id
    })
  end

  setup do
    user = user()
    project = project()
    {instance_record, instance_token} = instance(user)
    worktree = worktree(instance_record)

    task =
      task(project, user, %{
        host_instance_id: instance_record.id,
        worktree_id: worktree
      })

    room = workroom(project, %{task_id: task, max_agent_hops: 3})
    run = run(instance_record, user, room, %{target_agent_profile: "codex", task_id: task})
    claim(instance_record, worktree, run)

    %{
      user: user,
      project: project,
      instance: instance_record,
      instance_token: instance_token,
      worktree: worktree,
      task: task,
      room: room,
      run: run,
      instance_credential: instance_credential(instance_record)
    }
  end

  test "initiation fences the claim, issues one abort, and rejects completion before stop proof", ctx do
    turn = start_turn(ctx.run)

    assert {:ok, approval} =
             Approvals.request(ctx.room, ctx.run.run_id, ctx.instance_credential, %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: turn.turn_id,
               payload: %{"tool" => "shell"}
             })

    assert {:ok, initiated} =
             Switches.initiate(ctx.task, user_credential(ctx.user), %{
               from_run_id: ctx.run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert initiated.state == "pending"

    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim.active_switch_id == initiated.switch_id
    assert claim.owner_run_id == ctx.run.run_id
    assert claim.fenced_until_stop_of_run_id == ctx.run.run_id

    assert Repo.one(
             from(c in "run_commands",
               where: c.run_id == type(^ctx.run.run_id, :binary_id),
               select: c.kind
             )
           ) == "abort"

    assert Repo.one(
             from(a in "approval_requests",
               where: a.id == type(^approval.approval_id, :binary_id),
               select: a.status
             )
           ) == "expired"

    body = completion_body(initiated.switch_id, ctx.worktree, ctx.run.run_id, "claude_code")

    assert {:error, :stop_not_proven} =
             Switches.complete(initiated.switch_id, ctx.instance_credential, body)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).active_switch_id == initiated.switch_id

    assert {:ok, replay} =
             Switches.initiate(ctx.task, user_credential(ctx.user), %{
               from_run_id: ctx.run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    assert replay.replayed
    assert replay.switch_id == initiated.switch_id
  end

  test "stop proof then completion reports four fidelity states and admits the target writer", ctx do
    {:ok, initiated} =
      Switches.initiate(ctx.task, user_credential(ctx.user), %{
        from_run_id: ctx.run.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => fenced_proof(ctx.run),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _}} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil

    body = completion_body(initiated.switch_id, ctx.worktree, ctx.run.run_id, "claude_code")
    body = Map.put(body, "stop_proof", fenced_proof(ctx.run))

    assert {:ok, completed} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
    assert completed.state == "completed"
    assert completed.fidelity["converted"]
    assert completed.fidelity["installed"]
    assert completed.fidelity["loaded"]
    assert completed.fidelity["resumed"] == nil
    refute completed.replayed

    assert completed.event["kind"] == "switch_receipt"

    assert Repo.one(
             from(c in "worktree_claims",
               where: c.worktree_id == type(^ctx.worktree, :binary_id),
               select: c.active_switch_id
             )
           ) == nil

    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake" and e.state == "pending"
             )
           )

    assert {:ok, replay} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
    assert replay.replayed
    assert replay.state == "completed"

    # Exact stop-proof replay must remain idempotent AFTER completion (P1-10).
    assert {:ok, {:replayed, _}} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)
  end

  test "an aborted switch rolls back cleanly without admitting the target", ctx do
    {:ok, initiated} =
      Switches.initiate(ctx.task, user_credential(ctx.user), %{
        from_run_id: ctx.run.run_id,
        to_agent_profile: "omo",
        expected_driver_revision: 1
      })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => fenced_proof(ctx.run),
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, _} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    body =
      initiated.switch_id
      |> completion_body(ctx.worktree, ctx.run.run_id, "omo")
      |> Map.put("stop_proof", fenced_proof(ctx.run))
      |> Map.put("outcome", "aborted")
      |> put_in(["fidelity", "seeded_target_session_id"], nil)
      |> put_in(["fidelity", "losses", "fallback_constructed_context"], 1)
      |> Map.put("error", "ccc continue failed")

    assert {:ok, aborted} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
    assert aborted.state == "aborted"
    assert aborted.event["kind"] == "system_notice"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "omo" and
                   e.disposition == "wake"
             )
           )

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).active_switch_id == nil
  end

  test "a differing stop proof cannot complete a switch", ctx do
    {:ok, initiated} =
      Switches.initiate(ctx.task, user_credential(ctx.user), %{
        from_run_id: ctx.run.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => fenced_proof(ctx.run),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, _} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    body =
      initiated.switch_id
      |> completion_body(ctx.worktree, ctx.run.run_id, "claude_code")
      |> put_in(["stop_proof", "os_mechanism"], "systemd_scope")

    assert {:error, :stop_proof_mismatch} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
  end

  test "old-writer wire release replays idempotently after switch completion without extra write or disturbing successor, while mismatches and bare rows fail closed",
       ctx do
    local_wt =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    {:ok, initiated} =
      Switches.initiate(ctx.task, user_credential(ctx.user), %{
        from_run_id: ctx.run.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => fenced_proof(ctx.run),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _}} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    comp_body =
      initiated.switch_id
      |> completion_body(ctx.worktree, ctx.run.run_id, "claude_code")
      |> Map.put("stop_proof", fenced_proof(ctx.run))

    assert {:ok, %{state: "completed"}} = Switches.complete(initiated.switch_id, ctx.instance_credential, comp_body)

    claim_after_switch = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after_switch.owner_run_id == nil
    assert claim_after_switch.active_switch_id == nil
    assert claim_after_switch.last_stop_proof["run_id"] == ctx.run.run_id
    assert claim_after_switch.last_stop_proof["fence"]["claim_id"] == ctx.run.claim_id

    assert claim_after_switch.last_stop_proof["stop_proof"] == %{
             "wait_stopped" => true,
             "os_mechanism" => "windows_job_object",
             "launch_id" => "launch-" <> ctx.run.run_id,
             "receipt_id" => "rcpt-" <> ctx.run.run_id
           }

    # Exact old-writer wire release replay succeeds idempotently without bumping lock_version.
    wire_release = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => ctx.run.run_id,
      "owner_session_id" => "session-" <> ctx.run.run_id,
      "claim_id" => ctx.run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> ctx.run.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> ctx.run.run_id,
        "receipt_id" => "rcpt-" <> ctx.run.run_id
      }
    }

    assert {:ok, ack} = Worktrees.release(wire_release, ctx.instance_credential)
    assert ack.state == "unclaimed"
    assert ack.outcome == "released"
    assert ack.lock_version == claim_after_switch.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_switch

    # Mismatched fence or proof fields remain rejected.
    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(wire_release, "runtime_epoch", 1), ctx.instance_credential)

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(put_in(wire_release, ["stop_proof", "receipt_id"], "rcpt-other"), ctx.instance_credential)

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(wire_release, "owner_session_id", "session-other"), ctx.instance_credential)

    # Successor writer acquires, old-writer replay cannot disturb successor, successor releases cleanly.
    run2 = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "claude_code", task_id: ctx.task})
    claim(ctx.instance, ctx.worktree, run2)
    claim_with_run2 = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_run2.owner_run_id == run2.run_id

    # Exact historical authenticated replay succeeds idempotently without writing or disturbing successor.
    assert {:ok, replay_under_run2} = Worktrees.release(wire_release, ctx.instance_credential)
    assert replay_under_run2.outcome == "released"
    assert replay_under_run2.lock_version == claim_with_run2.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_run2

    # Mismatched replay while successor holds the claim still fails closed without touching successor.
    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(wire_release, "runtime_epoch", 1), ctx.instance_credential)

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(put_in(wire_release, ["stop_proof", "receipt_id"], "rcpt-other"), ctx.instance_credential)

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(wire_release, "owner_session_id", "session-other"), ctx.instance_credential)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_run2

    run2_release = %{
      "local_worktree_id" => local_wt,
      "owner_run_id" => run2.run_id,
      "owner_session_id" => "session-" <> run2.run_id,
      "claim_id" => run2.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-" <> run2.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-" <> run2.run_id,
        "receipt_id" => "rcpt-" <> run2.run_id
      }
    }

    assert {:ok, run2_ack} = Worktrees.release(run2_release, ctx.instance_credential)
    assert run2_ack.state == "unclaimed"
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil

    # Even after successor run2 overwrites `last_stop_proof`, run1's exact authenticated
    # replay reconciles against the durable completed `agent_switch_handoffs` record without
    # writing or disturbing the claim, while mismatched run1 proofs remain rejected.
    claim_after_run2 = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert {:ok, reconciled_after_run2} = Worktrees.release(wire_release, ctx.instance_credential)
    assert reconciled_after_run2.outcome == "released"
    assert reconciled_after_run2.lock_version == claim_after_run2.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_run2

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(put_in(wire_release, ["stop_proof", "receipt_id"], "rcpt-wrong"), ctx.instance_credential)

    # Legacy pre-upgrade completed switch: `worktree_claims.last_stop_proof` holds a legacy
    # bare 8-field switch proof, while `agent_switch_handoffs` holds the verified completed
    # handoff (`from_run_id`, `from_fence`, `stop_proof`). Exact old-writer wire release
    # reconciles idempotently against the durable handoff (never via bare `last_stop_proof`).
    Repo.update_all(
      from(c in "worktree_claims",
        where: c.instance_id == type(^ctx.instance.id, :binary_id) and c.worktree_id == type(^ctx.worktree, :binary_id)
      ),
      set: [last_stop_proof: fenced_proof(ctx.run)]
    )

    legacy_switch_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert {:ok, legacy_reconciled} = Worktrees.release(wire_release, ctx.instance_credential)
    assert legacy_reconciled.outcome == "released"
    assert legacy_reconciled.lock_version == legacy_switch_claim.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == legacy_switch_claim

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(wire_release, "runtime_epoch", 1), ctx.instance_credential)

    # A pre-existing legacy bare last_stop_proof row fails closed (no bare-proof fallback).
    Repo.update_all(
      from(c in "worktree_claims",
        where: c.instance_id == type(^ctx.instance.id, :binary_id) and c.worktree_id == type(^ctx.worktree, :binary_id)
      ),
      set: [last_stop_proof: run2_release["stop_proof"]]
    )

    bare_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert {:error, :worktree_claim_conflict} = Worktrees.release(run2_release, ctx.instance_credential)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == bare_before

    # Release against a registered worktree with no claim row fails closed (409 conflict, never 200).
    unclaimed_wt = worktree(ctx.instance, %{local_worktree_id: "wt-never-claimed"})
    assert WriterLock.fetch(ctx.instance.id, unclaimed_wt) == nil

    assert {:error, :worktree_claim_conflict} =
             Worktrees.release(Map.put(run2_release, "local_worktree_id", "wt-never-claimed"), ctx.instance_credential)
  end

  test "a stop proof without WaitStopped leaves the source claim and switch fenced", ctx do
    switch_id = initiate_for_stop_test(ctx)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_before.owner_run_id == ctx.run.run_id
    assert claim_before.active_switch_id == switch_id
    assert claim_before.fenced_until_stop_of_run_id == ctx.run.run_id

    proof = Map.put(fenced_proof(ctx.run), "wait_stopped", false)

    assert {:error, :unproven_stop} =
             Runs.record_stop_proof(switch_id, stop_receipt(ctx, switch_id, proof), ctx.instance_credential)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
  end

  test "revoked instance cannot prove stop, release or reacquire the writer claim", ctx do
    switch_id = initiate_for_stop_test(ctx)
    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    proof = fenced_proof(ctx.run)

    assert {:error, :credential_revoked} =
             Runs.record_stop_proof(switch_id, stop_receipt(ctx, switch_id, proof), ctx.instance_credential)

    attrs = Map.merge(claim_before.owner_fence, %{"run_id" => ctx.run.run_id, "stop_proof" => proof})
    assert {:error, :credential_revoked} = WriterLock.release!(ctx.worktree, ctx.instance_credential, attrs)

    assert {:error, :credential_revoked} =
             WriterLock.acquire!(ctx.worktree, ctx.instance_credential, Map.delete(attrs, "stop_proof"))

    local_id =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    wire =
      attrs
      |> Map.drop(["receipt_id", "run_id"])
      |> Map.merge(%{
        "local_worktree_id" => local_id,
        "owner_run_id" => ctx.run.run_id,
        "stop_proof" => Map.take(proof, ["wait_stopped", "os_mechanism", "launch_id", "receipt_id"])
      })

    assert {:error, :credential_revoked} = Worktrees.release(wire, ctx.instance_credential)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
  end

  test "revoked instance cannot complete a stop-proven switch or enqueue the target", ctx do
    switch_id = initiate_for_stop_test(ctx)
    proof = fenced_proof(ctx.run)

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(switch_id, stop_receipt(ctx, switch_id, proof), ctx.instance_credential)

    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_before.active_switch_id == switch_id

    body = switch_id |> completion_body(ctx.worktree, ctx.run.run_id, "claude_code") |> Map.put("stop_proof", proof)
    assert {:error, :credential_revoked} = Switches.complete(switch_id, ctx.instance_credential, body)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake"
             )
           )
  end

  defp initiate_for_stop_test(ctx) do
    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(ctx.task, user_credential(ctx.user), %{
               from_run_id: ctx.run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    switch_id
  end

  defp stop_receipt(ctx, switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }
  end

  defp completion_body(switch_id, worktree_id, from_run_id, target) do
    %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => from_run_id,
      "outcome" => "completed",
      "stop_proof" => @proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-#{target}",
        "losses" => %{
          "encrypted_thinking_stripped" => 1,
          "role_flattened" => 1,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 2,
          "fallback_constructed_context" => 0
        }
      }
    }
  end
end
