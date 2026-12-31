defmodule SymmetryControl.Workrooms.DiffProjectionTest do
  @moduledoc "The daemon-reported worktree diff: who may write it and which room shows it."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Worktrees

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp report(world, run, overrides \\ %{}) do
    SnapshotRelay.report_diff_projection(
      world.task_id,
      world.instance.credential,
      Map.merge(
        %{
          run_id: run.run_id,
          claim_id: run.claim_id,
          local_worktree_id: world.worktree.local_id,
          head: Fixtures.oid(),
          branch: "feature",
          dirty: true,
          changed_paths: 2
        },
        overrides
      )
    )
  end

  defp room_diff(world) do
    {:ok, projection} = Query.room_state_projection(world.room_id)
    projection["diff"]
  end

  test "needs a run id, a local worktree id and a claim naming the run", %{world: world, run: run} do
    reviewer = World.run!(world, access: :readonly, agent: "reviewer")

    for {label, overrides, expected} <- [
          {"no run id", %{run_id: nil}, :invalid_diff_projection},
          {"no local worktree id", %{local_worktree_id: nil}, :invalid_diff_projection},
          {"unregistered worktree", %{local_worktree_id: Fixtures.sha256("elsewhere")}, :ownership_lost},
          {"unknown run", %{run_id: Ecto.UUID.generate()}, :ownership_lost},
          {"readonly run", %{run_id: reviewer.run_id, claim_id: reviewer.claim_id}, :ownership_lost},
          {"stale claim id", %{claim_id: Ecto.UUID.generate()}, :ownership_lost}
        ] do
      assert {label, report(world, run, overrides)} == {label, {:error, expected}}
    end

    assert row!("worktrees", id: world.worktree.id).diff_projection == nil

    assert {:ok, _} = report(world, run)
    assert %{"branch" => "feature", "dirty" => true, "changed_paths" => 2} = room_diff(world)

    {:ok, _} = World.release(world, run)
    assert report(world, run) == {:error, :ownership_lost}
  end

  test "is written only by the report and follows the task's bound worktree", %{world: world, run: run} do
    {:ok, _} = report(world, run)
    stored = room_diff(world)
    version = row!("workrooms", id: world.room_id).state_version

    registration = Fixtures.worktree_registration(world.instance, world.worktree.local_id)
    {:ok, {:updated, _}} = Worktrees.register(registration, world.instance.credential)

    {:ok, _} =
      Worktrees.heartbeat(
        %{"instance_id" => world.instance.id, "worktrees" => [%{"local_worktree_id" => world.worktree.local_id}]},
        world.instance.credential
      )

    assert room_diff(world) == stored
    assert row!("workrooms", id: world.room_id).state_version == version

    other = Fixtures.worktree(world.instance)
    update!("tasks", [id: world.task_id], worktree_id: other.id)
    assert room_diff(world) == nil
  end
end
