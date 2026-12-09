defmodule SymmetryControl.ArchiveMcpTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts.RecallToken
  alias SymmetryControl.Repo

  setup do
    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = SymmetryControl.Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/mcp-#{System.unique_integer([:positive])}")
    {_recall, recall_token} = SymmetryControl.AuthFixtures.recall_token(user, instance)

    payload =
      body(instance, repository, [
        %{"native_session_id" => "mcp-session", "turns" => [turn(1, "mcp marker text")]}
      ])

    response = ingest!(token, payload)
    [session] = response["sessions"]
    [stored_turn] = session["turns"]

    %{
      user: user,
      instance: instance,
      instance_token: token,
      recall_token: recall_token,
      project: project,
      repository: repository,
      session: session,
      turn: stored_turn
    }
  end

  test "initialize and tools/list expose the bounded recall surface", ctx do
    conn = rpc(ctx, "tools/list", %{})
    assert conn.status == 200
    tools = json_body(conn)["result"]["tools"]
    names = Enum.map(tools, & &1["name"])

    for tool <- ~w(symmetry_recall symmetry_search_sessions symmetry_search_turns
                   symmetry_search_memories symmetry_get_turn symmetry_sketch
                   symmetry_scan symmetry_get_room_turns) do
      assert tool in names
    end
  end

  test "tools/call returns structured provenance under the byte ceiling", ctx do
    conn = rpc(ctx, "tools/call", %{"name" => "symmetry_search_turns", "arguments" => %{"query" => "marker"}})
    assert conn.status == 200
    result = json_body(conn)["result"]
    refute result["isError"]
    assert [hit] = result["structuredContent"]["turns"]
    assert hit["turn_id"] == ctx.turn["turn_id"]
    assert hit["session_id"] == ctx.session["session_id"]
    assert byte_size(Jason.encode!(result["structuredContent"])) <= 3_072
  end

  test "HTTP archive search uses the same bounded backend", ctx do
    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.recall_token)
      |> put_req_header("content-type", "application/json")
      |> post(
        "/api/v2/archive/search",
        Jason.encode!(%{
          "schema_version" => "symmetry.v2.archive_search_request",
          "query" => "marker",
          "scope" => "turns"
        })
      )

    assert conn.status == 200
    assert [hit] = json_body(conn)["turns"]
    assert hit["turn_id"] == ctx.turn["turn_id"]
  end

  test "get_turn accepts explicit coordinates", ctx do
    conn =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{
          "session_id" => ctx.session["session_id"],
          "incarnation_seq" => 1,
          "turn_seq" => 1
        }
      })

    result = json_body(conn)["result"]
    refute result["isError"]
    assert [turn] = result["structuredContent"]["turns"]
    assert turn["content_text"] == "mcp marker text"
    assert turn["portal_path"] =~ "#turn-1"
  end

  test "sketch and scan expose bounded non-quarantined turns", ctx do
    sketch =
      ctx
      |> rpc("tools/call", %{
        "name" => "symmetry_sketch",
        "arguments" => %{"session_id" => ctx.session["session_id"]}
      })
      |> json_body()

    sketch_result = sketch["result"]
    refute sketch_result["isError"]
    assert sketch_result["structuredContent"]["session_id"] == ctx.session["session_id"]
    assert [_outline] = sketch_result["structuredContent"]["outline"]

    scan =
      ctx
      |> rpc("tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{"session_id" => ctx.session["session_id"], "keyword_or_re2" => "marker"}
      })
      |> json_body()

    scan_result = scan["result"]
    refute scan_result["isError"]
    assert [hit] = scan_result["structuredContent"]["turns"]
    assert hit["turn_id"] == ctx.turn["turn_id"]
    assert byte_size(Jason.encode!(scan_result["structuredContent"])) <= 3_072
  end

  test "get_room_turns returns linked durable events and excludes quarantined turns", ctx do
    workroom_id = Ecto.UUID.generate()

    Repo.insert_all("workrooms", [
      %{id: Ecto.UUID.dump!(workroom_id), project_id: Ecto.UUID.dump!(ctx.project.id)}
    ])

    Repo.insert_all("room_events", [
      %{
        workroom_id: Ecto.UUID.dump!(workroom_id),
        seq: 1,
        kind: "chat_message",
        author_kind: "user",
        payload: %{"text" => "linked"},
        archive_turn_id: Ecto.UUID.dump!(ctx.turn["turn_id"]),
        archive_session_id: Ecto.UUID.dump!(ctx.session["session_id"]),
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      }
    ])

    conn =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_get_room_turns",
        "arguments" => %{"workroom_id" => workroom_id, "from_seq" => 1, "to_seq" => 5}
      })

    result = json_body(conn)["result"]
    refute result["isError"]
    assert [event] = result["structuredContent"]["events"]
    assert event["archive_turn_id"] == ctx.turn["turn_id"]
    assert byte_size(Jason.encode!(result["structuredContent"])) <= 12_288
  end

  test "a revoked recall token is rejected before any tool executes", ctx do
    Repo.update_all(from(r in RecallToken, where: r.user_id == ^ctx.user.id), set: [revoked_at: DateTime.utc_now()])

    conn = rpc(ctx, "tools/list", %{})
    assert conn.status == 401
    assert json_body(conn)["error"] == "credential_revoked"
  end

  test "an expired recall token is rejected", ctx do
    Repo.update_all(from(r in RecallToken, where: r.user_id == ^ctx.user.id),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    conn = rpc(ctx, "tools/list", %{})
    assert conn.status == 401
    assert json_body(conn)["error"] == "credential_expired"
  end

  test "quarantined turns never appear through MCP", ctx do
    alias SymmetryControl.Archive.Quarantine

    {:ok, _} =
      Quarantine.quarantine(
        SymmetryControl.ArchiveFixtures.instance_credential(ctx.instance_token),
        %{
          "schema_version" => "symmetry.v2.archive_quarantine_request",
          "turn_ids" => [ctx.turn["turn_id"]]
        }
      )

    conn = rpc(ctx, "tools/call", %{"name" => "symmetry_search_turns", "arguments" => %{"query" => "marker"}})
    assert json_body(conn)["result"]["structuredContent"]["turns"] == []

    conn = rpc(ctx, "tools/call", %{"name" => "symmetry_get_turn", "arguments" => %{"turn_id" => ctx.turn["turn_id"]}})
    result = json_body(conn)["result"]
    assert result["isError"]
    assert result["structuredContent"]["error"] == "turn_quarantined"
  end

  defp rpc(ctx, method, params) do
    body = %{"jsonrpc" => "2.0", "id" => 1, "method" => method, "params" => params}

    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.recall_token)
    |> put_req_header("content-type", "application/json")
    |> post("/mcp/symmetry", Jason.encode!(body))
  end
end
