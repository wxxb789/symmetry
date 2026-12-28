defmodule SymmetryControl.SchemaConstraintsTest do
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Repo

  test "fresh schema retires the cutover bridge objects but keeps immutable stop evidence" do
    assert %{rows: [[nil]]} = Repo.query!("SELECT to_regclass('cutover_drain_state')")

    assert %{rows: []} =
             Repo.query!(
               """
               SELECT column_name
                 FROM information_schema.columns
                WHERE table_schema = current_schema()
                  AND table_name = 'worktrees'
                  AND column_name = 'registration_version'
               """
             )

    assert %{rows: [["run_stops", "run_stops_legacy"]]} =
             Repo.query!(
               "SELECT to_regclass('run_stops')::text, to_regclass('run_stops_legacy')::text"
             )
  end

  test "normatively long text columns accept values beyond the old 255-character varchar" do
    login_return = "/portal/workrooms/" <> String.duplicate("a", 1_010)
    content = String.duplicate("marked text ", 400)
    path = String.duplicate("control/lib/symmetry_control/", 15) <> "module.ex"
    body = String.duplicate("memory body ", 400)
    excerpt = String.duplicate("excerpt ", 45)

    login_id =
      insert!("auth_login_transactions", %{
        state_hash: :crypto.strong_rand_bytes(16),
        nonce_hash: :crypto.strong_rand_bytes(16),
        browser_binding_hash: :crypto.strong_rand_bytes(16),
        code_challenge: String.duplicate("c", 43),
        return_to: login_return,
        expires_at: in_future()
      })

    fixtures = archive_fixtures()
    turn = fixtures.turn

    Repo.query!(
      "UPDATE collected_turns SET content_text = $1, files_touched = ARRAY[$2]::text[], files_touched_text = $2 WHERE id = $3",
      [content, path, dump(turn.id)]
    )

    note_id =
      insert!("memory_notes", %{project_id: dump(fixtures.project_id), slug: "long-#{unique()}", category: "repo_gotcha"})

    revision_id =
      insert!("memory_revisions", %{
        note_id: dump(note_id),
        project_id: dump(fixtures.project_id),
        revision: 1,
        title: "Long memory",
        summary_line: "Long memory body",
        body_markdown: body,
        authored_by_kind: "human"
      })

    insert_row!("memory_citations", %{
      revision_id: dump(revision_id),
      turn_id: dump(turn.id),
      session_id: dump(turn.session_id),
      incarnation_seq: turn.incarnation_seq,
      turn_seq: turn.turn_seq,
      excerpt: excerpt
    })

    assert Repo.one(
             from(l in "auth_login_transactions", where: l.id == type(^uuid(login_id), :binary_id), select: l.return_to)
           ) ==
             login_return

    assert %{content_text: ^content, files_touched: [^path]} =
             Repo.one(
               from(t in "collected_turns",
                 where: t.id == type(^uuid(turn.id), :binary_id),
                 select: %{content_text: t.content_text, files_touched: t.files_touched}
               )
             )

    assert Repo.one(
             from(r in "memory_revisions", where: r.id == type(^uuid(revision_id), :binary_id), select: r.body_markdown)
           ) ==
             body

    assert Repo.one(
             from(c in "memory_citations", where: c.turn_id == type(^uuid(turn.id), :binary_id), select: c.excerpt)
           ) ==
             excerpt
  end

  test "canonical 256-character identifiers fit machine_fingerprint, source_turn_id, and native_entry_id" do
    fixtures = archive_fixtures()
    fingerprint_256 = "fp:" <> String.duplicate("a", 253)
    source_turn_256 = "turn:" <> String.duplicate("b", 251)
    native_entry_256 = "entry:" <> String.duplicate("c", 250)

    assert String.length(fingerprint_256) == 256
    assert String.length(source_turn_256) == 256
    assert String.length(native_entry_256) == 256

    instance_id =
      insert!("instances", %{
        owner_user_id: dump(insert_user()),
        instance_kind: "member",
        hostname: "host-#{unique()}",
        os: "linux",
        arch: "amd64",
        machine_fingerprint: fingerprint_256,
        token_sha256: :crypto.strong_rand_bytes(32),
        token_expires_at: in_future()
      })

    assert Repo.one(
             from(i in "instances", where: i.id == type(^uuid(instance_id), :binary_id), select: i.machine_fingerprint)
           ) ==
             fingerprint_256

    turn_id =
      insert!("collected_turns", %{
        session_id: dump(fixtures.session_id),
        incarnation_seq: 1,
        turn_seq: 99,
        native_entry_id: native_entry_256,
        role: "assistant",
        content_text: "boundary turn",
        content_sha256: :crypto.hash(:sha256, "boundary turn"),
        occurred_at: in_future()
      })

    assert Repo.one(
             from(t in "collected_turns", where: t.id == type(^uuid(turn_id), :binary_id), select: t.native_entry_id)
           ) ==
             native_entry_256

    event_id = Ecto.UUID.generate()

    insert!(
      "room_events",
      Map.put(event_attrs(fixtures.workroom_id, 50, event_id), :source_turn_id, source_turn_256)
    )

    assert Repo.one(from(e in "room_events", where: e.id == type(^event_id, :binary_id), select: e.source_turn_id)) ==
             source_turn_256
  end

  test "collected_turns generated search_tsv and both partial GIN indexes are active on PG18" do
    fixtures = archive_fixtures()

    Repo.query!(
      """
      UPDATE collected_turns
      SET files_touched = ARRAY['control/lib/symmetry_control/runs.ex']::text[],
          files_touched_text = 'control/lib/symmetry_control/runs.ex',
          tool_name = 'apply_patch',
          content_text = 'verified generated search vector weights'
      WHERE id = $1
      """,
      [dump(fixtures.turn.id)]
    )

    %{rows: [[tsv_text, matches_file, matches_tool, matches_body]]} =
      Repo.query!(
        """
        SELECT
          search_tsv::text,
          search_tsv @@ to_tsquery('simple', '''control/lib/symmetry_control/runs.ex'':A'),
          search_tsv @@ to_tsquery('english', 'apply:B'),
          search_tsv @@ to_tsquery('english', 'vector:C')
        FROM collected_turns
        WHERE id = $1
        """,
        [dump(fixtures.turn.id)]
      )

    assert is_binary(tsv_text) and tsv_text != ""
    assert matches_file == true
    assert matches_tool == true
    assert matches_body == true

    %{rows: index_rows} =
      Repo.query!("""
      SELECT indexname, indexdef
      FROM pg_indexes
      WHERE tablename = 'collected_turns'
        AND indexname IN ('collected_turns_search_tsv_gin', 'collected_turns_files_gin')
      ORDER BY indexname
      """)

    assert [
             ["collected_turns_files_gin", files_def],
             ["collected_turns_search_tsv_gin", search_def]
           ] = index_rows

    assert files_def =~ ~r/USING gin/i
    assert files_def =~ ~r/WHERE \(NOT is_quarantined\)/i
    assert search_def =~ ~r/USING gin/i
    assert search_def =~ ~r/WHERE \(\(NOT is_quarantined\) AND \(NOT is_imported_seed\)\)/i
  end

  test "room event ids are unique across workrooms" do
    fixtures = archive_fixtures()
    other_workroom = insert!("workrooms", %{project_id: dump(fixtures.project_id)})
    event_id = Ecto.UUID.generate()

    insert!("room_events", event_attrs(fixtures.workroom_id, 1, event_id))

    assert_constraint_violation(fn ->
      insert!("room_events", event_attrs(other_workroom, 1, event_id))
    end)
  end

  test "a worktree claim cannot pair instance B with a worktree owned by instance A" do
    fixtures = archive_fixtures()
    other_instance = insert_instance()

    assert_constraint_violation(fn ->
      insert_row!("worktree_claims", %{
        instance_id: dump(other_instance),
        worktree_id: dump(fixtures.worktree_id)
      })
    end)
  end

  test "a citation cannot pair one turn id with another turn's coordinates" do
    fixtures = archive_fixtures()
    second = insert_turn(fixtures.session_id, 2)

    note_id =
      insert!("memory_notes", %{project_id: dump(fixtures.project_id), slug: "cite-#{unique()}", category: "repo_gotcha"})

    revision_id =
      insert!("memory_revisions", %{
        note_id: dump(note_id),
        project_id: dump(fixtures.project_id),
        revision: 1,
        title: "Citation",
        summary_line: "Citation",
        body_markdown: "body",
        authored_by_kind: "human"
      })

    assert_constraint_violation(fn ->
      insert_row!("memory_citations", %{
        revision_id: dump(revision_id),
        turn_id: dump(fixtures.turn.id),
        session_id: dump(fixtures.session_id),
        incarnation_seq: 1,
        turn_seq: second.turn_seq,
        excerpt: "mismatched coordinates"
      })
    end)
  end

  test "room event archive links bind turn id to its exact coordinates" do
    fixtures = archive_fixtures()
    second = insert_turn(fixtures.session_id, 2)

    assert_constraint_violation(fn ->
      insert!(
        "room_events",
        Map.merge(event_attrs(fixtures.workroom_id, 2, Ecto.UUID.generate()), %{
          archive_turn_id: dump(fixtures.turn.id),
          archive_session_id: dump(fixtures.session_id),
          archive_incarnation_seq: 1,
          archive_turn_seq: second.turn_seq
        })
      )
    end)

    # MATCH FULL rejects every partial-null combination (only all-null or all-4-matching is valid).
    partial_combinations = [
      %{archive_turn_id: dump(fixtures.turn.id)},
      %{archive_session_id: dump(fixtures.session_id)},
      %{archive_incarnation_seq: 1},
      %{archive_turn_seq: 1},
      %{archive_turn_id: dump(fixtures.turn.id), archive_session_id: dump(fixtures.session_id)},
      %{
        archive_turn_id: dump(fixtures.turn.id),
        archive_session_id: dump(fixtures.session_id),
        archive_incarnation_seq: 1
      },
      %{
        archive_session_id: dump(fixtures.session_id),
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      }
    ]

    for {partial, offset} <- Enum.with_index(partial_combinations, 10) do
      assert_constraint_violation(fn ->
        insert!(
          "room_events",
          Map.merge(event_attrs(fixtures.workroom_id, offset, Ecto.UUID.generate()), partial)
        )
      end)
    end

    # Valid full 4-tuple succeeds.
    insert!(
      "room_events",
      Map.merge(event_attrs(fixtures.workroom_id, 25, Ecto.UUID.generate()), %{
        archive_turn_id: dump(fixtures.turn.id),
        archive_session_id: dump(fixtures.session_id),
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      })
    )
  end

  test "archive sequence coordinates enforce positive int32 bounds (reject 0, accept INT32_MAX)" do
    fixtures = archive_fixtures()

    # Zero incarnation_seq or turn_seq on collected_turns is rejected.
    assert_constraint_violation(fn ->
      insert!("collected_turns", %{
        session_id: dump(fixtures.session_id),
        incarnation_seq: 0,
        turn_seq: 1,
        role: "assistant",
        content_text: "zero inc",
        content_sha256: :crypto.hash(:sha256, "zero inc"),
        occurred_at: in_future()
      })
    end)

    assert_constraint_violation(fn ->
      insert!("collected_turns", %{
        session_id: dump(fixtures.session_id),
        incarnation_seq: 1,
        turn_seq: 0,
        role: "assistant",
        content_text: "zero turn",
        content_sha256: :crypto.hash(:sha256, "zero turn"),
        occurred_at: in_future()
      })
    end)

    # Negative coordinates are also rejected.
    assert_constraint_violation(fn ->
      insert!("collected_turns", %{
        session_id: dump(fixtures.session_id),
        incarnation_seq: -1,
        turn_seq: 1,
        role: "assistant",
        content_text: "neg inc",
        content_sha256: :crypto.hash(:sha256, "neg inc"),
        occurred_at: in_future()
      })
    end)

    # INT32_MAX (2_147_483_647) is accepted on both collected_turns and room_events.
    max_int32 = 2_147_483_647

    max_turn_id =
      insert!("collected_turns", %{
        session_id: dump(fixtures.session_id),
        incarnation_seq: max_int32,
        turn_seq: max_int32,
        role: "assistant",
        content_text: "max int32 turn",
        content_sha256: :crypto.hash(:sha256, "max int32 turn"),
        occurred_at: in_future()
      })

    insert!(
      "room_events",
      Map.merge(event_attrs(fixtures.workroom_id, 60, Ecto.UUID.generate()), %{
        archive_turn_id: dump(max_turn_id),
        archive_session_id: dump(fixtures.session_id),
        archive_incarnation_seq: max_int32,
        archive_turn_seq: max_int32
      })
    )
  end

  test "room event source runs are checked" do
    fixtures = archive_fixtures()

    assert_constraint_violation(fn ->
      insert!(
        "room_events",
        Map.put(event_attrs(fixtures.workroom_id, 3, Ecto.UUID.generate()), :source_run_id, dump(Ecto.UUID.generate()))
      )
    end)
  end

  test "execution request disposition and access mode are finite enums" do
    fixtures = archive_fixtures()

    assert_constraint_violation(fn ->
      insert!("execution_requests", request_attrs(fixtures.workroom_id, %{disposition: "bogus"}))
    end)

    assert_constraint_violation(fn ->
      insert!("execution_requests", request_attrs(fixtures.workroom_id, %{access_mode: "rw"}))
    end)
  end

  test "run and execution request states are finite enums" do
    fixtures = archive_fixtures()

    assert_constraint_violation(fn ->
      insert!("execution_requests", request_attrs(fixtures.workroom_id, %{state: "bogus"}))
    end)

    request_id = insert!("execution_requests", request_attrs(fixtures.workroom_id, %{state: "pending"}))

    assert_constraint_violation(fn ->
      insert_row!("runs", %{
        execution_request_id: dump(request_id),
        instance_id: dump(fixtures.instance_id),
        generation: 1,
        claim_id: dump(Ecto.UUID.generate()),
        access_mode: "writer",
        state: "bogus"
      })
    end)
  end

  defp archive_fixtures do
    project_id = insert!("projects", %{team_id: dump(team_id()), name: "Project", slug: "project-#{unique()}"})
    workroom_id = insert!("workrooms", %{project_id: dump(project_id)})
    instance = insert_instance()
    user_id = insert_user()

    worktree_id =
      insert!("worktrees", %{
        instance_id: dump(instance),
        git_dir_fs_id: "git:#{unique()}",
        toplevel_fs_id: "top:#{unique()}",
        git_common_dir_fs_id: "common:#{unique()}"
      })

    session_id =
      insert!("collected_sessions", %{
        instance_id: dump(instance),
        user_id: dump(user_id),
        origin_kind: "human",
        project_id: dump(project_id),
        harness_kind: "codex",
        native_session_id: "native-#{unique()}",
        origin: "local_adhoc",
        started_at: in_future(),
        last_activity_at: in_future()
      })

    turn = insert_turn(session_id, 1)

    %{
      project_id: project_id,
      workroom_id: workroom_id,
      instance_id: instance,
      worktree_id: worktree_id,
      session_id: session_id,
      turn: turn
    }
  end

  defp insert_turn(session_id, turn_seq) do
    id =
      insert!("collected_turns", %{
        session_id: dump(session_id),
        incarnation_seq: 1,
        turn_seq: turn_seq,
        role: "assistant",
        content_text: "turn #{turn_seq}",
        content_sha256: :crypto.hash(:sha256, "turn #{turn_seq}"),
        occurred_at: in_future()
      })

    %{id: id, session_id: session_id, incarnation_seq: 1, turn_seq: turn_seq}
  end

  defp event_attrs(workroom_id, seq, event_id) do
    %{
      workroom_id: dump(workroom_id),
      seq: seq,
      id: dump(event_id),
      kind: "message",
      author_kind: "agent",
      occurred_at: in_future()
    }
  end

  defp request_attrs(workroom_id, overrides) do
    Map.merge(
      %{
        workroom_id: dump(workroom_id),
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        cause_event_seq: unique(),
        epoch_id: 0
      },
      overrides
    )
  end

  defp insert_instance do
    insert!("instances", %{
      owner_user_id: dump(insert_user()),
      instance_kind: "member",
      hostname: "host-#{unique()}",
      os: "windows",
      arch: "amd64",
      machine_fingerprint: "machine:#{unique()}",
      token_sha256: :crypto.strong_rand_bytes(32),
      token_expires_at: in_future()
    })
  end

  defp insert_user do
    insert!("users", %{
      team_id: dump(team_id()),
      entra_tid: "11111111-2222-3333-4444-555555555555",
      entra_oid: Ecto.UUID.generate(),
      email: "user-#{unique()}@example.com"
    })
  end

  defp team_id do
    case Repo.one(from(t in "teams", select: t.id, limit: 1)) do
      nil ->
        insert!("teams", %{
          slug: "team-#{unique()}",
          name: "Team",
          allowed_tenant_ids: ["11111111-2222-3333-4444-555555555555"]
        })

      id ->
        id
    end
  end

  defp insert!(table, attrs) do
    [row] = table |> Repo.insert_all([attrs], returning: [:id]) |> elem(1)
    row.id
  end

  defp insert_row!(table, attrs) do
    {1, _rows} = Repo.insert_all(table, [attrs])
    :ok
  end

  defp assert_constraint_violation(fun) do
    assert_raise Postgrex.Error, fn -> Repo.transaction(fun) end
  end

  defp dump(id) when is_binary(id) and byte_size(id) == 16, do: id
  defp dump(id) when is_binary(id), do: Ecto.UUID.dump!(id)

  defp uuid(id) when is_binary(id) and byte_size(id) == 16, do: Ecto.UUID.load!(id)
  defp uuid(id), do: id

  defp unique, do: System.unique_integer([:positive])

  defp in_future, do: DateTime.shift(DateTime.utc_now(), hour: 1)
end
