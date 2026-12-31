defmodule SymmetryControl.Archive.SeedLineageTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do: {:ok, world: ArchiveWorld.new()}

  defp seeded(world, turns, attrs) do
    ArchiveWorld.session!(
      world,
      turns,
      Map.merge(%{"harness_kind" => "codex", "seeded_from_harness_kind" => "claude_code"}, attrs)
    )
  end

  test "a seed source resolves across harnesses and its incarnation is translated",
       %{world: world} do
    source = %{"native_session_id" => "source"}
    %{id: source_id} = ArchiveWorld.session!(world, ["v1"], source)
    # A rewrite moves source incarnation 1 to Control incarnation 2.
    ArchiveWorld.session!(world, ["v2"], source)

    from = fn incarnation ->
      %{
        "seeded_from_session_id" => "source",
        "seeded_from_incarnation_seq" => incarnation,
        "seeded_up_to_turn_seq" => 1
      }
    end

    mapped = seeded(world, ["a"], from.(1))
    unmapped = seeded(world, ["b"], from.(7))

    assert %{seeded_from_session_id: ^source_id, seeded_from_incarnation_seq: 2, seeded_up_to_turn_seq: 1} =
             row!("collected_sessions", id: mapped.id)

    assert %{seeded_from_session_id: ^source_id, seeded_from_incarnation_seq: nil} =
             row!("collected_sessions", id: unmapped.id)
  end

  test "seed marking is derived from the seed boundary unless the client states it",
       %{world: world} do
    ArchiveWorld.session!(world, ["origin"], %{"native_session_id" => "source"})

    turns = [
      Archive.turn(1, "derived seed"),
      Archive.turn(2, "stated real", %{"is_imported_seed" => false}),
      Archive.turn(3, "derived real"),
      Archive.turn(4, "stated seed", %{"is_imported_seed" => true})
    ]

    %{turn_ids: ids} =
      seeded(world, turns, %{"seeded_from_session_id" => "source", "seeded_up_to_turn_seq" => 2})

    assert Enum.map(ids, &row!("collected_turns", id: &1).is_imported_seed) ==
             [true, false, false, true]
  end

  test "imported seed turns count towards nothing and are not searchable", %{world: world} do
    spend = %{"input_tokens" => 5, "output_tokens" => 3, "cost_microusd" => 11}

    %{id: id} =
      ArchiveWorld.session!(world, [
        Archive.turn(1, "zebra seeded", Map.put(spend, "is_imported_seed", true)),
        Archive.turn(2, "zebra real", spend)
      ])

    assert %{turn_count: 1, total_input_tokens: 5, total_output_tokens: 3, cost_microusd: 11} =
             row!("collected_sessions", id: id)

    credential = ArchiveWorld.recall_credential(world)
    search = fn tool -> Recall.execute(credential, tool, %{"query" => "zebra"}) end

    assert {:ok, %{"turns" => [%{"turn_seq" => 2}]}} = search.("symmetry_search_turns")
    assert {:ok, %{"turns" => [%{"turn_seq" => 2}]}} = search.("symmetry_recall")
    assert {:ok, %{"sessions" => [%{"matching_turns" => 1}]}} = search.("symmetry_search_sessions")

    assert {:ok, %{"turns" => [%{"turn_seq" => 2}]}} =
             Recall.execute(credential, "symmetry_scan", %{"session_id" => id, "keyword_or_re2" => "zebra"})
  end
end
