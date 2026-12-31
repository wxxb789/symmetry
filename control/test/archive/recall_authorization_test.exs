defmodule SymmetryControl.Archive.RecallAuthorizationTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.ArchiveWorld

  defp list_tools(token, query \\ "") do
    token
    |> as()
    |> json_post("/mcp/symmetry" <> query, %{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list"})
  end

  test "revoked and expired recall tokens are refused" do
    world = ArchiveWorld.new()
    past = DateTime.shift(DateTime.utc_now(), minute: -1)

    for {column, code} <- [revoked_at: "credential_revoked", expires_at: "credential_expired"] do
      %{token: token, record: record} = Fixtures.recall(world.instance)
      update!("recall_tokens", [id: record.id], [{column, past}])
      assert %{"error" => ^code} = json_response(list_tools(token), 401)
    end
  end

  test "a run token recalls only for a member's Run, named explicitly, while its lease is live" do
    member = World.new()

    owner = Fixtures.user()
    automation = World.new(user: owner, instance: Fixtures.enroll(owner, %{instance_kind: "automation"}))

    allowed = World.run!(member, access: :readonly)
    isolated = World.run!(automation, access: :readonly)

    assert json_response(list_tools(allowed.token), 403)["error"] == "unauthorized_credential_class"
    assert json_response(list_tools(allowed.token, "?run_id=#{allowed.run_id}"), 200)["result"]

    assert %{"error" => "unauthorized_credential_class"} =
             json_response(list_tools(isolated.token, "?run_id=#{isolated.run_id}"), 403)

    # Recall itself refuses too, independently of the HTTP plug.
    assert {:error, %{code: "unauthorized_credential_class", status: :forbidden}} =
             Recall.execute(isolated.credential, "symmetry_search_turns", %{"query" => "q"})

    World.travel!(allowed, :expired)
    assert json_response(list_tools(allowed.token, "?run_id=#{allowed.run_id}"), 401)["error"] == "credential_expired"
  end
end
