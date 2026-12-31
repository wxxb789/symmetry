defmodule SymmetryControl.Archive.IngestHttpTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.ArchiveWorld
  alias SymmetryControl.Fixtures.Archive

  setup do: {:ok, world: ArchiveWorld.new()}

  defp ingest(world, body),
    do: world.instance.token |> as() |> json_post("/api/v2/archive/ingest", body) |> json_response(200)

  defp ingest_gzip(world, body) do
    world.instance.token
    |> as()
    |> put_req_header("content-encoding", "gzip")
    |> put_req_header("content-type", "application/json")
    |> post("/api/v2/archive/ingest", Archive.gzip(body))
    |> json_response(200)
  end

  test "plain JSON and gzip that inflates to over 1 MiB are both accepted", %{world: world} do
    assert %{"sessions" => [_]} = ingest(world, ArchiveWorld.body(world, ["plain"]))

    content = String.duplicate("a", 25_000)
    large = ArchiveWorld.body(world, List.duplicate(content, 50))
    assert byte_size(Jason.encode!(large)) > 1_048_576

    assert %{"sessions" => [%{"turns" => turns}]} = ingest_gzip(world, large)
    assert length(turns) == 50
  end

  test "rejections map to their HTTP status and code", %{world: world} do
    edge = ArchiveWorld.body(world, [Archive.turn(1, "a", %{"incarnation_seq" => 2_147_483_647})])
    ingest(world, edge)
    fresh = fn body -> %{body | "batch_id" => Ecto.UUID.generate()} end
    change = fn key, value -> update_in(edge["sessions"], fn [s] -> [Map.put(s, key, value)] end) end
    sibling = row!("repositories", id: Fixtures.repository(world.project_id)).full_name
    [turn] = hd(edge["sessions"])["turns"]
    rewrite = %{turn | "content_text" => "b", "content_sha256" => Fixtures.sha256("b")}

    cases = [
      {%{fresh.(edge) | "instance_id" => Ecto.UUID.generate()}, 403, "instance_mismatch"},
      {fresh.(change.("repository_slug", "acme/unknown")), 422, "project_unresolved"},
      {fresh.(change.("turns", [%{turn | "content_text" => "forged"}])), 422, "content_sha256_mismatch"},
      {fresh.(change.("repository_slug", sibling)), 409, "project_mismatch"},
      {change.("git_branch", "other"), 409, "batch_id_conflict"},
      {fresh.(change.("turns", [rewrite])), 409, "incarnation_overflow"}
    ]

    for {body, status, code} <- cases do
      conn = world.instance.token |> as() |> json_post("/api/v2/archive/ingest", body)
      assert {conn.status, Jason.decode!(conn.resp_body)["error"]} == {status, code}
    end
  end
end
