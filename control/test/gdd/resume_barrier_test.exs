defmodule SymmetryControl.Gdd.ResumeBarrierTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Predicates

  setup do: %{world: GddFixtures.world()}

  defp review!(world, state) do
    insert!("pr_review_requests", %{
      repository_id: Fixtures.repository(world.project_id),
      task_id: world.task_id,
      provider: "github",
      pr_number: 1,
      base_oid: Fixtures.oid(),
      head_oid: Fixtures.oid(),
      semantic_key: Fixtures.unique("semantic"),
      action_key: Fixtures.unique("review"),
      state: state
    })
  end

  test "settlement alone never proves a stop; a verified release does", %{world: world} do
    writer = run!(world, "implement")
    assert pause!(world).pausing

    assert {:error, :unproven_stop} = resume(world)
    {:ok, {:accepted, _}} = World.settle(writer, "stopped")
    assert {:error, :unproven_stop} = resume(world)

    # A stop-fenced claim with no owner is still the same barrier.
    update!("worktree_claims", [worktree_id: world.worktree.id],
      owner_run_id: nil,
      fenced_until_stop_of_run_id: writer.run_id
    )

    refute Predicates.pause_satisfied?(world.task_id)
    assert {:error, :unproven_stop} = resume(world)

    {:ok, _} = World.release(world, writer)
    assert %{owner_run_id: nil, fenced_until_stop_of_run_id: nil} = World.claim(world)
    assert Predicates.pause_satisfied?(world.task_id)
    assert {:ok, _} = resume(world)
  end

  test "a release before the pause satisfies it, but resume waits for the run to end", %{world: world} do
    writer = run!(world, "implement")
    {:ok, _} = World.release(world, writer)

    refute pause!(world).pausing
    assert {:error, :unproven_stop} = resume(world)

    {:ok, {:accepted, _}} = World.settle(writer, "stopped")
    assert {:ok, _} = resume(world)
  end

  test "resume waits until every admitted or fenced effect is reconciled", %{world: world} do
    {intent, _} = admitted!(world, "review")
    review = review!(world, "superseded")
    pause!(world)

    for {table, id, states} <- [
          {"gdd_stage_intents", intent.id, ~w(dispatch_admitted running potentially_issued unknown_needs_readback)},
          {"pr_review_requests", review, ~w(dispatch_admitted potentially_issued unknown_needs_readback)}
        ],
        state <- states do
      original = row!(table, id: id).state
      update!(table, [id: id], state: state)

      assert {:error, :unresolved_intents} = resume(world), "#{table} #{state}"
      assert count("protocol_resume_allowed_tasks", task_id: world.task_id) == 0, "#{table} #{state}"
      update!(table, [id: id], state: original)
    end

    {:ok, _, :accepted} = reconcile(world, intent, "succeeded")
    assert {:ok, _} = resume(world)
  end

  test "an unproven stop outranks a missing binding, which outranks unresolved effects", %{world: world} do
    {_intent, _} = admitted!(world, "review")
    writer = run!(world, "implement")
    pause!(world)
    update!("tasks", [id: world.task_id], worktree_id: nil, host_instance_id: nil)

    assert {:error, :unproven_stop} = resume(world)
    finish_writer!(world, writer)
    assert {:error, :binding_required} = resume(world)
  end

  test "an accepted switch stop ends the source run and strands no pause", %{world: world} do
    writer = run!(world, "implement")

    switch_id = World.initiate_switch!(world, writer)
    {:ok, {:accepted, _}} = World.switch_stop(world, writer, switch_id)
    assert row!("runs", id: writer.run_id).state == "stopped"

    refute pause!(world).pausing

    {:ok, _} = World.complete_switch(world, switch_id, World.switch_completion(writer, switch_id))
    assert {:ok, _} = resume(world)
  end
end
