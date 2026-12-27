defmodule SymmetryControl.Workrooms.SwitchesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.WriterLock

  @local_id String.duplicate("a", 64)

  setup do
    user = user()
    project = project()
    {instance_record, instance_token} = instance(user)
    worktree = worktree(instance_record, %{local_worktree_id: @local_id})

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

    body = completion_body(initiated.switch_id, ctx.run, "claude_code")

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
      "stop_proof" => stop_proof(ctx.run),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _}} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == nil

    body = completion_body(initiated.switch_id, ctx.run, "claude_code")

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

    assert {:ok, %{"target_agent_profile" => "claude_code", "access_mode" => "writer"} = target} =
             admit_writer(ctx, completed.wake_request_id)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).owner_run_id == target["run_id"]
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
      "stop_proof" => stop_proof(ctx.run),
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, _} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    body =
      initiated.switch_id
      |> completion_body(ctx.run, "omo")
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
      "stop_proof" => stop_proof(ctx.run),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, _} = Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    body =
      initiated.switch_id
      |> completion_body(ctx.run, "claude_code")
      |> put_in(["stop_proof", "os_mechanism"], "systemd_scope")

    assert {:error, :stop_proof_mismatch} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
  end

  test "old-writer wire release replays after switch completion and after a successor releases, without changing the claim",
       ctx do
    switch_id = initiate_for_stop_test(ctx)
    proof = stop_proof(ctx.run)
    stop_body = stop_receipt(switch_id, proof)
    assert {:ok, {:accepted, _}} = Runs.record_stop_proof(switch_id, stop_body, ctx.instance_credential)
    stopped_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert {:ok, %{state: "completed", wake_request_id: request_id}} =
             Switches.complete(switch_id, ctx.instance_credential, completion_body(switch_id, ctx.run, "claude_code"))

    claim_after_switch = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after_switch.owner_run_id == nil
    assert claim_after_switch.active_switch_id == nil

    wire_release = release_attrs(ctx.run, @local_id)
    assert {:ok, ack} = Worktrees.release(wire_release, ctx.instance_credential)
    assert ack.state == "unclaimed"
    assert ack.outcome == "released"
    assert ack.lock_version == stopped_claim.lock_version
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_switch

    wrong_claim = put_in(wire_release, ["stop_proof", "claim_id"], Ecto.UUID.generate())
    changed_proof = put_in(wire_release, ["stop_proof", "os_mechanism"], "systemd_scope")
    assert {:error, :stop_proof_mismatch} = Worktrees.release(wrong_claim, ctx.instance_credential)
    assert {:error, :idempotency_conflict} = Worktrees.release(changed_proof, ctx.instance_credential)

    assert {:ok, successor} = admit_writer(ctx, request_id)
    claim_with_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_with_successor.owner_run_id == successor["run_id"]

    assert {:ok, ^ack} = Worktrees.release(wire_release, ctx.instance_credential)
    assert {:error, :stop_proof_mismatch} = Worktrees.release(wrong_claim, ctx.instance_credential)
    assert {:error, :idempotency_conflict} = Worktrees.release(changed_proof, ctx.instance_credential)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_with_successor

    successor_release = release_attrs(successor, @local_id)
    assert {:ok, %{state: "unclaimed"}} = Worktrees.release(successor_release, ctx.instance_credential)
    claim_after_successor = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_after_successor.owner_run_id == nil

    assert {:ok, ^ack} = Worktrees.release(wire_release, ctx.instance_credential)
    assert {:error, :idempotency_conflict} = Worktrees.release(changed_proof, ctx.instance_credential)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_after_successor

    unused_local = String.duplicate("b", 64)
    unused_worktree = worktree(ctx.instance, %{local_worktree_id: unused_local})
    assert WriterLock.fetch(ctx.instance.id, unused_worktree) == nil

    # A different registered worktree cannot replay a stop or invent a release.
    assert {:error, :stop_proof_mismatch} =
             Worktrees.release(Map.put(successor_release, "local_worktree_id", unused_local), ctx.instance_credential)

    never_owned = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task})

    assert {:error, :worktree_claim_not_found} =
             Worktrees.release(release_attrs(never_owned, unused_local), ctx.instance_credential)
  end

  test "a stop proof without WaitStopped leaves the source claim and switch fenced", ctx do
    switch_id = initiate_for_stop_test(ctx)
    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_before.owner_run_id == ctx.run.run_id
    assert claim_before.active_switch_id == switch_id
    assert claim_before.fenced_until_stop_of_run_id == ctx.run.run_id

    proof = Map.put(stop_proof(ctx.run), "wait_stopped", false)

    assert {:error, :unproven_stop} =
             Runs.record_stop_proof(switch_id, stop_receipt(switch_id, proof), ctx.instance_credential)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == claim_before
  end

  test "revoked instance cannot prove stop, release or admit a writer", ctx do
    switch_id = initiate_for_stop_test(ctx)

    request_id =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "chat_turn",
        disposition: "wake",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0
      })

    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)
    cleared_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert Map.take(cleared_claim, [
             :owner_run_id,
             :owner_fence,
             :active_switch_id,
             :fenced_until_stop_of_run_id
           ]) == %{
             owner_run_id: nil,
             owner_fence: nil,
             active_switch_id: nil,
             fenced_until_stop_of_run_id: nil
           }

    proof = stop_proof(ctx.run)

    assert {:error, :credential_revoked} =
             Runs.record_stop_proof(switch_id, stop_receipt(switch_id, proof), ctx.instance_credential)

    wire = release_attrs(ctx.run, @local_id)
    assert {:error, :credential_revoked} = WriterLock.release!(ctx.worktree, ctx.instance_credential, wire)
    assert {:error, :credential_revoked} = Worktrees.release(wire, ctx.instance_credential)
    assert {:error, :credential_revoked} = admit_writer(ctx, request_id)

    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == cleared_claim
    refute Repo.exists?(from(r in "runs", where: r.execution_request_id == type(^request_id, :binary_id)))
  end

  test "revoked instance cannot complete a stop-proven switch or enqueue the target", ctx do
    switch_id = initiate_for_stop_test(ctx)
    proof = stop_proof(ctx.run)

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(switch_id, stop_receipt(switch_id, proof), ctx.instance_credential)

    claim_before = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim_before.active_switch_id == switch_id

    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)
    cleared_claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)

    assert Map.take(cleared_claim, [
             :owner_run_id,
             :owner_fence,
             :active_switch_id,
             :fenced_until_stop_of_run_id
           ]) == %{
             owner_run_id: nil,
             owner_fence: nil,
             active_switch_id: nil,
             fenced_until_stop_of_run_id: nil
           }

    body = completion_body(switch_id, ctx.run, "claude_code")
    assert {:error, :credential_revoked} = Switches.complete(switch_id, ctx.instance_credential, body)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree) == cleared_claim

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake"
             )
           )
  end

  defp admit_writer(ctx, request_id) do
    Admission.admit_next(ctx.room, ctx.instance_credential, %{
      request_id: request_id,
      claim_id: Ecto.UUID.generate(),
      local_worktree_id: @local_id
    })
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

  defp stop_receipt(switch_id, proof) do
    %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }
  end

  defp completion_body(switch_id, run, target) do
    %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "outcome" => "completed",
      "stop_proof" => stop_proof(run),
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
