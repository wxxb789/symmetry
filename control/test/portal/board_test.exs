defmodule SymmetryControlWeb.PortalBoardTest do
  use SymmetryControlWeb.ConnCase

  setup do
    credential = Fixtures.sign_in()
    %{credential: credential, project_id: Fixtures.project()}
  end

  defp create(ctx, attrs) do
    body = Map.merge(%{title: "Task", project_id: ctx.project_id}, attrs)
    json_post(as(ctx.credential.raw_token), "/portal/api/tasks", body)
  end

  defp board(ctx, query),
    do: ctx.credential.raw_token |> as() |> get("/portal/api/board?" <> URI.encode_query(query)) |> json_response(200)

  test "created task, board row and overview carry server state_version and allowed_actions", ctx do
    created = ctx |> create(%{}) |> json_response(201)
    %{"tasks" => [row]} = board(ctx, q: created["reference"])

    overview =
      ctx.credential.raw_token
      |> as()
      |> get("/portal/api/workrooms/#{created["workroom_id"]}/overview")
      |> json_response(200)

    for view <- [created, row, overview] do
      assert view["state_version"] == 1
      assert %{"can_takeover" => true, "can_update_state" => true, "disabled_reason" => _} = view["allowed_actions"]
    end
  end

  test "create accepts known harness profiles and rejects unknown ones by field", ctx do
    for profile <- ["omp", "copilot", "claude_code"] do
      assert json_response(create(ctx, %{default_agent_profile: profile}), 201)["default_agent_profile"] == profile
    end

    # "claude" was a legacy alias; only claude_code exists.
    for profile <- ["claude", "not_a_harness"] do
      body = json_response(create(ctx, %{default_agent_profile: profile}), 422)
      assert body["error"] == "invalid_agent_profile"
      assert body["context"]["field_errors"] == %{"default_agent_profile" => "invalid_agent_profile"}
    end

    filtered = get(as(ctx.credential.raw_token), "/portal/api/archive/sessions?harness=claude")
    assert json_response(filtered, 400)["error"] == "invalid_param"
  end

  test "the title bound counts code points, not bytes", ctx do
    title = String.duplicate("题", 240)
    assert json_response(create(ctx, %{title: title}), 201)["title"] == title
    assert json_response(create(ctx, %{title: title <> "题"}), 400)["error"] == "malformed_wire_json"
  end

  test "a non-string project_id is rejected rather than replaced by a default", ctx do
    assert json_response(create(ctx, %{project_id: %{nested: true}}), 400)["error"] == "malformed_wire_json"
    assert count("tasks", project_id: ctx.project_id) == 0
  end

  test "task state updates are compare-and-swap on lock_version", ctx do
    %{"id" => id} = ctx |> create(%{}) |> json_response(201)
    put_state = &json_put(as(ctx.credential.raw_token), "/portal/api/tasks/#{id}/state", &1)

    assert json_response(put_state.(%{state: "done"}), 422)["error"] == "invalid_version"

    updated = json_response(put_state.(%{state: "in_progress", expected_lock_version: 1}), 200)
    assert updated["lock_version"] == 2

    stale = put_state.(%{state: "done", expected_lock_version: 1})
    assert json_response(stale, 409)["error"] == "version_conflict"
  end

  test "board search matches reference or title, paginates, and rejects a malformed project", ctx do
    first = ctx |> create(%{title: "Alpha inode"}) |> json_response(201)
    ctx |> create(%{title: "Beta"}) |> json_response(201)
    mine = [project_id: ctx.project_id]

    for q <- [first["reference"], "alpha"] do
      assert [%{"id" => id}] = board(ctx, [q: q] ++ mine)["tasks"]
      assert id == first["id"]
    end

    assert %{"tasks" => [_], "has_more" => true, "next_cursor" => cursor} = board(ctx, [limit: 1] ++ mine)
    assert %{"tasks" => [_], "has_more" => false} = board(ctx, [limit: 1, cursor: cursor] ++ mine)

    bad = get(as(ctx.credential.raw_token), "/portal/api/board?project_id=not-a-uuid")
    assert json_response(bad, 400)["error"] == "invalid_param"
  end
end
