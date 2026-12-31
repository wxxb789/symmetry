defmodule SymmetryControl.PredicatesTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Predicates
  alias SymmetryControl.Workrooms.Driver

  defp revisions(world) do
    task = row!("tasks", id: world.task_id)
    %{expected_driver_revision: task.driver_revision, expected_mode_generation: task.mode_generation}
  end

  # The driver pausing an interactive Task is a no-op, so flip it to gdd first.
  defp pause!(world) do
    update!("tasks", [id: world.task_id], execution_mode: "gdd")
    {:ok, receipt} = Driver.pause_take_over(world.task_id, world.session, revisions(world))
    receipt
  end

  # The views and the Control-side readers must give one answer.
  defp assert_state(world, run, expected) do
    occupied? = expected == :occupied

    assert Predicates.occupied?(world.instance.id, world.worktree.id) == occupied?

    assert Predicates.occupied_owner(world.instance.id, world.worktree.id) ==
             {:ok, if(occupied?, do: run.run_id)}

    assert Predicates.pause_satisfied?(world.task_id) == not occupied?
    assert count("protocol_occupied_worktrees", task_id: world.task_id) == if(occupied?, do: 1, else: 0)
    assert count("protocol_pause_satisfied_tasks", task_id: world.task_id) == if(occupied?, do: 0, else: 1)
    assert count("protocol_resume_allowed_tasks", task_id: world.task_id) == if(occupied?, do: 0, else: 1)

    task = SymmetryControl.Tasks.lock!(world.task_id)
    assert Predicates.resume_check(task) == if(occupied?, do: :unproven_stop, else: :allowed)
  end

  test "only a stop proof releases a paused Task, in either order; terminal or expiry alone never" do
    stops = [
      wait_stopped: fn world, run ->
        {:ok, _} = World.settle(run)
        {:ok, _} = World.release(world, run)
      end,
      no_launch: fn world, run ->
        {:ok, _} = World.settle_prelaunch(run)
        {:ok, _} = World.no_launch_stop(world, run)
      end,
      administrative: fn world, _run -> {:ok, _} = World.forfeit(world, declared_lost: true) end
    ]

    for {_cause, stop} <- stops, order <- [:pause_first, :stop_first] do
      world = World.new()
      run = World.run!(world)
      assert Predicates.occupied?(world.instance.id, world.worktree.id)

      if order == :pause_first do
        assert pause!(world).pausing
        assert_state(world, run, :occupied)
        stop.(world, run)
      else
        stop.(world, run)
        refute pause!(world).pausing
      end

      assert_state(world, run, :released)
    end
  end

  test "a settled or expired writer still occupies, and a successor writer reopens a satisfied pause" do
    for leave <- [fn run -> {:ok, _} = World.settle(run) end, &World.expire!/1] do
      world = World.new()
      run = World.run!(world)
      assert count("protocol_live_runs", task_id: world.task_id) == 1
      assert pause!(world).pausing
      leave.(run)
      assert_state(world, run, :occupied)

      {:ok, _} = World.release(world, run)
      World.freeze!()
      assert_state(world, run, :released)

      successor = World.run!(world)
      assert_state(world, successor, :occupied)
    end
  end
end
