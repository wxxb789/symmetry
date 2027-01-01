defmodule SymmetryControl.Archive.RetentionTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Retention
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    ArchiveWorld.dream_env()
    {:ok, world: ArchiveWorld.new()}
  end

  defp aged(seq, content, days) do
    at = DateTime.utc_now() |> DateTime.shift(day: -days) |> DateTime.to_iso8601()
    Archive.turn(seq, content, %{"occurred_at" => at, "files_touched" => ["f#{seq}"]})
  end

  test "lineage turns are blanked in place, unreferenced ones deleted, recent ones kept",
       %{world: world} do
    %{turn_ids: [referenced, unreferenced, recent]} =
      ArchiveWorld.session!(world, [aged(1, "kept id", 31), aged(2, "gone", 31), aged(3, "new", 29)])

    ArchiveWorld.note!(world, inputs: [referenced])

    assert {:ok, %{"expired_turns" => 1, "deleted_turns" => 1}} =
             Retention.run(ArchiveWorld.member(world), %{"days" => 30})

    assert %{content_text: "", files_touched: [], payload_expired_at: %DateTime{}} =
             row!("collected_turns", id: referenced)

    assert row("collected_turns", id: unreferenced) == nil
    assert %{content_text: "new", payload_expired_at: nil} = row!("collected_turns", id: recent)
    assert count("memory_revision_inputs", turn_id: referenced) == 1
  end

  test "expired lineage stays in later Dream runs without blocking them", %{world: world} do
    %{turn_ids: [old]} =
      ArchiveWorld.session!(world, [aged(1, "old evidence", 400)], %{"outcome" => "succeeded"})

    {:ok, first} = Dreaming.claim(world.project_id, owner: "w")
    {:ok, _} = ArchiveWorld.commit(first, ArchiveWorld.proposal(first, "first", "old evidence"))
    {:ok, %{"expired_turns" => 1}} = Retention.run(ArchiveWorld.member(world))

    ArchiveWorld.session!(world, ["new evidence"])
    {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
    assert old in claim.prompt["transitive_turn_ids"]
    assert {:ok, _} = Dreaming.prepare_dispatch(claim)

    assert {:ok, _} =
             ArchiveWorld.commit(claim, ArchiveWorld.proposal(claim, "second", "new evidence"))
  end

  test "the default cutoff follows the control clock", %{world: world} do
    ArchiveWorld.session!(world, [aged(1, "not yet old", 29)])
    member = ArchiveWorld.member(world)
    assert {:ok, %{"deleted_turns" => 0}} = Retention.run(member, %{"days" => 30})

    World.advance!(2 * 86_400)
    assert {:ok, %{"deleted_turns" => 1}} = Retention.run(member, %{"days" => 30})
  end
end
