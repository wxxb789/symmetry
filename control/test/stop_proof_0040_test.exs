defmodule SymmetryControl.StopProof0040Test do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.Occupancy0049bHelpers

  alias SymmetryControl.Accounts
  alias SymmetryControl.Contracts
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.RunStops

  require RunStops

  defp assert_error(response, status, error) do
    assert {response.status, json_body(response)["error"]} == {status, error}
  end

  defp bound_world! do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    Map.merge(ctx, %{task_id: task, room_id: room})
  end

  defp admitted_run!(ctx) do
    seq = wake!(ctx, ctx.room_id, "wake-#{System.unique_integer([:positive])}")
    request = request_at!(ctx.room_id, seq)
    claim_id = uuid7()

    response =
      admit_as(ctx.alice_instance_token, ctx.room_id, %{
        "claim_id" => claim_id,
        "local_worktree_id" => ctx.local_worktree_id,
        "request_id" => request.id
      })

    assert response.status == 200, response.resp_body
    run = json_body(response)

    %{
      ctx: ctx,
      task_id: ctx.task_id,
      room_id: ctx.room_id,
      request: request,
      claim_id: claim_id,
      run: run,
      run_id: run["run_id"]
    }
  end

  defp proof(run_id, claim_id, mechanism \\ "linux_process_group") do
    %{
      "run_id" => run_id,
      "claim_id" => claim_id,
      "os_mechanism" => mechanism,
      "wait_stopped" => true
    }
  end

  defp release_body(local_id, stop_proof) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => local_id,
      "stop_proof" => stop_proof
    }
  end

  defp no_launch_body(ctx, run_id, claim_id) do
    %{
      "schema_version" => "symmetry.v2.no_launch_stop",
      "local_worktree_id" => ctx.local_worktree_id,
      "run_id" => run_id,
      "claim_id" => claim_id
    }
  end

  defp no_launch!(ctx, run_id, claim_id) do
    post_as(
      ctx.alice_instance_token,
      "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/no-launch-stop",
      no_launch_body(ctx, run_id, claim_id)
    )
  end

  defp switch_receipt_body(switch_id, stop_proof) do
    %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "stop_proof" => stop_proof,
      "fidelity" => %{
        "converted" => false,
        "installed" => false,
        "loaded" => false,
        "resumed" => false,
        "losses" => []
      }
    }
  end

  defp switch_completion_body(switch_id, stop_proof) do
    %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "outcome" => "aborted",
      "stop_proof" => stop_proof,
      "fidelity" => %{
        "converted" => false,
        "installed" => false,
        "loaded" => false,
        "resumed" => false,
        "seeded_target_session_id" => nil,
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }
  end

  defp initiate_switch!(ctx, task_id, run_id) do
    response =
      post_session_as(ctx.alice_token, "/api/v2/tasks/#{task_id}/switch", %{
        "to_agent_profile" => "claude",
        "from_run_id" => run_id,
        "expected_driver_revision" => 1,
        "client_command_id" => "switch-#{System.unique_integer([:positive])}"
      })

    assert response.status == 202, response.resp_body
    json_body(response)["switch_id"]
  end

  defp stop_switch!(ctx, switch_id, stop_proof) do
    put_as(
      ctx.alice_instance_token,
      "/api/v2/receipts/stop-proof/#{switch_id}",
      switch_receipt_body(switch_id, stop_proof)
    )
  end

  defp complete_switch!(ctx, switch_id, stop_proof) do
    put_as(
      ctx.alice_instance_token,
      "/api/v2/receipts/switch-completion/#{switch_id}",
      switch_completion_body(switch_id, stop_proof)
    )
  end

  defp handoff_row(switch_id) do
    Repo.one!(
      from(h in "agent_switch_handoffs",
        where: h.switch_id == type(^switch_id, :binary_id),
        select: %{
          state: h.state,
          from_fence: h.from_fence,
          stop_proof: h.stop_proof,
          from_run_id: h.from_run_id
        }
      )
    )
    |> Map.update!(:from_run_id, &UUID.string/1)
  end

  defp no_launch_rows(run_id) do
    Repo.all(
      from(s in "run_no_launch_stops",
        where: s.run_id == type(^run_id, :binary_id),
        select: %{
          run_id: s.run_id,
          claim_id: s.claim_id,
          instance_id: s.instance_id,
          worktree_id: s.worktree_id,
          local_worktree_id: s.local_worktree_id,
          ack_lock_version: s.ack_lock_version,
          recorded_at: s.recorded_at
        }
      )
    )
    |> Enum.map(fn row ->
      %{
        row
        | run_id: UUID.string(row.run_id),
          claim_id: UUID.string(row.claim_id),
          instance_id: UUID.string(row.instance_id),
          worktree_id: UUID.string(row.worktree_id)
      }
    end)
  end

  defp terminal_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          terminal_transition_id: r.terminal_transition_id,
          terminal_body: r.terminal_body,
          terminal_body_sha256: r.terminal_body_sha256
        }
      )
    )
  end

  defp request_state(request_id) do
    Repo.one!(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id), select: e.state))
  end

  defp handoff_count, do: Repo.aggregate(from(h in "agent_switch_handoffs"), :count)

  defp prelaunch_transition_id(run_id) do
    "prelaunch-" <> binary_part(:sha256 |> :crypto.hash(run_id) |> Base.encode16(case: :lower), 0, 32)
  end

  defp end_terminal!(run, transition_id, state \\ "failed") do
    put_as(run["run_token"], "/api/v2/runs/#{run["run_id"]}/terminal/#{transition_id}", %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "claim_id" => run["claim_id"],
      "transition_id" => transition_id,
      "state" => state
    })
  end

  test "StopProof validator accepts only the exact four required fields" do
    valid = proof(Ecto.UUID.generate(), Ecto.UUID.generate())
    assert Contracts.validate("stop-proof", valid) == :ok
    assert RunStops.normalize_proof(valid) == {:ok, valid}

    for field <- ~w(run_id claim_id os_mechanism wait_stopped) do
      malformed = Map.delete(valid, field)
      assert {:error, :schema_invalid, _detail} = Contracts.validate("stop-proof", malformed)
      assert RunStops.normalize_proof(malformed) == :error
    end

    for retired <- ~w(launch_id receipt_id generation runtime_epoch owner_session_id) do
      malformed = Map.put(valid, retired, "retired")

      assert {:error, :schema_invalid, _detail} = Contracts.validate("stop-proof", malformed)
      assert RunStops.normalize_proof(malformed) == :error
    end

    assert {:error, :schema_invalid, _detail} = Contracts.validate("stop-proof", Map.put(valid, "wait_stopped", false))
    assert {:error, :schema_invalid, _detail} = Contracts.validate("stop-proof", Map.put(valid, "os_mechanism", "other"))
    assert RunStops.normalize_proof(Map.put(valid, "wait_stopped", false)) == :error

    release = release_body(String.duplicate("a", 64), Map.put(valid, "launch_id", "launch-1"))
    assert {:error, :schema_invalid, _detail} = Contracts.validate("worktree-release", release)
  end

  test "switch stop rejects an unknown claim, settles once with the matching claim, and completion validates the proof" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)
    switch_id = initiate_switch!(ctx, ar.task_id, ar.run_id)

    handoff = handoff_row(switch_id)
    assert handoff.state == "pending"
    assert handoff.from_fence == %{"claim_id" => ar.claim_id}
    assert handoff.from_run_id == ar.run_id

    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert claim_before.active_switch_id == switch_id
    assert claim_before.owner_run_id == ar.run_id
    assert claim_before.fenced_until_stop_of_run_id == ar.run_id
    assert run_row(ar.run_id).state == "stopping"

    wrong = proof(ar.run_id, uuid7())
    refused = stop_switch!(ctx, switch_id, wrong)
    assert_error(refused, 409, "stop_proof_mismatch")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert stop_rows(ar.run_id) == []
    assert handoff_row(switch_id).state == "pending"
    assert terminal_row(ar.run_id).terminal_transition_id == nil

    accepted = stop_switch!(ctx, switch_id, proof(ar.run_id, ar.claim_id))
    assert accepted.status == 200, accepted.resp_body
    receipt = json_body(accepted)
    assert receipt["kind"] == "stop_proof"
    assert receipt["id"] == switch_id
    assert receipt["outcome"] == "accepted"
    assert receipt["replayed"] == false

    [stop] = stop_rows(ar.run_id)
    assert stop.stop_proof == proof(ar.run_id, ar.claim_id)

    claim_after = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert claim_after.owner_run_id == nil
    assert claim_after.owner_fence == nil
    assert claim_after.fenced_until_stop_of_run_id == nil
    assert claim_after.active_switch_id == switch_id
    assert claim_after.lock_version == claim_before.lock_version + 1

    settled_handoff = handoff_row(switch_id)
    assert settled_handoff.state == "stop_proven"
    assert settled_handoff.stop_proof == proof(ar.run_id, ar.claim_id)

    terminal = terminal_row(ar.run_id)
    transition_id = "switch-stop-" <> switch_id
    assert terminal.state == "stopped"
    assert terminal.terminal_transition_id == transition_id

    assert terminal.terminal_body == %{
             "schema_version" => "symmetry.v2.terminal_transition",
             "claim_id" => ar.claim_id,
             "transition_id" => transition_id,
             "state" => "stopped"
           }

    refute Map.has_key?(terminal.terminal_body, "generation")
    refute Map.has_key?(terminal.terminal_body, "runtime_epoch")
    assert request_state(ar.request.id) == "done"

    replay = stop_switch!(ctx, switch_id, proof(ar.run_id, ar.claim_id))
    assert replay.status == 200
    replay_receipt = json_body(replay)
    assert replay_receipt["outcome"] == "replayed"
    assert replay_receipt["replayed"] == true
    assert length(stop_rows(ar.run_id)) == 1
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_after
    assert terminal_row(ar.run_id) == terminal

    wrong_completion = complete_switch!(ctx, switch_id, proof(ar.run_id, uuid7()))
    assert_error(wrong_completion, 409, "stop_proof_mismatch")
    assert handoff_row(switch_id).state == "stop_proven"
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_after

    completed = complete_switch!(ctx, switch_id, proof(ar.run_id, ar.claim_id))
    assert completed.status == 200, completed.resp_body
    assert json_body(completed)["state"] == "aborted"
    assert handoff_row(switch_id).state == "aborted"

    final_claim = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert final_claim.owner_run_id == nil
    assert final_claim.active_switch_id == nil
    assert final_claim.fenced_until_stop_of_run_id == nil
    assert length(stop_rows(ar.run_id)) == 1
    assert terminal_row(ar.run_id) == terminal
  end

  test "NoLaunchStop records a separate fact, replays idempotently, cannot seed a switch, and leaves successors untouched" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)

    claimed_refused = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert_error(claimed_refused, 422, "unproven_stop")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert no_launch_rows(ar.run_id) == []
    assert stop_rows(ar.run_id) == []

    ended = end_terminal!(ar.run, prelaunch_transition_id(ar.run_id))
    assert ended.status == 200, ended.resp_body
    run_before = run_row(ar.run_id)
    assert run_before.terminal_transition_id == prelaunch_transition_id(ar.run_id)

    response = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert response.status == 200, response.resp_body
    ack = json_body(response)
    assert ack["schema_version"] == "symmetry.v2.worktree_ack"
    assert ack["state"] == "unclaimed"
    assert ack["outcome"] == "released"
    assert ack["lock_version"] == claim_before.lock_version + 1
    assert ack["owner_run_id"] == nil

    assert stop_rows(ar.run_id) == []
    assert [fact] = no_launch_rows(ar.run_id)
    assert fact.run_id == ar.run_id
    assert fact.claim_id == ar.claim_id
    assert fact.instance_id == ctx.alice_instance_id
    assert fact.worktree_id == ctx.worktree_id
    assert fact.local_worktree_id == ctx.local_worktree_id
    assert fact.ack_lock_version == ack["lock_version"]
    assert %DateTime{} = fact.recorded_at

    cleared = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert cleared.owner_run_id == nil
    assert cleared.owner_fence == nil
    assert cleared.fenced_until_stop_of_run_id == nil
    assert cleared.lock_version == ack["lock_version"]
    assert run_row(ar.run_id) == run_before
    assert terminal_row(ar.run_id).terminal_transition_id == prelaunch_transition_id(ar.run_id)

    replay = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert replay.status == 200
    assert json_body(replay) == ack
    assert no_launch_rows(ar.run_id) == [fact]
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == cleared

    before_handoffs = handoff_count()

    switch_attempt =
      post_session_as(ctx.alice_token, "/api/v2/tasks/#{ar.task_id}/switch", %{
        "to_agent_profile" => "claude",
        "from_run_id" => ar.run_id,
        "expected_driver_revision" => 1,
        "client_command_id" => "switch-after-no-launch"
      })

    assert_error(switch_attempt, 409, "run_not_active")
    assert handoff_count() == before_handoffs
    assert stop_rows(ar.run_id) == []

    successor_seq = wake!(ctx, ctx.room_id, "wake-successor")
    successor_request = request_at!(ctx.room_id, successor_seq)
    successor_claim_id = uuid7()

    successor =
      admit_as(ctx.alice_instance_token, ctx.room_id, %{
        "claim_id" => successor_claim_id,
        "local_worktree_id" => ctx.local_worktree_id,
        "request_id" => successor_request.id
      })

    assert successor.status == 200, successor.resp_body
    successor_run = json_body(successor)
    successor_claim = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert successor_claim.owner_run_id == successor_run["run_id"]
    assert successor_claim.owner_fence == %{"claim_id" => successor_claim_id}

    old_replay = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert old_replay.status == 200
    assert json_body(old_replay) == ack
    assert no_launch_rows(ar.run_id) == [fact]
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == successor_claim
    assert stop_rows(successor_run["run_id"]) == []
    assert no_launch_rows(successor_run["run_id"]) == []
  end

  test "NoLaunchStop refuses wrong claims, started Runs, and runs with WaitStopped evidence" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)

    wrong = no_launch!(ctx, ar.run_id, uuid7())
    assert_error(wrong, 409, "stop_proof_mismatch")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert no_launch_rows(ar.run_id) == []
    assert stop_rows(ar.run_id) == []

    started =
      post_as(ar.run["run_token"], "/api/v2/runs/#{ar.run_id}/turns", %{
        "claim_id" => ar.claim_id,
        "turn_id" => "turn-started-before-no-launch",
        "seed_room_seq" => ar.run["seed_room_seq"],
        "redaction_version" => ar.run["redaction_version"]
      })

    assert started.status == 200, started.resp_body
    assert run_row(ar.run_id).active_turn_id == "turn-started-before-no-launch"

    refused = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert_error(refused, 422, "unproven_stop")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert no_launch_rows(ar.run_id) == []
    assert stop_rows(ar.run_id) == []

    wait_ctx = bound_world!()
    wait_ar = admitted_run!(wait_ctx)

    release =
      post_as(
        wait_ctx.alice_instance_token,
        "/api/v2/instances/#{wait_ctx.alice_instance_id}/worktree-claims/release",
        release_body(wait_ctx.local_worktree_id, proof(wait_ar.run_id, wait_ar.claim_id))
      )

    assert release.status == 200, release.resp_body
    assert length(stop_rows(wait_ar.run_id)) == 1

    cannot_replace = no_launch!(wait_ctx, wait_ar.run_id, wait_ar.claim_id)
    assert_error(cannot_replace, 422, "unproven_stop")
    assert no_launch_rows(wait_ar.run_id) == []
    assert length(stop_rows(wait_ar.run_id)) == 1
  end

  test "NoLaunchStop satisfies the stored pause target while legacy or run-only targets stay fail-closed" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ar.task_id, :binary_id)),
      set: [pausing_until_stop_of_run_id: UUID.dump!(ar.run_id), pausing_until_stop_of_launch_id: ar.claim_id]
    )

    task = Tasks.lock!(ar.task_id)
    assert RunStops.pause_blocked?(task)
    assert RunStops.pause_blocked?(%{task | pausing_until_stop_of_launch_id: nil})
    refute RunStops.pause_blocked?(%{task | pausing_until_stop_of_run_id: nil})

    ended = end_terminal!(ar.run, prelaunch_transition_id(ar.run_id))
    assert ended.status == 200, ended.resp_body

    assert RunStops.pause_blocked?(task)
    stopped = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert stopped.status == 200, stopped.resp_body
    refute RunStops.pause_blocked?(Tasks.lock!(ar.task_id))
    assert RunStops.pause_blocked?(%{task | pausing_until_stop_of_launch_id: "legacy-launch-without-claim"})
    refute Repo.exists?(
             from(t in "tasks",
               where:
                 t.id == type(^ar.task_id, :binary_id) and
                   RunStops.pause_blocked(t.pausing_until_stop_of_run_id, t.pausing_until_stop_of_launch_id)
             )
           )
  end

  test "NoLaunchStop accepts a prelaunch End after StartTurn but refuses a started Run with a prelaunch-looking End" do
    ctx = bound_world!()
    started = admitted_run!(ctx)

    start =
      post_as(started.run["run_token"], "/api/v2/runs/#{started.run_id}/turns", %{
        "claim_id" => started.claim_id,
        "turn_id" => "turn-forged-prelaunch",
        "seed_room_seq" => started.run["seed_room_seq"],
        "redaction_version" => started.run["redaction_version"]
      })

    assert start.status == 200, start.resp_body
    forged_end = end_terminal!(started.run, "prelaunch-forged-" <> started.run_id)
    assert forged_end.status == 200, forged_end.resp_body
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)

    refused = no_launch!(ctx, started.run_id, started.claim_id)
    assert_error(refused, 422, "unproven_stop")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert no_launch_rows(started.run_id) == []
    assert stop_rows(started.run_id) == []

    prelaunch_ctx = bound_world!()
    ar = admitted_run!(prelaunch_ctx)

    turn =
      post_as(ar.run["run_token"], "/api/v2/runs/#{ar.run_id}/turns", %{
        "claim_id" => ar.claim_id,
        "turn_id" => "turn-prelaunch-end",
        "seed_room_seq" => ar.run["seed_room_seq"],
        "redaction_version" => ar.run["redaction_version"]
      })

    assert turn.status == 200, turn.resp_body
    transition_id = prelaunch_transition_id(ar.run_id)
    ended = end_terminal!(ar.run, transition_id)
    assert ended.status == 200, ended.resp_body
    before = terminal_row(ar.run_id)
    assert before.state == "failed"
    assert before.terminal_transition_id == transition_id
    assert run_row(ar.run_id).last_turn_id == nil

    response = no_launch!(prelaunch_ctx, ar.run_id, ar.claim_id)
    assert response.status == 200, response.resp_body
    ack = json_body(response)
    assert ack["state"] == "unclaimed"
    assert ack["outcome"] == "released"
    assert terminal_row(ar.run_id) == before
    assert stop_rows(ar.run_id) == []
    assert [fact] = no_launch_rows(ar.run_id)
    assert fact.claim_id == ar.claim_id

    replay = no_launch!(prelaunch_ctx, ar.run_id, ar.claim_id)
    assert replay.status == 200
    assert json_body(replay) == ack
    assert terminal_row(ar.run_id) == before
    assert no_launch_rows(ar.run_id) == [fact]
  end

  test "NoLaunchStop settles after Expire beyond terminal grace without reopening the Run, and expiry retains occupancy" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ar.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), second: -3600)]
    )

    assert {:ok, :expired} = Runs.expire_run(ar.run_id)

    expired_terminal = terminal_row(ar.run_id)
    assert expired_terminal.state == "failed"
    assert expired_terminal.terminal_transition_id == "expire-" <> ar.run_id
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).owner_run_id == ar.run_id
    assert stop_rows(ar.run_id) == []
    assert no_launch_rows(ar.run_id) == []

    response = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert response.status == 200, response.resp_body
    ack = json_body(response)
    assert ack["state"] == "unclaimed"
    assert ack["outcome"] == "released"

    assert terminal_row(ar.run_id) == expired_terminal
    assert stop_rows(ar.run_id) == []
    assert [fact] = no_launch_rows(ar.run_id)
    assert fact.claim_id == ar.claim_id
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).owner_run_id == nil

    replay = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert replay.status == 200
    assert json_body(replay) == ack
    assert terminal_row(ar.run_id) == expired_terminal
    assert no_launch_rows(ar.run_id) == [fact]
  end

  test "exact Admit replay after Expire returns the Run identity without a token so NoLaunchStop can clear occupancy" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    lease_before = lease_row(ar.run_id)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ar.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), second: -3600)]
    )

    assert {:ok, :expired} = Runs.expire_run(ar.run_id)
    expired_terminal = terminal_row(ar.run_id)
    assert expired_terminal.terminal_transition_id == "expire-" <> ar.run_id
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).owner_run_id == ar.run_id

    replay =
      admit_as(ctx.alice_instance_token, ctx.room_id, %{
        "claim_id" => ar.claim_id,
        "local_worktree_id" => ctx.local_worktree_id,
        "request_id" => ar.request.id
      })

    assert replay.status == 200, replay.resp_body
    receipt = json_body(replay)
    assert receipt["run_id"] == ar.run_id
    assert receipt["claim_id"] == ar.claim_id
    assert receipt["local_worktree_id"] == ctx.local_worktree_id
    assert receipt["run_token"] == ""
    assert lease_row(ar.run_id).lease_token_sha256 == lease_before.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert terminal_row(ar.run_id) == expired_terminal

    stopped = no_launch!(ctx, ar.run_id, ar.claim_id)
    assert stopped.status == 200, stopped.resp_body
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).owner_run_id == nil
    assert [fact] = no_launch_rows(ar.run_id)
    assert fact.run_id == ar.run_id
    assert fact.claim_id == ar.claim_id
    assert terminal_row(ar.run_id) == expired_terminal
  end

  test "Forfeit never satisfies WaitStopped and NoLaunchStop cannot clear a switch fence" do
    ctx = bound_world!()
    ar = admitted_run!(ctx)

    assert :ok = Accounts.revoke_instance(ctx.alice_instance_id, ctx.alice.id)
    assert run_row(ar.run_id).state == "forfeited"
    assert stop_rows(ar.run_id) == []
    assert RunStops.stopped?(ar.run_id) == false
    assert no_launch_rows(ar.run_id) == []

    switch_ctx = bound_world!()
    switch_ar = admitted_run!(switch_ctx)
    switch_id = initiate_switch!(switch_ctx, switch_ar.task_id, switch_ar.run_id)
    claim_before = claim_row(switch_ctx.alice_instance_id, switch_ctx.worktree_id)
    assert claim_before.active_switch_id == switch_id

    refused = no_launch!(switch_ctx, switch_ar.run_id, switch_ar.claim_id)
    assert_error(refused, 409, "switch_in_progress")
    assert claim_row(switch_ctx.alice_instance_id, switch_ctx.worktree_id) == claim_before
    assert handoff_row(switch_id).state == "pending"
    assert stop_rows(switch_ar.run_id) == []
    assert no_launch_rows(switch_ar.run_id) == []
  end
end
