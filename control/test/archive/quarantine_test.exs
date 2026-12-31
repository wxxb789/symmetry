defmodule SymmetryControl.Archive.QuarantineTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.Retention
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do: {:ok, world: ArchiveWorld.new()}

  defp quarantined(ids), do: for(id <- ids, row!("collected_turns", id: id).is_quarantined, do: id)

  test "quarantine empties the payload and no surface serves it again", %{world: world} do
    turn =
      Archive.turn(1, "toucan secret", %{
        "tool_name" => "Bash",
        "files_touched" => ["toucan.env"],
        "structured_payload" => %{"k" => "toucan"}
      })

    %{id: id, turn_ids: [turn_id]} = ArchiveWorld.session!(world, [turn])
    assert {:ok, %{"quarantined_turns" => 1}} = ArchiveWorld.quarantine(world, [turn_id])

    assert %{content_text: "", files_touched: [], files_touched_text: "", tool_name: nil, structured_payload: nil} =
             row!("collected_turns", id: turn_id)

    assert %{rows: [[""]]} =
             Repo.query!("SELECT search_tsv::text FROM collected_turns WHERE id = $1", [Ecto.UUID.dump!(turn_id)])

    %{token: token, credential: credential} = Fixtures.recall(world.instance)

    for tool <- ~w(symmetry_search_turns symmetry_recall) do
      assert {:ok, %{"turns" => []}} = Recall.execute(credential, tool, %{"query" => "toucan"}), tool
    end

    assert {:ok, %{"outline" => []}} =
             Recall.execute(credential, "symmetry_sketch", %{"session_id" => id})

    assert {:error, %{code: "turn_quarantined"}} =
             Recall.execute(credential, "symmetry_get_turn", %{"turn_id" => turn_id})

    assert {:ok, %{"turns" => []}} =
             Recall.execute(credential, "symmetry_scan", %{"session_id" => id, "keyword_or_re2" => "toucan"})

    call = %{"name" => "symmetry_get_turn", "arguments" => %{"turn_id" => turn_id}}
    request = %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/call", "params" => call}

    assert %{"isError" => true, "structuredContent" => %{"error" => "turn_quarantined"}} =
             token |> as() |> json_post("/mcp/symmetry", request) |> json_response(200) |> Access.get("result")
  end

  test "targets are turn ids, exact coordinates or all incarnations of a turn", %{world: world} do
    native = %{"native_session_id" => "targets"}
    %{id: id, turn_ids: [a1, b1, c1]} = ArchiveWorld.session!(world, ["a", "b", "c"], native)
    %{turn_ids: [a2, b2, c2]} = ArchiveWorld.session!(world, ["a2", "b2", "c2"], native)

    select = fn selector ->
      request = %{"turns" => [Map.put(selector, "session_id", id)]}
      {:ok, %{"turn_ids" => ids}} = Quarantine.quarantine(ArchiveWorld.member(world), request)
      Enum.sort(ids)
    end

    assert select.(%{"incarnation_seq" => 2, "turn_seq" => 1}) == [a2]
    assert select.(%{"all_incarnations" => true, "turn_seq" => 2}) == Enum.sort([b1, b2])
    assert {:ok, %{"turn_ids" => [^c1]}} = ArchiveWorld.quarantine(world, [c1])
    assert quarantined([a1, b1, c1, a2, b2, c2]) == [b1, c1, a2, b2]
  end

  test "replaying a quarantined batch clears neither turn nor session flags", %{world: world} do
    %{id: id, turn_ids: [turn_id], body: body} = ArchiveWorld.session!(world, ["replayed secret"])
    {:ok, _} = ArchiveWorld.quarantine(world, [turn_id])

    Archive.ingest!(world.instance, body)
    Archive.ingest!(world.instance, %{body | "batch_id" => Ecto.UUID.generate()})

    assert %{is_quarantined: true, content_text: ""} = row!("collected_turns", id: turn_id)
    assert row!("collected_sessions", id: id).is_quarantined
  end

  test "linked room events become tombstones that outlive retention", %{world: world} do
    old = DateTime.utc_now() |> DateTime.shift(day: -400) |> DateTime.to_iso8601()

    %{id: id, turn_ids: [turn_id]} =
      ArchiveWorld.session!(world, [Archive.turn(1, "canary-9f", %{"occurred_at" => old})])

    room = Fixtures.room(world.project_id)

    event = fn seq, attrs ->
      base = %{workroom_id: room.id, seq: seq, kind: "chat_message", author_kind: "system"}
      insert!("room_events", Map.merge(base, attrs))
    end

    linked =
      event.(1, %{
        payload: %{"text" => "canary-9f"},
        archive_turn_id: turn_id,
        archive_session_id: id,
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      })

    event.(2, %{payload: %{"text" => "safe"}})
    before = row!("workrooms", id: room.id)

    {:ok, _} = ArchiveWorld.quarantine(world, [turn_id], %{"reason" => "leaked key"})

    assert %{kind: "quarantined_tombstone", payload: tombstone, is_quarantined: true} =
             row!("room_events", workroom_id: room.id, seq: 1)

    assert tombstone == %{}
    assert row!("room_events", workroom_id: room.id, seq: 2).payload == %{"text" => "safe"}
    after_quarantine = row!("workrooms", id: room.id)
    assert after_quarantine.redaction_version == before.redaction_version + 1
    assert after_quarantine.state_version == before.state_version + 1
    assert after_quarantine.room_seq == row!("room_events", workroom_id: room.id, kind: "redaction_applied").seq

    assert row!("room_events", workroom_id: room.id, kind: "redaction_applied").payload == %{
             "target_seq" => 1,
             "target_event_id" => linked,
             "redaction_version" => after_quarantine.redaction_version
           }

    # Retention drops the turn and with it the link; the payload must not come back.
    assert {:ok, %{"deleted_turns" => 1}} = Retention.run(ArchiveWorld.member(world))
    args = %{"workroom_id" => room.id, "from_seq" => 1, "to_seq" => 10}

    assert {:ok, %{"events" => events}} =
             Recall.execute(ArchiveWorld.recall_credential(world), "symmetry_get_room_turns", args)

    refute 1 in Enum.map(events, & &1["seq"])
    refute Jason.encode!(events) =~ "canary-9f"
  end
end
