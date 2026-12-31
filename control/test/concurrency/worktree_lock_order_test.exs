defmodule SymmetryControl.Concurrency.WorktreeLockOrderTest do
  @moduledoc "Registration, heartbeat and Bind lock worktree rows in one order."

  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Worktrees

  defp heartbeat(instance, local_ids),
    do: Worktrees.heartbeat(Fixtures.worktree_heartbeat(instance, local_ids), instance.credential)

  defp hold_worktree!(worktree_id) do
    hold!(fn -> Repo.query!("SELECT 1 FROM worktrees WHERE id = $1 FOR UPDATE", [Ecto.UUID.dump!(worktree_id)]) end)
  end

  test "concurrent first registrations of one worktree yield created and updated" do
    instance = Fixtures.enroll()
    body = Fixtures.worktree_registration(instance)
    register = fn -> Worktrees.register(body, instance.credential) end

    assert [{:ok, {a, first}}, {:ok, {b, second}}] = concurrently([register, register])
    assert Enum.sort([a, b]) == [:created, :updated]
    assert first.worktree_id == second.worktree_id
  end

  test "heartbeat and register lock several rows in id order whatever the input order" do
    instance = Fixtures.enroll()
    [low, high] = Enum.sort_by([Fixtures.worktree(instance), Fixtures.worktree(instance)], & &1.id)
    # Local ids sort opposite to row ids.
    update!("worktrees", [id: low.id], local_worktree_id: "z-#{low.id}")
    update!("worktrees", [id: high.id], local_worktree_id: "a-#{high.id}")
    [low_row, high_row] = Enum.map([low, high], &row!("worktrees", id: &1.id))

    # Identity of one row mixed with the identity of the other: a conflict, after locking both.
    crossed =
      instance
      |> Fixtures.worktree_registration(high_row.local_worktree_id)
      |> Map.merge(%{"git_dir_fs_id" => low_row.git_dir_fs_id, "toplevel_fs_id" => high_row.toplevel_fs_id})

    holder = hold_worktree!(low.id)

    beat =
      Task.async(fn -> heartbeat(instance, [high_row.local_worktree_id, low_row.local_worktree_id]) end)

    register = Task.async(fn -> Worktrees.register(crossed, instance.credential) end)
    wait_lock_waiters!(2)
    release!(holder)

    assert {:ok, %{registered_worktrees: 2}} = Task.await(beat)
    assert {:error, :worktree_identity_conflict} = Task.await(register)
  end

  test "Bind and heartbeat take the worktree before the instance and both commit" do
    world = World.new(bind: false)
    holder = hold_worktree!(world.worktree.id)

    beat = Task.async(fn -> heartbeat(world.instance, [world.worktree.local_id]) end)
    wait_blocked_on!(holder)
    bind = Task.async(fn -> World.bind!(world) end)
    wait_lock_waiters!(2)
    release!(holder)

    assert {:ok, _} = Task.await(beat)
    Task.await(bind)
    assert row!("tasks", id: world.task_id).worktree_id == world.worktree.id
  end
end
