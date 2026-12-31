defmodule SymmetryControl.Gdd.TakeoverTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  test "Pause & Take Over fences every older intent, once" do
    world = GddFixtures.world()
    generation = task(world).mode_generation
    subject = Fixtures.oid()
    # A live writer keeps the takeover pausing.
    {running, _} = admitted!(world, "simplify", subject: subject)
    {admitted, _} = admitted!(world, "gates", subject: subject)
    pending = create!(world, "publish", subject)
    update!("gdd_stage_intents", [id: running.id], state: "running")
    command = %{client_command_id: Fixtures.unique("takeover")}

    assert {:ok, receipt} = pause(world, command)
    assert {receipt.mode_generation, receipt.pausing} == {generation + 1, true}

    expected = %{
      pending.id => "superseded",
      admitted.id => "potentially_issued",
      running.id => "unknown_needs_readback"
    }

    assert Map.new(Gdd.intents(world.task_id), &{&1.id, &1.state}) == expected
    assert Map.new(receipt.fenced_effects, &{&1["id"], &1["state"]}) == expected

    # The command replays with its original generation fences.
    original = %{expected_driver_revision: receipt.driver_revision - 1, expected_mode_generation: generation}
    assert {:ok, replayed} = pause(world, Map.merge(command, original))

    assert replayed.replayed
    assert {replayed.fenced_effects, replayed.pausing} == {receipt.fenced_effects, receipt.pausing}
    assert task(world).mode_generation == generation + 1

    run = run!(world, "publish", subject: subject)
    assert {:error, :not_pending} = admit(world, pending, run)
    assert {:ok, %{state: "succeeded"}, :accepted} = reconcile(world, admitted, "succeeded")
  end
end
