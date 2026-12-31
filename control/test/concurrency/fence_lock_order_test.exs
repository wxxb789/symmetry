defmodule SymmetryControl.Concurrency.FenceLockOrderTest do
  @moduledoc "Row locks the Run Fence takes, observed from a second PostgreSQL connection."

  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Fixtures.Archive
  alias SymmetryControl.Runs

  defp locked?(sql, params) do
    {:error, result} =
      Repo.transaction(fn ->
        result = Repo.query(sql <> " FOR UPDATE NOWAIT", params)
        Repo.rollback(match?({:error, %{postgres: %{code: :lock_not_available}}}, result))
      end)

    result
  end

  test "a fenced transaction holds FOR SHARE on the instance, so revocation waits for it" do
    world = World.new()
    holder = hold!(fn -> Fence.verify_instance_active!(world.instance.credential) end)

    revoke = Task.async(fn -> Accounts.revoke_instance(world.instance.id, world.user.id) end)
    wait_blocked_on!(holder)
    release!(holder)

    Task.await(revoke)
    assert row!("instances", id: world.instance.id).revoked_at
  end

  # Ingest and quarantine lock sessions before the lease, so settlement and expiry must too.
  test "settlement and expiry lock collected sessions before the lease" do
    project_id = Fixtures.project()
    repository = row!("repositories", id: Fixtures.repository(project_id)).full_name
    world = World.new(project_id: project_id)
    run = World.run!(world)

    session =
      Archive.session(repository, %{"origin" => "symmetry_run", "run_id" => run.run_id})

    Archive.ingest!(world.instance, %{Archive.body(world.instance, repository, []) | "sessions" => [session]})
    lease_sql = "SELECT 1 FROM leases WHERE run_id = $1"
    run_id = Ecto.UUID.dump!(run.run_id)

    for settle <- [fn -> World.settle(run) end, fn -> expire(run) end] do
      holder = hold!(fn -> Repo.query!("SELECT id FROM collected_sessions FOR UPDATE") end)
      waiter = Task.async(settle)
      wait_blocked_on!(holder)

      refute locked?(lease_sql, [run_id])

      release!(holder)
      Task.await(waiter)
      update!("runs", [id: run.run_id], state: "claimed", terminal_transition_id: nil)
    end

    # A stopped outcome is not inherited by sessions, so their lock is not needed.
    holder = hold!(fn -> Repo.query!("SELECT id FROM collected_sessions FOR UPDATE") end)
    assert {:ok, {:accepted, _}} = World.settle(run, "stopped")
    release!(holder)
  end

  defp expire(run) do
    World.travel!(run, :past_grace)
    {:ok, :expired} = Runs.expire_run(run.run_id)
  end

  test "a forfeiture scope locks claims naming the Runs by owner, stop fence or switch, in id order" do
    worlds = for _ <- 1..3, do: World.new()
    [owner, fenced, switched] = Enum.map(worlds, &Map.put(&1, :run, World.run!(&1)))

    switch_id = World.initiate_switch!(switched, switched.run)

    claim = fn world -> [instance_id: world.instance.id, worktree_id: world.worktree.id] end
    update!("worktree_claims", claim.(fenced), owner_run_id: nil, fenced_until_stop_of_run_id: fenced.run.run_id)
    update!("worktree_claims", claim.(switched), owner_run_id: nil, fenced_until_stop_of_run_id: nil)
    assert row!("worktree_claims", claim.(switched)).active_switch_id == switch_id

    for world <- [owner, fenced, switched] do
      run_ids = [owner.run.run_id, fenced.run.run_id, switched.run.run_id]

      scope = %{
        run_ids: run_ids,
        task_ids: [world.task_id],
        room_ids: [world.room_id],
        worktree_ids: [world.worktree.id]
      }

      holder = hold!(fn -> Fence.lock_instance_scope!(Ecto.UUID.dump!(world.instance.id), scope) end)

      assert locked?("SELECT 1 FROM worktree_claims WHERE worktree_id = $1", [Ecto.UUID.dump!(world.worktree.id)])

      assert Enum.map(release!(holder).runs, & &1.id) == Enum.sort(run_ids)
    end
  end
end
