defmodule SymmetryControl.Execution.RunEndTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Execution.RunEnd
  alias SymmetryControl.Fixtures.Gdd
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Steering

  setup do
    World.freeze!()
    :ok
  end

  # A running writer with an open turn and one pending approval.
  defp running(world, agent \\ "codex") do
    run = World.run!(world, agent: agent)
    turn = World.start_turn!(world, run)
    {:ok, approval} = prompt(world, run, turn.turn_id)
    Map.merge(run, %{turn_id: turn.turn_id, approval_id: approval.approval_id})
  end

  defp prompt(world, run, turn_id) do
    Approvals.request(world.room_id, run.run_id, run.credential, %{
      turn_id: turn_id,
      claim_id: run.claim_id,
      payload: %{"tool_name" => "shell"}
    })
  end

  # Each cause ends the run through its public path and returns the transition id.
  defp end_by(:settle, _world, run) do
    {:ok, _} = World.settle(run, "succeeded", "settled-1")
    "settled-1"
  end

  defp end_by(:expire, _world, run) do
    World.expire!(run)
    "expire-" <> run.run_id
  end

  defp end_by(:switch, world, run) do
    switch_id = World.initiate_switch!(world, run)
    {:ok, {:accepted, _}} = World.switch_stop(world, run, switch_id)
    "switch-stop-" <> switch_id
  end

  defp end_by(:forfeit, world, run) do
    :ok = World.revoke(world)
    "forfeit-" <> run.run_id
  end

  defp run_row(run), do: row!("runs", id: run.run_id)
  defp request_state(run), do: row!("execution_requests", id: run.request_id).state
  defp receipt_row(run), do: row!("turn_receipts", run_id: run.run_id)
  defp room_version(world), do: row!("workrooms", id: world.room_id).state_version

  causes = [
    settle: {"succeeded", "done", "terminal"},
    expire: {"failed", "held_for_human", "expired"},
    switch: {"stopped", "done", "switched"},
    forfeit: {"forfeited", "held_for_human", "forfeited"}
  ]

  for {cause, {state, request_state, closed_reason}} <- causes do
    test "End by #{cause} records the terminal, projects the Request and closes the turn and approvals" do
      world = World.new()
      run = running(world)
      transition_id = end_by(unquote(cause), world, run)
      ended = run_row(run)

      assert {ended.state, ended.terminal_transition_id, ended.active_turn_id} ==
               {unquote(state), transition_id, nil}

      assert ended.terminal_body == World.terminal_body(run, transition_id, unquote(state))
      assert ended.terminal_body_sha256 == CanonicalJson.sha256(ended.terminal_body)
      assert request_state(run) == unquote(request_state)
      assert %{status: "closed", closed_reason: unquote(closed_reason)} = receipt_row(run)
      assert row!("approval_requests", id: run.approval_id).status == "expired"

      assert {:error, reason} =
               Steering.start_turn(run.run_id, run.credential, World.turn_attrs(run, turn_id: run.turn_id))

      # Forfeiture also revokes the caller.
      assert reason == if(unquote(cause) == :forfeit, do: :credential_revoked, else: :turn_closed)
      assert {:error, :no_runnable_request} = no_requeue(unquote(cause), world)

      if unquote(cause) != :forfeit do
        assert {:ok, {:replayed, _}} =
                 Runs.settle_terminal(run.run_id, transition_id, ended.terminal_body, world.instance.credential)
      end

      # Ending is never physical stop evidence, so only an explicit stop fact releases.
      if unquote(cause) not in [:switch, :forfeit] do
        assert World.claim(world).owner_run_id == run.run_id
        assert count("run_stops", run_id: run.run_id) == 0
      end
    end
  end

  defp no_requeue(:forfeit, _world), do: {:error, :no_runnable_request}
  defp no_requeue(_cause, world), do: World.admit(world)

  test "an ended writer keeps its claim and its Task stays occupied" do
    world = World.new()
    run = World.run!(world)
    {:ok, _} = World.settle(run, "failed")

    assert World.claim(world).owner_run_id == run.run_id
    World.request!(world)
    assert {:error, :worktree_claimed} = World.admit(world)
  end

  test "a stopped terminal settles the Request as done; failed holds it" do
    world = World.new()

    for {state, expected} <- [{"stopped", "done"}, {"failed", "held_for_human"}] do
      run = World.run!(world, access: :readonly, agent: "agent-#{state}")
      {:ok, _} = World.settle(run, state)
      assert request_state(run) == expected
    end
  end

  test "a daemon End whose id merely starts with expire- closes receipts as terminal" do
    world = World.new()
    run = running(world)
    {:ok, _} = World.settle(run, "failed", "expire-from-daemon")
    assert receipt_row(run).closed_reason == "terminal"
  end

  test "a superseded Request is never moved, and a Run of an older generation settles nothing" do
    world = World.new()
    superseded = World.run!(world, access: :readonly, agent: "one")
    older = World.run!(world, access: :readonly, agent: "two")
    update!("execution_requests", [id: superseded.request_id], state: "superseded")
    update!("execution_requests", [id: older.request_id], current_generation: 2)

    {:ok, _} = World.settle(superseded)
    assert request_state(superseded) == "superseded"

    World.expire!(older)
    assert request_state(older) == "running"
  end

  test "a batch forfeiture bumps each affected room once" do
    world = World.new()
    World.run!(world)
    World.run!(world, access: :readonly, agent: "claude_code")
    before = room_version(world)
    :ok = World.revoke(world)
    assert room_version(world) == before + 1
  end

  describe "end! on an already ended Run" do
    setup do
      world = World.new()
      run = running(world)
      {:ok, _} = World.settle(run)
      update!("turn_receipts", [run_id: run.run_id], status: "open", closed_reason: nil)
      update!("approval_requests", [id: run.approval_id], status: "pending")
      %{world: world, run: run}
    end

    defp end_again(world, run, cause) do
      {:ok, result} =
        Repo.transaction(fn ->
          fence = Fence.lock_execution!(run.run_id)
          RunEnd.end!(%{fence | room: Query.fetch_room!(world.room_id)}, cause)
        end)

      result
    end

    test "by switch only repairs a lagging Request", %{world: world, run: run} do
      update!("execution_requests", [id: run.request_id], state: "running")
      version = room_version(world)

      assert %{ended?: false, rooms: [_]} = end_again(world, run, {:switch, "s"})
      assert request_state(run) == "done"
      assert receipt_row(run).status == "open"
      assert row!("approval_requests", id: run.approval_id).status == "pending"
      assert %{ended?: false, rooms: []} = end_again(world, run, {:switch, "s"})
      assert room_version(world) == version
    end

    test "by forfeit closes leftovers and holds only an open Request", %{world: world, run: run} do
      version = room_version(world)

      assert %{ended?: false, rooms: [_], approval_events: [_]} = end_again(world, run, :forfeit)
      assert receipt_row(run).closed_reason == "forfeited"
      assert request_state(run) == "done"
      assert %{ended?: false, rooms: []} = end_again(world, run, :forfeit)

      for open <- ~w(pending running applied) do
        update!("execution_requests", [id: run.request_id], state: open)
        end_again(world, run, :forfeit)
        assert request_state(run) == "held_for_human"
      end

      assert room_version(world) == version
    end
  end

  describe "an already ended Run" do
    test "keeps its terminal when a switch stop arrives afterwards" do
      world = World.new()
      run = running(world)
      switch_id = World.initiate_switch!(world, run)
      {:ok, _} = World.settle(run, "stopped", "daemon-stop")
      before = run_row(run)
      update!("execution_requests", [id: run.request_id], state: "running")

      {:ok, {:accepted, _}} = World.switch_stop(world, run, switch_id)

      assert run_row(run) == before
      assert request_state(run) == "done"
      assert receipt_row(run).closed_reason == "terminal"
    end

    test "keeps its terminal under forfeiture, which closes leftovers and holds only open Requests" do
      world = World.new()
      run = running(world)
      {:ok, _} = World.settle(run)
      before = run_row(run)
      update!("turn_receipts", [run_id: run.run_id], status: "open", closed_reason: nil)
      update!("approval_requests", [id: run.approval_id], status: "pending")

      assert {:ok, receipt} = World.forfeit(world, declared_lost: true)

      assert {receipt["preserved_terminals"], receipt["forfeited_runs"]} == {1, 0}
      assert run_row(run) == before
      assert request_state(run) == "done"
      assert receipt_row(run).closed_reason == "forfeited"
      assert row!("approval_requests", id: run.approval_id).status == "expired"
    end
  end

  describe "request_stop" do
    test "moves the writer to stopping, queues one abort and expires approvals without ending it" do
      world = World.new()
      run = running(world)
      reader = World.run!(world, access: :readonly, agent: "claude_code")
      task = row!("tasks", id: world.task_id)

      {:ok, _} =
        Driver.pause_take_over(world.task_id, another_member_session(), %{
          expected_driver_revision: task.driver_revision,
          expected_mode_generation: task.mode_generation
        })

      assert %{state: "stopping", terminal_transition_id: nil} = run_row(run)
      assert [%{kind: "abort"}] = rows("run_commands", run_id: run.run_id)
      assert row!("approval_requests", id: run.approval_id).status == "expired"
      assert run_row(reader).state == "claimed"

      # A stopping Run may still publish its reply but never resumes.
      :ok = Runs.advance_observed_seq!(run.run_id, row!("workrooms", id: world.room_id).room_seq)

      {:ok, _} =
        Messages.publish_reply(world.room_id, run.run_id, run.credential, %{
          turn_id: run.turn_id,
          body: "wrapping up",
          claim_id: run.claim_id
        })

      assert run_row(run).state == "stopping"

      assert {:error, :run_not_active} =
               Steering.start_turn(run.run_id, run.credential, World.turn_attrs(run))
    end

    test "expires approvals of several Runs with contiguous event sequences and one abort each" do
      world = World.new()
      first = running(world)
      # A second writer on one worktree cannot be admitted; move the first claim out of the way.
      {:ok, _} = World.release(world, first)
      second = running(world, "claude_code")
      seq = row!("workrooms", id: world.room_id).room_seq
      task = row!("tasks", id: world.task_id)

      {:ok, _} =
        Driver.pause_take_over(world.task_id, another_member_session(), %{
          expected_driver_revision: task.driver_revision,
          expected_mode_generation: task.mode_generation
        })

      expired =
        "room_events"
        |> rows(workroom_id: world.room_id, kind: "approval_state")
        |> Enum.map(& &1.seq)
        |> Enum.filter(&(&1 > seq))
        |> Enum.sort()

      assert [first_seq, second_seq] = expired
      assert second_seq == first_seq + 1

      for run <- [first, second] do
        assert [%{kind: "abort"}] = rows("run_commands", run_id: run.run_id)
      end
    end

    # Pause is a take-over: it needs a member who is not already driving interactively.
    defp another_member_session, do: Fixtures.sign_in(Fixtures.user())
  end

  describe "turn projections" do
    test "activate_turn! refuses a Run that is not claimed or running" do
      world = World.new()
      run = World.run!(world)
      update!("runs", [id: run.run_id], state: "stopping")
      turn = %{turn_id: "t", seed_room_seq: 1, seed_sha256: "x", steer_mode: "next_turn", epoch_id: 0}

      assert_raise MatchError, fn -> Runs.activate_turn!(run.run_id, turn) end
    end

    test "activate_turn! clears dispatch markers; close_turn! and advance keep the Run state" do
      world = World.new()
      run = World.run!(world)
      update!("runs", [id: run.run_id], dispatched_turn_id: "d", dispatched_redaction_version: 3)
      turn = %{turn_id: "t", seed_room_seq: 4, seed_sha256: "x", steer_mode: "next_turn", epoch_id: 0}

      :ok = Runs.activate_turn!(run.run_id, turn)

      assert %{state: "running", dispatched_turn_id: nil, dispatched_redaction_version: nil, observed_room_seq: 4} =
               run_row(run)

      update!("runs", [id: run.run_id], state: "stopping")
      :ok = Runs.close_turn!(run.run_id, "t", "native-1")
      :ok = Runs.advance_observed_seq!(run.run_id, 9)

      assert %{state: "stopping", active_turn_id: nil, last_turn_id: "t", observed_room_seq: 9} = run_row(run)
      assert run_row(run).observed_native_session_id == "native-1"
    end
  end

  describe "never_started?" do
    defp never_run(id, overrides) do
      Map.merge(
        %{
          id: id,
          state: "failed",
          terminal_transition_id: nil,
          subject_commit_oid: nil,
          active_turn_id: nil,
          last_turn_id: nil
        },
        overrides
      )
    end

    test "is proven only by a turnless prelaunch End or an evidence-free expiry" do
      id = Ecto.UUID.generate()
      prelaunch = "prelaunch-" <> binary_part(Fixtures.sha256(id), 0, 32)
      expiry = "expire-" <> id

      cases = [
        {%{terminal_transition_id: prelaunch}, true},
        {%{terminal_transition_id: prelaunch, active_turn_id: "t"}, true},
        {%{terminal_transition_id: prelaunch, last_turn_id: "t"}, false},
        {%{terminal_transition_id: "prelaunch-other"}, false},
        {%{terminal_transition_id: expiry}, true},
        {%{terminal_transition_id: expiry, subject_commit_oid: Fixtures.oid()}, false},
        {%{terminal_transition_id: expiry, active_turn_id: "t"}, false},
        {%{terminal_transition_id: expiry, last_turn_id: "t"}, false},
        {%{terminal_transition_id: "daemon-end"}, false},
        {%{state: "claimed"}, false},
        {%{state: "stopped", terminal_transition_id: prelaunch}, false}
      ]

      for {overrides, expected} <- cases do
        assert {overrides, RunEnd.never_started?(never_run(id, overrides))} == {overrides, expected}
      end
    end

    test "an expiry with a turn receipt or a GDD intent is unproven" do
      world = Gdd.world()
      turned = World.run!(world, access: :readonly, agent: "claude_code")
      World.start_turn!(world, turned)
      {:ok, _} = World.settle(turned, "failed", "expire-" <> turned.run_id)
      update!("runs", [id: turned.run_id], last_turn_id: nil)
      refute RunEnd.never_started?(load(turned))

      stage = Gdd.stage_run!(world, "implement")
      {:ok, _} = World.settle(stage, "failed", "expire-" <> stage.run_id)
      assert RunEnd.never_started?(load(stage))

      attrs = Gdd.intent_attrs(world, "implement")
      {:ok, intent, :created} = SymmetryControl.Gdd.Intents.create(attrs, world.instance.credential)
      update!("gdd_stage_intents", [id: intent.id], admitted_run_id: stage.run_id)
      refute RunEnd.never_started?(load(stage))
    end

    defp load(run), do: row!("runs", id: run.run_id)
  end
end
