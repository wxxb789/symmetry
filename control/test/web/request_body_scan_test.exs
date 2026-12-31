defmodule SymmetryControlWeb.RequestBodyScanTest do
  use SymmetryControlWeb.ConnCase

  test "a duplicate key is refused before identity work or writes" do
    instance = Fixtures.enroll()
    duplicate = ~s({"schema_version":"a","schema_version":"b"})
    worktree_path = "/api/v2/instances/#{instance.id}/worktrees/#{Fixtures.sha256("wt")}"

    counts = fn -> Enum.map(~w(instances recall_tokens worktrees), &count/1) end
    before = counts.()

    for conn <- [
          json_post(api_conn(), "/api/v2/instances/enroll", duplicate),
          json_post(as(instance.token), "/api/v2/recall-tokens", duplicate),
          json_put(as(instance.token), worktree_path, duplicate)
        ] do
      assert %{"error" => "malformed_wire_json", "context" => %{"class" => "duplicate_key"}} =
               json_response(conn, 400)
    end

    assert counts.() == before
  end
end
