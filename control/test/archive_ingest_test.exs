defmodule SymmetryControl.ArchiveIngestTest do
  use SymmetryControl.ConnCase, async: false

  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Repo

  setup do
    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = SymmetryControl.Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/ingest-#{System.unique_integer([:positive])}")

    %{user: user, instance: instance, token: token, project: project, repository: repository}
  end

  test "gzip ingest derives attribution server-side and stores an immutable turn", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"turns" => [turn(1, "first archived turn", %{"files_touched" => ["lib/a.ex", "lib/a.ex"]})]}
      ])

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 200
    response = json_body(conn)
    assert response["schema_version"] == "symmetry.v2.archive_ingest_response"
    assert [session] = response["sessions"]
    assert [turn] = session["turns"]
    refute turn["replayed"]

    stored = Repo.get!(CollectedSession, session["session_id"])
    assert stored.user_id == ctx.user.id
    assert stored.instance_id == ctx.instance.id
    assert stored.origin_kind == "human"
    assert stored.project_id == ctx.project.id
    assert stored.repository_id == ctx.repository.id

    turn_row = Repo.get!(CollectedTurn, turn["turn_id"])
    assert turn_row.content_text == "first archived turn"
    assert turn_row.content_sha256 == :crypto.hash(:sha256, "first archived turn")
    assert turn_row.files_touched == ["lib/a.ex"]
    assert turn_row.files_touched_text =~ "lib/a.ex"
  end

  test "replayed coordinate with the same digest returns the existing turn id", ctx do
    payload = body(ctx.instance, ctx.repository, [%{"turns" => [turn(1, "same")]}])

    first = ctx |> post_gzip(payload, "/api/v2/archive/ingest") |> json_body()
    second = ctx |> post_gzip(payload, "/api/v2/archive/ingest") |> json_body()

    assert session_turn_ids(first) == session_turn_ids(second)
    assert second["replayed"] == true
    assert Repo.aggregate(CollectedTurn, :count) == 1
  end

  test "differing content at the same coordinate opens a bumped incarnation without overwriting", ctx do
    native = "native-bump-#{System.unique_integer([:positive])}"
    first_body = body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "original")]}])
    first = ctx |> post_gzip(first_body, "/api/v2/archive/ingest") |> json_body()

    second_body =
      body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "rewritten")]}])

    second = ctx |> post_gzip(second_body, "/api/v2/archive/ingest") |> json_body()

    [first_session] = first["sessions"]
    [second_session] = second["sessions"]
    [first_turn] = first_session["turns"]
    [second_turn] = second_session["turns"]

    assert second_turn["incarnation_seq"] == 2
    assert second_turn["turn_id"] != first_turn["turn_id"]

    original = Repo.get!(CollectedTurn, first_turn["turn_id"])
    bumped = Repo.get!(CollectedTurn, second_turn["turn_id"])
    assert original.content_text == "original"
    assert bumped.content_text == "rewritten"
    assert Repo.get!(CollectedSession, first_session["session_id"]).current_incarnation_seq == 2
  end

  test "replaying an already-bumped rewrite stays idempotent", ctx do
    native = "native-replay-bump-#{System.unique_integer([:positive])}"

    first =
      ctx
      |> post_gzip(
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "original")]}]),
        "/api/v2/archive/ingest"
      )
      |> json_body()

    second =
      ctx
      |> post_gzip(
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "rewritten")]}]),
        "/api/v2/archive/ingest"
      )
      |> json_body()

    third =
      ctx
      |> post_gzip(
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "rewritten")]}]),
        "/api/v2/archive/ingest"
      )
      |> json_body()

    [first_session] = first["sessions"]
    [second_session] = second["sessions"]
    [third_session] = third["sessions"]

    [first_turn] = first_session["turns"]
    [second_turn] = second_session["turns"]
    [third_turn] = third_session["turns"]

    assert second_turn["incarnation_seq"] == 2
    assert third_turn["turn_id"] == second_turn["turn_id"]
    assert third_turn["incarnation_seq"] == 2
    assert third["replayed"] == true
    assert Repo.aggregate(CollectedTurn, :count) == 2
    assert Repo.get!(CollectedSession, third_session["session_id"]).current_incarnation_seq == 2
    refute first_turn["turn_id"] == second_turn["turn_id"]
  end

  test "compressed body over 512 KiB is rejected before decompression", ctx do
    oversized = :crypto.strong_rand_bytes(520 * 1024)

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> put_req_header("content-encoding", "gzip")
      |> post("/api/v2/archive/ingest", oversized)

    assert conn.status == 413
    assert json_body(conn)["error"] == "compressed_body_too_large"
  end

  test "gzip bomb over 2 MiB decompressed is rejected", ctx do
    bomb = ctx |> bomb_body() |> gzip()
    assert byte_size(bomb) < 512 * 1024

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> put_req_header("content-encoding", "gzip")
      |> post("/api/v2/archive/ingest", bomb)

    assert conn.status == 413
    assert json_body(conn)["error"] == "decompressed_body_too_large"
  end

  test "content digest mismatch is rejected", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"turns" => [turn(1, "real content", %{"content_sha256" => String.duplicate("0", 64)})]}
      ])

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422
    assert json_body(conn)["error"] == "content_sha256_mismatch"
  end

  test "wire instance can never substitute another instance", ctx do
    payload =
      ctx.instance |> body(ctx.repository, [%{"turns" => [turn(1, "x")]}]) |> Map.put("instance_id", Ecto.UUID.generate())

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 403
    assert json_body(conn)["error"] == "instance_mismatch"
  end

  test "automation instances derive origin_kind automation", ctx do
    user = SymmetryControl.AuthFixtures.user()

    {instance, token} =
      SymmetryControl.AuthFixtures.instance(user, %{instance_kind: "automation"})

    payload = body(instance, ctx.repository, [%{"turns" => [turn(1, "automated")]}])
    credential = instance_credential(token)
    response = SymmetryControl.Archive.Ingest.ingest(credential, payload)

    assert {:ok, %{"sessions" => [session]}} = response
    assert Repo.get!(CollectedSession, session["session_id"]).origin_kind == "automation"
  end

  test "more than 100 turns across sessions is rejected", ctx do
    sessions =
      for group <- 1..2 do
        %{
          "native_session_id" => "many-#{group}-#{System.unique_integer([:positive])}",
          "turns" => Enum.map(1..60, &turn(&1, "turn #{group}-#{&1}"))
        }
      end

    payload = body(ctx.instance, ctx.repository, sessions)
    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422
    assert json_body(conn)["error"] == "too_many_turns"
  end

  test "unresolved repository is a terminal record-specific rejection", ctx do
    payload =
      ctx.instance
      |> body(ctx.repository, [%{"turns" => [turn(1, "x")]}])
      |> put_in(["sessions", Access.at(0), "repository_slug"], "org/not-enrolled")

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422
    assert json_body(conn)["error"] == "project_unresolved"
  end

  test "uncompressed ingest is accepted within the decompressed ceiling", ctx do
    payload = body(ctx.instance, ctx.repository, [%{"turns" => [turn(1, "plain")]}])

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> post("/api/v2/archive/ingest", Jason.encode!(payload))

    assert conn.status == 200
  end

  test "seeded ancestry marks imported prefix turns", ctx do
    source_native = "source-#{System.unique_integer([:positive])}"
    target_native = "target-#{System.unique_integer([:positive])}"

    source_body =
      body(ctx.instance, ctx.repository, [%{"native_session_id" => source_native, "turns" => [turn(1, "seed source")]}])

    source_response = ctx |> post_gzip(source_body, "/api/v2/archive/ingest") |> json_body()
    [source_session] = source_response["sessions"]

    target_body =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => target_native,
          "seeded_from_session_id" => source_native,
          "seeded_from_incarnation_seq" => 1,
          "seeded_up_to_turn_seq" => 1,
          "turns" => [turn(1, "seed source"), turn(2, "new target work")]
        }
      ])

    target = ctx |> post_gzip(target_body, "/api/v2/archive/ingest") |> json_body()
    [target_session] = target["sessions"]

    stored = Repo.get!(CollectedSession, target_session["session_id"])
    assert stored.seeded_from_session_id == source_session["session_id"]
    assert stored.seeded_up_to_turn_seq == 1

    [seed_turn, new_turn] = target_session["turns"]
    assert Repo.get!(CollectedTurn, seed_turn["turn_id"]).is_imported_seed == true
    assert Repo.get!(CollectedTurn, new_turn["turn_id"]).is_imported_seed == false
  end

  test "accepts gzip archive ingest whose decompressed JSON is between 1 MiB and 2 MiB", ctx do
    # 50 turns * 25 KiB = ~1.25 MiB decompressed (> 1 MiB RawJson default, < 2 MiB declared cap),
    # compressing well below the 512 KiB wire cap.
    turns =
      for seq <- 1..50 do
        turn(seq, String.duplicate("x", 25 * 1024))
      end

    payload = body(ctx.instance, ctx.repository, [%{"turns" => turns}])
    assert byte_size(Jason.encode!(payload)) > 1_048_576
    assert byte_size(Jason.encode!(payload)) < 2 * 1024 * 1024

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 200
  end

  defp session_turn_ids(response) do
    Enum.map(response["sessions"], fn session -> {session["session_id"], Enum.map(session["turns"], & &1["turn_id"])} end)
  end

  defp post_gzip(ctx, payload, path) do
    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.token)
    |> put_req_header("content-type", "application/json")
    |> put_req_header("content-encoding", "gzip")
    |> post(path, gzip(payload))
  end

  defp bomb_body(ctx) do
    body(ctx.instance, ctx.repository, [%{"turns" => [turn(1, String.duplicate("a", 3 * 1024 * 1024))]}])
  end
end
