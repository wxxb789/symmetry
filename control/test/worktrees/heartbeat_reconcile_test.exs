defmodule SymmetryControl.Worktrees.HeartbeatReconcileTest do
  @moduledoc "Heartbeat divergence opens advisory reconcile requests; it never changes occupancy."
  use SymmetryControl.DataCase

  alias SymmetryControl.Contracts
  alias SymmetryControl.Worktrees

  defp heartbeat(instance, entries) do
    {:ok, ack} = Worktrees.heartbeat(%{"instance_id" => instance.id, "worktrees" => entries}, instance.credential)
    ack
  end

  defp entry(local_id, nil), do: %{"local_worktree_id" => local_id, "claim" => %{"state" => "unclaimed"}}

  defp entry(local_id, owner),
    do: %{"local_worktree_id" => local_id, "claim" => %{"state" => "writer", "owner_run_id" => owner}}

  defp divergence(ack) do
    for r <- Map.get(ack, :reconcile, []), do: {r.reason, r.authoritative_owner_run_id, r.reported_owner_run_id}
  end

  test "requests follow the divergence between daemon and Control and resolve on agreement" do
    world = World.new()
    run = World.run!(world)
    local = world.worktree.local_id
    claim = World.claim(world)
    owner = run.run_id
    stranger = Ecto.UUID.generate()
    report = fn reported -> divergence(heartbeat(world.instance, [entry(local, reported)])) end

    assert report.(nil) == [{"control_occupied_daemon_unclaimed", owner, nil}]
    assert report.(stranger) == [{"owner_mismatch", owner, stranger}]
    assert report.(owner) == []
    assert World.claim(world) == claim
    assert count("run_stops") == 0

    # A worktree the daemon no longer reports keeps its request while Control holds it.
    assert divergence(heartbeat(world.instance, [])) == [{"control_occupied_daemon_unclaimed", owner, nil}]

    {:ok, _} = World.release(world, run)
    released = World.claim(world)
    assert divergence(heartbeat(world.instance, [])) == []

    assert report.(owner) == [{"daemon_claimed_control_unoccupied", nil, owner}]
    assert report.(nil) == []
    assert World.claim(world) == released
  end

  test "the ack carries at most 64 reconcile entries and matches its schema" do
    instance = Fixtures.enroll()

    local_ids = for n <- 1..65, do: Fixtures.sha256("capped-#{instance.id}-#{n}")

    Repo.insert_all(
      "worktrees",
      Enum.map(local_ids, fn local_id ->
        %{
          instance_id: Ecto.UUID.dump!(instance.id),
          local_worktree_id: local_id,
          git_dir_fs_id: "git-" <> local_id,
          toplevel_fs_id: "top-" <> local_id,
          git_common_dir_fs_id: "",
          display_path: "/srv/" <> local_id,
          read_only: %{},
          reported_at: DateTime.utc_now(),
          inserted_at: DateTime.utc_now(),
          updated_at: DateTime.utc_now()
        }
      end)
    )

    ack = heartbeat(instance, Enum.map(local_ids, &entry(&1, Ecto.UUID.generate())))

    assert length(ack.reconcile) == 64

    wire = ack |> Jason.encode!() |> Jason.decode!() |> Map.put("schema_version", "symmetry.v2.worktree_heartbeat_ack")
    assert Contracts.validate("worktree-heartbeat-ack", wire) == :ok
  end
end
