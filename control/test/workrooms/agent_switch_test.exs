defmodule SymmetryControl.Workrooms.AgentSwitchTest do
  @moduledoc """
  Agent Switch: initiate fences the Writer Lock, an accepted Stop Proof ends the source
  Run without admitting anyone, and completion or abort settles the handoff exactly once.
  """
  use SymmetryControl.DataCase

  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Switches

  @session "target-session-1"
  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp initiate(world, run, attrs \\ %{}), do: World.initiate_switch(world, run, attrs)
  defp initiate!(world, run), do: World.initiate_switch!(world, run)

  defp fidelity(overrides \\ %{}), do: World.fidelity(Map.put(overrides, "seeded_target_session_id", @session))
  defp stop(world, run, switch_id, proof \\ nil), do: World.switch_stop(world, run, switch_id, proof)

  defp completion(run, switch_id, overrides \\ %{}),
    do: World.switch_completion(run, switch_id, Map.merge(%{"fidelity" => fidelity()}, overrides))

  defp complete(world, switch_id, body), do: World.complete_switch(world, switch_id, body)

  defp wakes(world), do: rows("execution_requests", workroom_id: world.room_id, target_agent_profile: "claude_code")

  describe "initiation" do
    test "fences the claim to the source run, asks it to stop once and expires its approvals", ctx do
      %{world: world, run: run} = ctx
      turn = World.start_turn!(world, run)

      {:ok, approval} =
        Approvals.request(world.room_id, run.run_id, run.credential, %{
          turn_id: turn.turn_id,
          claim_id: run.claim_id,
          payload: %{"tool" => "shell"}
        })

      # A browser-supplied transcript offset is not evidence and is never stored.
      assert {:ok, %{state: "pending", replayed: false} = initiated} = initiate(world, run, %{source_end_offset: 4096})

      assert %{active_switch_id: switch_id, owner_run_id: owner, fenced_until_stop_of_run_id: fenced} =
               World.claim(world)

      assert {switch_id, owner, fenced} == {initiated.switch_id, run.run_id, run.run_id}
      assert [%{kind: "abort"}] = rows("run_commands", run_id: run.run_id)
      assert row!("approval_requests", id: approval.approval_id).status == "expired"
      assert row!("agent_switch_handoffs", switch_id: switch_id).source_end_offset == nil

      assert {:ok, %{replayed: true, switch_id: ^switch_id}} = initiate(world, run)
      assert [_one] = rows("run_commands", run_id: run.run_id)
    end

    test "replays a client command and refuses a changed body", %{world: world, run: run} do
      attrs = %{client_command_id: "switch-1"}
      {:ok, first} = initiate(world, run, attrs)

      assert {:ok, %{replayed: true, switch_id: switch_id}} = initiate(world, run, attrs)
      assert switch_id == first.switch_id

      assert initiate(world, run, Map.put(attrs, :to_agent_profile, "omp")) == {:error, :idempotency_conflict}
      assert initiate(world, run, %{to_agent_profile: "omp"}) == {:error, :switch_already_active}
      assert count("agent_switch_handoffs", task_id: world.task_id) == 1
    end

    test "requires the driver seat at the current revision", %{world: world, run: run} do
      assert initiate(world, run, %{expected_driver_revision: 9}) == {:error, :driver_revision_mismatch}

      other = %{world | session: Fixtures.sign_in()}
      assert initiate(other, run) == {:error, :driver_required}
      assert World.claim(world).active_switch_id == nil
    end
  end

  describe "stop proof" do
    test "ends the source run and request, releases ownership and keeps the switch fence", ctx do
      %{world: world, run: run} = ctx
      switch_id = initiate!(world, run)

      assert {:ok, {:accepted, _}} = stop(world, run, switch_id)

      assert %{owner_run_id: nil, fenced_until_stop_of_run_id: nil, active_switch_id: ^switch_id} = World.claim(world)
      assert row!("runs", id: run.run_id).state == "stopped"
      assert row!("execution_requests", id: run.request_id).state == "done"
      assert row!("agent_switch_handoffs", switch_id: switch_id).state == "stop_proven"
      assert wakes(world) == []

      request_id = World.request!(world)
      assert World.admit(world, request_id: request_id) == {:error, :switch_in_progress}
    end

    test "refuses proof that does not match the handoff or the claim", %{world: world, run: run} do
      switch_id = initiate!(world, run)
      reviewer = World.run!(world, access: :readonly, agent: "reviewer")
      proof = World.stop_proof(run)

      refusals = [
        {"unknown claim", %{proof | "claim_id" => Ecto.UUID.generate()}, nil, :stop_proof_mismatch},
        {"not wait-stopped", %{proof | "wait_stopped" => false}, nil, :unproven_stop},
        {"handoff without a source fence", proof, {"agent_switch_handoffs", from_fence: nil}, :stop_proof_mismatch},
        {"claim owned by another live run", proof, {"worktree_claims", owner_run_id: reviewer.run_id}, :ownership_lost},
        {"claim bound to another claim id", proof,
         {"worktree_claims", owner_fence: %{"claim_id" => Ecto.UUID.generate()}}, :ownership_lost},
        {"handoff no longer active on the claim", proof, {"worktree_claims", active_switch_id: nil}, :ownership_lost}
      ]

      for {label, sent, tamper, expected} <- refusals do
        # The savepoint undoes the hand-shaped state before the next row.
        Repo.transaction(fn ->
          case tamper do
            {"agent_switch_handoffs", changes} ->
              update!("agent_switch_handoffs", [switch_id: switch_id], changes)

            {"worktree_claims", changes} ->
              update!("worktree_claims", [worktree_id: world.worktree.id], changes)

            nil ->
              :ok
          end

          assert {label, stop(world, run, switch_id, sent)} == {label, {:error, expected}}
          Repo.rollback(:undo)
        end)
      end

      other = Fixtures.enroll(world.user)

      assert Runs.record_stop_proof(switch_id, World.switch_stop_body(switch_id, proof), other.credential) ==
               {:error, :unauthorized}

      assert row!("agent_switch_handoffs", switch_id: switch_id).state == "pending"
      assert row!("runs", id: run.run_id).state == "stopping"
    end

    test "replays without touching a replacement claim and refuses a changed replay", %{world: world, run: run} do
      switch_id = initiate!(world, run)
      {:ok, {:accepted, _}} = stop(world, run, switch_id)
      {:ok, completed} = complete(world, switch_id, completion(run, switch_id))
      replacement = World.admit!(world, request_id: completed.wake_request_id)
      claim = World.claim(world)

      assert {:ok, {:replayed, %{"replayed" => true}}} = stop(world, run, switch_id)
      assert World.claim(world) == claim
      assert claim.owner_run_id == replacement.run_id

      assert stop(world, run, switch_id, World.stop_proof(run, "windows_job_object")) == {:error, :stop_proof_mismatch}

      changed = %{World.switch_stop_body(switch_id, World.stop_proof(run)) | "fidelity" => fidelity(%{"loaded" => false})}

      assert Runs.record_stop_proof(switch_id, changed, world.instance.credential) == {:error, :idempotency_conflict}
    end
  end

  describe "completion" do
    test "waits for the stop proof and must repeat it", %{world: world, run: run} do
      switch_id = initiate!(world, run)
      body = completion(run, switch_id)

      assert complete(world, switch_id, body) == {:error, :stop_not_proven}

      {:ok, {:accepted, _}} = stop(world, run, switch_id)

      for {proof, expected} <- [
            {World.stop_proof(run, "windows_job_object"), :stop_proof_mismatch},
            {%{World.stop_proof(run) | "claim_id" => Ecto.UUID.generate()}, :stop_proof_mismatch},
            {%{World.stop_proof(run) | "wait_stopped" => false}, :unproven_stop}
          ] do
        assert complete(world, switch_id, %{body | "stop_proof" => proof}) == {:error, expected}
      end

      assert World.claim(world).active_switch_id == switch_id
      assert wakes(world) == []
    end

    test "completed clears the fence, records fidelity and queues one seeded target wake", ctx do
      %{world: world, run: run} = ctx
      switch_id = initiate!(world, run)
      {:ok, {:accepted, _}} = stop(world, run, switch_id)

      assert {:ok, %{state: "completed", replayed: false} = completed} =
               complete(world, switch_id, completion(run, switch_id))

      assert completed.fidelity["resumed"] == nil
      assert completed.event["kind"] == "switch_receipt"
      assert %{owner_run_id: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil} = World.claim(world)

      assert {:ok, %{replayed: true, event: nil} = replay} = complete(world, switch_id, completion(run, switch_id))
      assert replay.wake_request_id == completed.wake_request_id
      assert [%{id: wake_id, state: "pending", disposition: "wake"}] = wakes(world)
      assert wake_id == completed.wake_request_id

      assert complete(world, switch_id, completion(run, switch_id, %{"fidelity" => fidelity(%{"loaded" => false})})) ==
               {:error, :idempotency_conflict}

      target = World.admit!(world, request_id: wake_id)
      assert target.receipt["target_agent_profile"] == "claude_code"

      assert %{"switch_id" => ^switch_id, "seeded_target_session_id" => @session} = target.receipt["seed_payload"]
    end

    test "aborted clears the fence with a notice and no wake", %{world: world, run: run} do
      switch_id = initiate!(world, run)
      {:ok, {:accepted, _}} = stop(world, run, switch_id)
      body = completion(run, switch_id, %{"outcome" => "aborted", "error" => "conversion failed"})

      assert {:ok, %{state: "aborted", replayed: false, error: "conversion failed"} = aborted} =
               complete(world, switch_id, body)

      assert aborted.event["payload"]["notice"] == "agent_switch_aborted"
      assert {:ok, %{state: "aborted", replayed: true}} = complete(world, switch_id, body)
      assert World.claim(world).active_switch_id == nil
      assert wakes(world) == []

      # The worktree is free again, and the room shows the newest switch.
      next = World.run!(world)
      {:ok, %{switch_id: newest}} = initiate(world, next, %{to_agent_profile: "omp"})
      {:ok, projection} = SymmetryControl.Workrooms.Query.room_state_projection(world.room_id)
      assert %{"switch_id" => ^newest, "to_agent_profile" => "omp"} = projection["latest_switch"]
    end
  end

  describe "resume confirmation" do
    setup %{world: world, run: run} do
      switch_id = initiate!(world, run)
      {:ok, {:accepted, _}} = stop(world, run, switch_id)
      {:ok, completed} = complete(world, switch_id, completion(run, switch_id))
      target = World.admit!(world, request_id: completed.wake_request_id)
      turn = World.start_turn!(world, target)
      {:ok, _} = World.publish(world, target, turn.turn_id, "resumed", %{observed_native_session_id: @session})

      %{
        switch_id: switch_id,
        attrs: %{resumed: true, run_id: target.run_id, turn_id: turn.turn_id, native_session_id: @session}
      }
    end

    test "needs the room's target run, its settled turn and the seeded session", ctx do
      %{world: world, run: run, switch_id: switch_id, attrs: attrs} = ctx

      for {label, change, expected} <- [
            {"source run", %{run_id: run.run_id}, :run_not_in_room},
            {"unsettled turn", %{turn_id: "turn-unknown"}, :invalid_fidelity},
            {"other session", %{native_session_id: "other-session"}, :invalid_fidelity},
            {"blank turn", %{turn_id: " "}, :invalid_fidelity}
          ] do
        assert {label, Switches.record_resumed(switch_id, world.instance.credential, Map.merge(attrs, change))} ==
                 {label, {:error, expected}}
      end

      assert count("room_events", workroom_id: world.room_id, kind: "switch_receipt") == 1
    end

    test "is sequenced once, replays exactly and conflicts otherwise", ctx do
      %{world: world, switch_id: switch_id, attrs: attrs} = ctx
      record = &Switches.record_resumed(switch_id, world.instance.credential, &1)

      assert {:ok, %{"replayed" => false, "fidelity" => %{"resumed" => true}}} = record.(attrs)
      assert {:ok, %{"replayed" => true}} = record.(attrs)
      assert record.(%{attrs | resumed: false}) == {:error, :idempotency_conflict}
      # The completion receipt plus exactly one resume receipt.
      assert count("room_events", workroom_id: world.room_id, kind: "switch_receipt") == 2
    end
  end
end
