defmodule SymmetryControl.Archive.McpTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do
    world = ArchiveWorld.new()
    %{token: token, credential: credential} = Fixtures.recall(world.instance)
    {:ok, world: world, token: token, credential: credential}
  end

  defp rpc_conn(ctx, method, params, id) do
    ctx.token
    |> as()
    |> json_post("/mcp/symmetry", %{"jsonrpc" => "2.0", "id" => id, "method" => method, "params" => params})
  end

  defp rpc(ctx, method, params \\ %{}, id \\ 1), do: ctx |> rpc_conn(method, params, id) |> json_response(200)

  defp call(ctx, tool, arguments), do: rpc(ctx, "tools/call", %{"name" => tool, "arguments" => arguments})["result"]

  defp structured(ctx, tool, arguments) do
    assert %{"isError" => false, "structuredContent" => content} = call(ctx, tool, arguments)
    content
  end

  defp room_event!(room_id, seq, attrs) do
    insert!(
      "room_events",
      Map.merge(%{workroom_id: room_id, seq: seq, kind: "chat_message", author_kind: "system"}, attrs)
    )
  end

  defp linked(session, index) do
    %{
      archive_turn_id: Enum.at(session.turn_ids, index),
      archive_session_id: session.id,
      archive_incarnation_seq: 1,
      archive_turn_seq: index + 1
    }
  end

  test "the eight recall tools are listed and answer with provenance", ctx do
    assert rpc(ctx, "tools/list")["result"]["tools"] |> Enum.map(& &1["name"]) |> Enum.sort() ==
             Enum.sort(~w(symmetry_recall symmetry_search_sessions symmetry_search_turns
                          symmetry_search_memories symmetry_get_turn symmetry_sketch
                          symmetry_scan symmetry_get_room_turns))

    %{id: id, turn_ids: [turn_id]} = ArchiveWorld.session!(ctx.world, ["avocet marker"])

    assert [%{"turn_id" => ^turn_id, "session_id" => ^id}] =
             structured(ctx, "symmetry_search_turns", %{"query" => "avocet"})["turns"]

    assert %{"session_id" => ^id, "outline" => [%{"turn_id" => ^turn_id}]} =
             structured(ctx, "symmetry_sketch", %{"session_id" => id})

    assert [%{"turn_id" => ^turn_id}] =
             structured(ctx, "symmetry_scan", %{"session_id" => id, "keyword_or_re2" => "avocet"})["turns"]

    coordinates = %{"session_id" => id, "incarnation_seq" => 1, "turn_seq" => 1}

    assert [%{"turn_id" => ^turn_id, "content_text" => "avocet marker"}] =
             structured(ctx, "symmetry_get_turn", coordinates)["turns"]
  end

  test "room turns return linked events of an in-scope room only", ctx do
    session = ArchiveWorld.session!(ctx.world, ["kept", "quarantined"])
    room = Fixtures.room(ctx.world.project_id)
    room_event!(room.id, 1, linked(session, 0))
    room_event!(room.id, 2, linked(session, 1))
    room_event!(room.id, 3, %{is_quarantined: true})
    update!("collected_turns", [id: Enum.at(session.turn_ids, 1)], is_quarantined: true)

    args = %{"workroom_id" => room.id, "from_seq" => 1, "to_seq" => 9}
    assert [%{"seq" => 1, "archive_turn_id" => turn_id}] = structured(ctx, "symmetry_get_room_turns", args)["events"]
    assert turn_id == hd(session.turn_ids)

    other = Map.put(args, "project_id", Fixtures.project())
    assert call(ctx, "symmetry_get_room_turns", other)["structuredContent"] == %{"error" => "workroom_not_found"}
  end

  test "a truncated get_turn keeps its size and portal provenance within max_bytes", ctx do
    content = String.duplicate("long \"quoted\" content\n", 800)
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(ctx.world, [Archive.turn(1, content)])
    params = %{"name" => "symmetry_get_turn", "arguments" => %{"turn_id" => turn_id, "max_bytes" => 1_200}}
    id = String.duplicate("i", 120)

    conn = rpc_conn(ctx, "tools/call", params, id)
    assert byte_size(conn.resp_body) <= 1_200

    assert [turn] = json_response(conn, 200)["result"]["structuredContent"]["turns"]
    assert %{"truncated" => true, "total_bytes" => total, "portal_path" => path} = turn
    assert total == byte_size(content)
    assert path =~ "#turn-1"
    assert String.length(turn["content_text"]) < String.length(content)

    tight = put_in(params["arguments"]["max_bytes"], 512)
    assert %{"error" => %{"code" => -32_602}} = rpc(ctx, "tools/call", tight, id)
  end

  test "protocol errors use JSON-RPC codes", ctx do
    %{id: id} = ArchiveWorld.session!(ctx.world, ["x"])
    bad_pattern = %{"name" => "symmetry_scan", "arguments" => %{"session_id" => id, "keyword_or_re2" => "(a)"}}
    bad_schema = %{"name" => "symmetry_sketch", "arguments" => %{"session_id" => "nope"}}

    for params <- [bad_pattern, bad_schema] do
      assert %{"error" => %{"code" => -32_602}} = rpc(ctx, "tools/call", params)
    end

    # The cap counts the encoded id, so escapes count in full.
    assert %{"id" => nil, "error" => %{"code" => -32_600}} =
             rpc(ctx, "ping", %{}, String.duplicate("\u0001", 25))

    assert %{"result" => %{}} = rpc(ctx, "ping", %{}, String.duplicate("i", 126))
  end

  test "HTTP archive search returns the hits MCP returns", ctx do
    ArchiveWorld.session!(ctx.world, ["curlew one", "curlew two"])

    body = %{"schema_version" => "symmetry.v2.archive_search_request", "query" => "curlew"}
    http = ctx.token |> as() |> json_post("/api/v2/archive/search", body) |> json_response(200)

    assert length(http["turns"]) == 2
    assert http["turns"] == structured(ctx, "symmetry_search_turns", %{"query" => "curlew"})["turns"]
    assert byte_size(Jason.encode!(http)) <= Recall.wire_limit("symmetry_search_turns")
  end
end
