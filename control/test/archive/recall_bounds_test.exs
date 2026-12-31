defmodule SymmetryControl.Archive.RecallBoundsTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    world = ArchiveWorld.new()
    {:ok, world: world, credential: ArchiveWorld.recall_credential(world)}
  end

  @ceilings %{"symmetry_recall" => 3_072, "symmetry_get_room_turns" => 12_288}

  # Follows `next_cursor` to the end and returns every page's rows under `keys`.
  defp pages(credential, tool, args, keys, cursor \\ nil, seen \\ 1) do
    args = if cursor, do: Map.put(args, "cursor", cursor), else: args
    {:ok, page} = Recall.execute(credential, tool, args)
    assert byte_size(Jason.encode!(page)) <= Map.fetch!(@ceilings, tool)
    assert seen < 40, "cursor does not advance"

    case page do
      %{"truncated" => false, "next_cursor" => nil} ->
        [Enum.flat_map(keys, &page[&1])]

      %{"truncated" => true, "next_cursor" => next} when next != cursor ->
        [Enum.flat_map(keys, &page[&1]) | pages(credential, tool, args, keys, next, seen + 1)]
    end
  end

  test "pages stay under each tool's byte ceiling and visit every row once", ctx do
    filler = String.duplicate("padding words ", 40)
    %{turn_ids: turn_ids} = ArchiveWorld.session!(ctx.world, for(n <- 1..12, do: "plover #{n} #{filler}"))
    notes = for _ <- 1..3, do: ArchiveWorld.note!(ctx.world, body: "plover " <> filler).revision_id
    room = Fixtures.room(ctx.world.project_id)

    for seq <- 1..6 do
      insert!("room_events", %{
        workroom_id: room.id,
        seq: seq,
        kind: "chat_message",
        author_kind: "system",
        payload: %{"text" => String.duplicate("x", 3_000)}
      })
    end

    recalled = pages(ctx.credential, "symmetry_recall", %{"query" => "plover"}, ["memories", "turns"])
    ids = Enum.map(List.flatten(recalled), &(&1["turn_id"] || &1["revision_id"]))
    assert length(recalled) > 1
    assert Enum.sort(ids) == Enum.sort(turn_ids ++ notes)

    args = %{"workroom_id" => room.id, "from_seq" => 1, "to_seq" => 10}
    events = pages(ctx.credential, "symmetry_get_room_turns", args, ["events"])
    assert length(events) > 1
    assert Enum.map(List.flatten(events), & &1["seq"]) == Enum.to_list(1..6)
  end

  test "an oversized first hit is shrunk so the cursor still advances", ctx do
    quotes = fn n -> String.duplicate(~s("), n) end

    for _ <- 1..2 do
      ArchiveWorld.note!(ctx.world,
        title: quotes.(100) <> " needle",
        summary: quotes.(180) <> " needle",
        body: quotes.(400) <> " needle"
      )
    end

    # A tight envelope leaves less room than one unshrunk memory needs.
    args = %{"query" => "needle"}
    opts = [envelope_reserve: 2_400]

    assert {:ok, %{"memories" => [first], "next_cursor" => "1"}} =
             Recall.execute(ctx.credential, "symmetry_search_memories", args, opts)

    assert byte_size(Jason.encode!(first)) <= 576
    assert first["revision_id"]

    assert {:ok, %{"memories" => [second]}} =
             Recall.execute(ctx.credential, "symmetry_search_memories", Map.put(args, "cursor", "1"), opts)

    refute second["revision_id"] == first["revision_id"]
  end

  test "a sketch keeps an outline within its limit despite huge session metadata", ctx do
    huge = String.duplicate(~s("), 250)
    files = for n <- 1..30, do: "lib/#{String.duplicate("d", 80)}/#{n}.ex"

    %{id: id} =
      ArchiveWorld.session!(
        ctx.world,
        [Archive.turn(1, huge, %{"files_touched" => files})],
        %{"native_session_id" => huge, "git_branch" => huge}
      )

    assert {:ok, sketch} = Recall.execute(ctx.credential, "symmetry_sketch", %{"session_id" => id})
    assert [%{"turn_seq" => 1}] = sketch["outline"]
    assert byte_size(Jason.encode!(sketch)) <= Recall.wire_limit("symmetry_sketch")
  end
end
