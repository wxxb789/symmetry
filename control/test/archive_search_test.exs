defmodule SymmetryControl.ArchiveSearchTest do
  use SymmetryControl.DataCase, async: false

  import Phoenix.ConnTest, except: [build_conn: 0]
  import Plug.Conn
  import SymmetryControl.ArchiveFixtures
  import SymmetryControl.ConnCase

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Repo

  @endpoint SymmetryControlWeb.Endpoint

  setup do
    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = SymmetryControl.Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/search-#{System.unique_integer([:positive])}")
    credential = instance_credential(token)
    {_session, raw_session} = SymmetryControl.AuthFixtures.session_token(user)

    %{
      user: user,
      instance: instance,
      token: token,
      project: project,
      team: team,
      repository: repository,
      credential: credential,
      user_credential: raw_session |> SymmetryControl.Accounts.authenticate_session() |> elem(1),
      raw_session: raw_session
    }
  end

  test "FTS returns plain snippets with character offset spans and provenance", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "search-a",
          "turns" => [
            turn(1, "We discussed pgvector and embeddings for the archive", %{
              "files_touched" => ["lib/archive/search.ex"]
            })
          ]
        }
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [turn] = session["turns"]

    assert {:ok, result} = Recall.execute(ctx.credential, "symmetry_search_turns", %{"query" => "pgvector"})
    assert [hit] = result["turns"]
    assert hit["turn_id"] == turn["turn_id"]
    assert hit["session_id"] == session["session_id"]
    assert hit["incarnation_seq"] == 1
    assert hit["turn_seq"] == 1
    refute hit["snippet"] =~ "<"
    assert hit["spans"] != []

    [[start, stop]] = hit["spans"]
    assert String.downcase(String.slice(hit["snippet"], start, stop - start)) == "pgvector"
  end

  test "structured filters scope by file path and repository", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "search-b",
          "turns" => [turn(1, "filterable content", %{"files_touched" => ["lib/only/here.ex"]})]
        }
      ])

    ingest!(ctx.token, payload)

    assert {:ok, %{"turns" => [_]}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{
               "query" => "filterable",
               "file_path" => "lib/only/here.ex",
               "repository_slug" => ctx.repository.full_name
             })

    assert {:ok, %{"turns" => []}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{
               "query" => "filterable",
               "file_path" => "lib/other.ex"
             })
  end

  test "branch and outcome filters scope sessions", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "branch-filter",
          "git_branch" => "feature/search",
          "turns" => [turn(1, "branch filtered content")]
        }
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    mark_terminal!(session["session_id"])

    assert {:ok, %{"turns" => [_]}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{
               "query" => "branch filtered",
               "branch" => "feature/search",
               "outcome" => "succeeded"
             })

    assert {:ok, %{"turns" => []}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{
               "query" => "branch filtered",
               "branch" => "main"
             })
  end

  test "imported seed turns are excluded from every search surface", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "seed-search",
          "turns" => [turn(1, "seeded-only-marker", %{"is_imported_seed" => true})]
        }
      ])

    ingest!(ctx.token, payload)

    assert {:ok, %{"turns" => []}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{"query" => "seeded-only-marker"})

    assert {:ok, %{"sessions" => []}} =
             Recall.execute(ctx.credential, "symmetry_search_sessions", %{"query" => "seeded-only-marker"})
  end

  test "quarantine clears payload, generated FTS, and every read path", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "quarantine-search",
          "turns" => [turn(1, "quarantine-secret-marker", %{"files_touched" => ["lib/secret.ex"]})]
        }
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [turn] = session["turns"]

    assert {:ok, %{"turns" => [_]}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{"query" => "quarantine-secret-marker"})

    assert {:ok, result} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "project_id" => ctx.project.id,
               "turn_ids" => [turn["turn_id"]]
             })

    assert result["quarantined_turns"] == 1

    row = Repo.get!(CollectedTurn, turn["turn_id"])
    assert row.is_quarantined
    assert row.content_text == ""
    assert row.files_touched == []
    assert row.files_touched_text == ""
    assert row.structured_payload == nil

    %{rows: [[tsv]]} =
      Repo.query!("SELECT search_tsv::text FROM collected_turns WHERE id = $1::uuid", [Ecto.UUID.dump!(turn["turn_id"])])

    assert tsv in [nil, ""]

    assert {:ok, %{"turns" => []}} =
             Recall.execute(ctx.credential, "symmetry_search_turns", %{"query" => "quarantine-secret-marker"})

    assert {:error, %{code: "turn_quarantined"}} =
             Recall.execute(ctx.credential, "symmetry_get_turn", %{"turn_id" => turn["turn_id"]})
  end

  test "quarantine emits tombstone and redaction room events for linked turns", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "room-quarantine", "turns" => [turn(1, "room secret")]}
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [stored_turn] = session["turns"]

    workroom_id = Ecto.UUID.generate()

    Repo.insert_all("workrooms", [%{id: Ecto.UUID.dump!(workroom_id), project_id: Ecto.UUID.dump!(ctx.project.id)}])

    Repo.insert_all("room_events", [
      %{
        workroom_id: Ecto.UUID.dump!(workroom_id),
        seq: 1,
        kind: "chat_message",
        author_kind: "user",
        payload: %{},
        archive_turn_id: Ecto.UUID.dump!(stored_turn["turn_id"]),
        archive_session_id: Ecto.UUID.dump!(session["session_id"]),
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      }
    ])

    assert {:ok, _} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [stored_turn["turn_id"]]
             })

    kinds =
      Repo.all(
        from(e in "room_events", where: e.workroom_id == ^Ecto.UUID.dump!(workroom_id), select: e.kind, order_by: e.seq)
      )

    assert "quarantined_tombstone" in kinds
    assert "redaction_applied" in kinds
  end

  test "POST /api/v2/archive/quarantine rejects a cookie-less bearer without CSRF and applies with it", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "http-quarantine", "turns" => [turn(1, "http secret")]}
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [stored_turn] = session["turns"]

    body = %{
      "schema_version" => "symmetry.v2.archive_quarantine_request",
      "turn_ids" => [stored_turn["turn_id"]]
    }

    rejected =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.raw_session)
      |> put_req_header("content-type", "application/json")
      |> post("/api/v2/archive/quarantine", Jason.encode!(body))

    assert rejected.status == 403

    accepted =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.raw_session)
      |> put_req_header("content-type", "application/json")
      |> send_csrf(ctx.raw_session)
      |> post("/api/v2/archive/quarantine", Jason.encode!(body))

    assert accepted.status == 200
    assert json_body(accepted)["quarantined_turns"] == 1
  end

  test "replaying a quarantined batch never resurrects the session flag", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "quarantine-replay", "turns" => [turn(1, "quarantined replay content")]}
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [stored_turn] = session["turns"]

    assert {:ok, _} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [stored_turn["turn_id"]]
             })

    replay = ingest!(ctx.token, payload)
    assert replay["replayed"] == true
    assert Repo.get!(CollectedSession, session["session_id"]).is_quarantined
    assert Repo.get!(CollectedTurn, stored_turn["turn_id"]).is_quarantined
  end

  test "quarantine flags project team credentials for rotation", ctx do
    credential_name = "cred-#{System.unique_integer([:positive])}"
    unmatched_name = "unmatched-#{System.unique_integer([:positive])}"

    Repo.insert_all("team_credentials", [
      %{
        team_id: Ecto.UUID.dump!(ctx.team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: credential_name,
        kind: "OPENAI_API_KEY",
        ciphertext: <<1, 2, 3>>
      },
      %{
        team_id: Ecto.UUID.dump!(ctx.team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: unmatched_name,
        kind: "OPENAI_API_KEY",
        ciphertext: <<4, 5, 6>>
      }
    ])

    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "credential-rotation", "turns" => [turn(1, "credential secret")]}
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]
    [stored_turn] = session["turns"]

    assert {:ok, res} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [stored_turn["turn_id"]],
               "credential_names" => [credential_name]
             })

    assert res["rotation_flagged"] == true

    assert Repo.one!(
             from(c in "team_credentials",
               where: c.team_id == ^Ecto.UUID.dump!(ctx.team.id) and c.name == ^credential_name,
               select: c.rotation_required
             )
           )

    refute Repo.one!(
             from(c in "team_credentials",
               where: c.team_id == ^Ecto.UUID.dump!(ctx.team.id) and c.name == ^unmatched_name,
               select: c.rotation_required
             )
           )
  end

  test "quarantine by explicit coordinates targets exactly that incarnation", ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "explicit-coordinate", "turns" => [turn(1, "explicit secret")]}
      ])

    response = ingest!(ctx.token, payload)
    [session] = response["sessions"]

    assert {:ok, result} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turns" => [
                 %{"session_id" => session["session_id"], "incarnation_seq" => 1, "turn_seq" => 1}
               ]
             })

    assert result["quarantined_turns"] == 1
    assert result["turn_ids"] == [hd(session["turns"])["turn_id"]]
  end

  test "quarantine by all_incarnations clears every incarnation of a turn_seq", ctx do
    native = "multi-inc-#{System.unique_integer([:positive])}"

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "first revision")]}])
    )

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "second revision")]}])
    )

    [session] =
      Repo.all(from(s in CollectedSession, where: s.native_session_id == ^native, select: s))

    assert {:ok, result} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "project_id" => ctx.project.id,
               "turns" => [%{"session_id" => session.id, "turn_seq" => 1, "all_incarnations" => true}]
             })

    assert result["quarantined_turns"] == 2
    assert Repo.aggregate(from(t in CollectedTurn, where: t.session_id == ^session.id and t.is_quarantined), :count) == 2
  end

  test "recall enforces the 3,072 byte ceiling with a next cursor", ctx do
    turns =
      Enum.map(1..20, fn seq ->
        turn(seq, "needle " <> String.duplicate("context ", 30) <> " ##{seq}", %{"role" => "assistant"})
      end)

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [%{"native_session_id" => "cap-session", "turns" => turns}])
    )

    assert {:ok, result} = Recall.execute(ctx.credential, "symmetry_recall", %{"query" => "needle", "limit" => 20})
    assert result["truncated"] == true
    assert result["next_cursor"]
    assert byte_size(Jason.encode!(result["turns"])) <= 3_072
  end
end
