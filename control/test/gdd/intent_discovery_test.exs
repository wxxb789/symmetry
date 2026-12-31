defmodule SymmetryControl.Gdd.IntentDiscoveryTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  defp publish_world(opts \\ []) do
    world = GddFixtures.world(opts)
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    world
  end

  defp listed(world, mode, limit \\ 20) do
    world.instance.id |> Gdd.list_intents_for_instance(mode: mode, limit: limit) |> Enum.map(& &1.id)
  end

  test "an admitted intent is hidden from readback until its sender's lease has expired" do
    world = publish_world()
    {hidden, run} = admitted!(world, "publish")
    expires_at = World.lease_expires_at(run)

    # Older than the hidden one by `updated_at`, so age alone would list it first.
    update!("gdd_stage_intents", [id: hidden.id], updated_at: DateTime.shift(expires_at, day: -1))

    other = publish_world(user: world.user, instance: world.instance)
    {parked, _} = admitted!(other, "publish")
    update!("gdd_stage_intents", [id: parked.id], state: "potentially_issued")

    World.travel!(run, :expiry)

    for mode <- [:all, :reconcilable_publish] do
      assert listed(world, mode, 1) == [parked.id], "#{mode} applies eligibility before the limit"
    end

    World.travel!(run, :expired)

    for mode <- [:all, :reconcilable_publish] do
      assert listed(world, mode) == [hidden.id, parked.id], inspect(mode)
    end
  end

  test "pending and non-publish intents are work for :all only" do
    world = GddFixtures.world()
    pending = create!(world, "review")

    assert listed(world, :all) == [pending.id]
    assert listed(world, :reconcilable_publish) == []

    update!("tasks", [id: world.task_id], mode_generation: pending.mode_generation + 1)
    assert listed(world, :all) == []
  end
end
