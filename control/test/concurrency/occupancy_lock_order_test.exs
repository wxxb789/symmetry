defmodule SymmetryControl.Concurrency.OccupancyLockOrderTest do
  @moduledoc "Writer Lock release racing the paths that also lock the worktree: no deadlock."

  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Predicates
  alias SymmetryControl.Worktrees

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  # Admission either owns the freed claim or saw it still held.
  defp assert_admit_outcome(world, result) do
    case result do
      {:ok, %{"run_id" => run_id}} -> assert World.claim(world).owner_run_id == run_id
      {:error, :worktree_claimed} -> assert is_nil(World.claim(world).owner_run_id)
    end
  end

  test "release replay racing writer admission of another Task on the worktree", %{world: world, run: run} do
    other = World.new(user: world.user, instance: world.instance, bind: false)
    update!("tasks", [id: other.task_id], host_instance_id: world.instance.id, worktree_id: world.worktree.id)
    other = %{other | worktree: world.worktree}
    request = World.request!(other)
    {:ok, %{lock_version: released_at}} = World.release(world, run)

    [replay, admit] =
      concurrently([fn -> World.release(world, run) end, fn -> World.admit(other, %{request_id: request}) end])

    # The replay returns the original ACK.
    assert {:ok, %{lock_version: ^released_at}} = replay
    assert {:ok, %{"run_id" => run_id}} = admit
    assert World.claim(world).owner_run_id == run_id
  end

  test "heartbeat, register, release and admission on one worktree all complete", %{world: world, run: run} do
    credential = world.instance.credential
    registration = Fixtures.worktree_registration(world.instance, world.worktree.local_id)

    heartbeat = Fixtures.worktree_heartbeat(world.instance, [world.worktree.local_id])

    request = World.request!(world, agent: "claude_code")

    [beat, register, release, admit] =
      concurrently([
        fn -> Worktrees.heartbeat(heartbeat, credential) end,
        fn -> Worktrees.register(registration, credential) end,
        fn -> World.release(world, run) end,
        fn -> World.admit(world, %{request_id: request}) end
      ])

    assert {:ok, _} = beat
    assert {:ok, {:updated, _}} = register
    assert {:ok, _} = release
    assert_admit_outcome(world, admit)
  end

  test "a switch Stop racing terminal settlement is accepted and exactly one terminal wins", %{
    world: world,
    run: run
  } do
    switch_id = World.initiate_switch!(world, run)

    [stopped, terminal] =
      concurrently([
        fn -> World.switch_stop(world, run, switch_id) end,
        fn -> World.settle(run, "stopped", "daemon-end") end
      ])

    assert {:ok, {:accepted, _}} = stopped
    transition = row!("runs", id: run.run_id).terminal_transition_id

    case terminal do
      {:ok, {:accepted, _}} -> assert transition == "daemon-end"
      {:error, :terminal_already_settled} -> assert transition == "switch-stop-" <> switch_id
    end

    assert Predicates.pause_satisfied?(world.task_id)
  end
end
