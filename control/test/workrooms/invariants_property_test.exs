defmodule SymmetryControl.Workrooms.InvariantsPropertyTest do
  @moduledoc """
  Any interleaving of room, turn, switch, release and pause operations keeps the writer,
  hop, reconcile, watermark and switch-wake invariants. Operations that are not legal in
  the current state must be refused, so they are applied blindly and checked after each step.
  """
  use SymmetryControl.DataCase
  use ExUnitProperties

  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering

  # Nothing mentions this agent, so every request for it comes from a switch completion.
  @target "claude_code"
  @max_hops 2

  property "no operation sequence breaks the room invariants" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    project = Fixtures.project()

    operation =
      frequency([
        {2, constant(:admit)},
        {2, constant(:start_turn)},
        {2, constant(:post)},
        {2, constant(:publish)},
        {1, constant(:hold)},
        {1, constant(:ack_steer)},
        {2, constant(:switch)},
        {3, constant(:switch_stop)},
        {3, constant(:switch_complete)},
        {1, constant(:release)},
        {1, constant(:pause)},
        {2, constant(:competing_admit)}
      ])

    check all(operations <- list_of(operation, length: 10), max_runs: 15) do
      world = World.new(user: user, instance: instance, project_id: project)
      update!("workrooms", [id: world.room_id], max_agent_hops: @max_hops, agent_hops_remaining: @max_hops)

      rival =
        World.bind!(%{
          World.new(user: user, instance: instance, project_id: project, bind: false)
          | worktree: world.worktree
        })

      World.request!(world)
      World.request!(rival)

      # Every case starts with an admitted writer so that switch paths are reachable.
      Enum.reduce(operations, admit(world, []), fn operation, runs ->
        runs = apply_op(operation, world, rival, runs)
        assert_invariants(world, rival)
        runs
      end)
    end
  end

  defp apply_op(:admit, world, _rival, runs), do: admit(world, runs)
  defp apply_op(:competing_admit, _world, rival, runs), do: admit(rival, runs)

  defp apply_op(:post, world, _rival, runs) do
    World.post!(world, "@codex and @omp continue")
    runs
  end

  defp apply_op(:start_turn, world, _rival, runs) do
    each(world, runs, &Steering.start_turn(&1.run_id, &1.credential, World.turn_attrs(&1)))
  end

  defp apply_op(:publish, world, _rival, runs) do
    each(world, runs, &World.publish(world, &1, turn_id(&1), "@omp @pi over to you"))
  end

  defp apply_op(:hold, world, _rival, runs) do
    each(world, runs, fn run ->
      Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, %{
        turn_id: turn_id(run),
        claim_id: run.claim_id,
        body: "draft"
      })
    end)
  end

  defp apply_op(:ack_steer, world, _rival, runs) do
    each(world, runs, fn run ->
      for command <- rows("run_commands", run_id: run.run_id, kind: "steer", state: "pending") do
        Steering.ack_applied(run.run_id, command.id, run.credential, %{
          turn_id: turn_id(run),
          claim_id: run.claim_id
        })
      end
    end)
  end

  defp apply_op(:release, world, _rival, runs), do: each(world, runs, &World.release(world, &1))

  defp apply_op(:switch, world, _rival, runs) do
    each(world, runs, &World.initiate_switch(world, &1, %{to_agent_profile: @target}))
  end

  defp apply_op(:switch_stop, world, _rival, runs) do
    handoffs(world, runs, fn switch_id, run -> World.switch_stop(world, run, switch_id) end)
  end

  defp apply_op(:switch_complete, world, _rival, runs) do
    handoffs(world, runs, fn switch_id, run ->
      World.complete_switch(world, switch_id, World.switch_completion(run, switch_id))
    end)
  end

  defp apply_op(:pause, world, _rival, runs) do
    task = row!("tasks", id: world.task_id)

    Driver.pause_take_over(world.task_id, world.session, %{
      expected_driver_revision: task.driver_revision,
      expected_mode_generation: task.mode_generation
    })

    runs
  end

  defp admit(world, runs) do
    case World.admit(world) do
      {:ok, receipt} ->
        {:ok, credential} = SymmetryControl.Accounts.authenticate_run(receipt["run_id"], receipt["run_token"])

        run = %{
          room_id: world.room_id,
          run_id: receipt["run_id"],
          claim_id: receipt["claim_id"],
          credential: credential,
          receipt: receipt
        }

        [run | runs]

      {:error, _refused} ->
        runs
    end
  end

  # Every run of this room, ended ones included: a stale caller must also be harmless.
  defp each(world, runs, fun) do
    for run <- runs, run.room_id == world.room_id, do: fun.(run)
    runs
  end

  defp handoffs(world, runs, fun) do
    for handoff <- rows("agent_switch_handoffs", task_id: world.task_id),
        run <- runs,
        run.run_id == handoff.from_run_id,
        do: fun.(handoff.switch_id, run)

    runs
  end

  defp turn_id(run) do
    row = row!("runs", id: run.run_id)
    row.active_turn_id || row.last_turn_id || "never-started"
  end

  defp assert_invariants(world, rival) do
    %{rows: rows} =
      Repo.query!(
        """
        SELECT r.id, e.workroom_id = $1, r.observed_room_seq,
               r.access_mode = 'writer' AND NOT EXISTS (SELECT 1 FROM run_stops s WHERE s.run_id = r.id)
        FROM runs r JOIN execution_requests e ON e.id = r.execution_request_id
        WHERE e.workroom_id IN ($1, $2)
        """,
        [Ecto.UUID.dump!(world.room_id), Ecto.UUID.dump!(rival.room_id)]
      )

    writers = for [id, _, _, true] <- rows, do: Ecto.UUID.load!(id)
    owner = with %{owner_run_id: run_id} <- World.claim(world), do: run_id

    # A second writer exists only after the first has proven it stopped.
    assert length(writers) <= 1
    assert writers == List.wrap(owner)

    room = row!("workrooms", id: world.room_id)
    assert room.agent_hops_remaining in 0..@max_hops
    assert Enum.all?(for([_, true, observed, _] <- rows, do: observed), &(&1 <= room.room_seq))

    requests = rows("execution_requests", workroom_id: world.room_id)
    assert Enum.all?(requests, &(&1.reconcile_attempt <= 2))

    completed = count("agent_switch_handoffs", task_id: world.task_id, state: "completed")
    assert Enum.count(requests, &(&1.target_agent_profile == @target)) == completed
  end
end
