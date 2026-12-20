defmodule SymmetryControl.Workrooms.SwitchesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Switches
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

  test "stop proof acceptance rejects a proof without wait_stopped and keeps the claim fenced", ctx do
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
      "stop_proof" => Map.put(fenced_proof(ctx.run), "wait_stopped", false),
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:error, :unproven_stop} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    assert claim.owner_run_id == ctx.run.run_id
    assert claim.active_switch_id == initiated.switch_id
    assert claim.fenced_until_stop_of_run_id == ctx.run.run_id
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

  test "revoked instance credential is rejected by record_stop_proof and WriterLock.release!", ctx do
    {:ok, initiated} =
      Switches.initiate(ctx.task, user_credential(ctx.user), %{
        from_run_id: ctx.run.run_id,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1
      })

    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => ctx.run.run_id,
      "stop_proof" => fenced_proof(ctx.run),
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:error, :credential_revoked} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, ctx.instance_credential)

    claim = WriterLock.fetch(ctx.instance.id, ctx.worktree)
    fence = claim.owner_fence

    assert {:error, :credential_revoked} =
             WriterLock.release!(ctx.worktree, ctx.instance_credential, %{
               run_id: ctx.run.run_id,
               claim_id: fence["claim_id"],
               generation: fence["generation"],
               runtime_epoch: fence["runtime_epoch"],
               owner_session_id: fence["owner_session_id"],
               launch_id: fence["launch_id"],
               receipt_id: fence["receipt_id"],
               stop_proof: fenced_proof(ctx.run)
             })

    assert {:error, :credential_revoked} =
             WriterLock.acquire!(ctx.worktree, ctx.instance_credential, %{
               run_id: ctx.run.run_id,
               claim_id: fence["claim_id"],
               generation: fence["generation"],
               runtime_epoch: fence["runtime_epoch"],
               owner_session_id: fence["owner_session_id"],
               launch_id: fence["launch_id"],
               receipt_id: fence["receipt_id"]
             })

    local_wt =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    assert {:error, :credential_revoked} =
             SymmetryControl.Worktrees.release(
               %{
                 "local_worktree_id" => local_wt,
                 "owner_run_id" => ctx.run.run_id,
                 "claim_id" => fence["claim_id"],
                 "generation" => fence["generation"],
                 "runtime_epoch" => fence["runtime_epoch"],
                 "owner_session_id" => fence["owner_session_id"],
                 "launch_id" => fence["launch_id"],
                 "receipt_id" => fence["receipt_id"],
                 "stop_proof" => fenced_proof(ctx.run)
               },
               ctx.instance_credential
             )
  end

  test "revoked instance credential cannot complete a stop_proven switch or enqueue target B", ctx do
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
    assert :ok = SymmetryControl.Accounts.revoke_instance(ctx.instance.id, ctx.user.id)

    body =
      initiated.switch_id
      |> completion_body(ctx.worktree, ctx.run.run_id, "claude_code")
      |> Map.put("stop_proof", fenced_proof(ctx.run))

    assert {:error, :credential_revoked} = Switches.complete(initiated.switch_id, ctx.instance_credential, body)
    assert WriterLock.fetch(ctx.instance.id, ctx.worktree).active_switch_id == initiated.switch_id

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.target_agent_profile == "claude_code" and
                   e.disposition == "wake"
             )
           )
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
