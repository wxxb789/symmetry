defmodule SymmetryControl.BaselineConstraintsTest do
  @moduledoc "Invariants the baseline migration itself enforces."
  use SymmetryControl.DataCase

  @int32_max 2_147_483_647

  setup do
    project_id = Fixtures.project()
    user = Fixtures.user()
    instance_id = instance(user.id)
    worktree_id = worktree(instance_id)

    session_id =
      insert!("collected_sessions", %{
        instance_id: instance_id,
        user_id: user.id,
        origin_kind: "human",
        project_id: project_id,
        harness_kind: "codex",
        native_session_id: Fixtures.unique("native"),
        origin: "local_adhoc",
        started_at: DateTime.utc_now(),
        last_activity_at: DateTime.utc_now()
      })

    %{
      project_id: project_id,
      user: user,
      instance_id: instance_id,
      worktree_id: worktree_id,
      session_id: session_id,
      workroom_id: insert!("workrooms", %{project_id: project_id})
    }
  end

  defp instance(user_id, attrs \\ %{}) do
    insert!(
      "instances",
      Map.merge(
        %{
          owner_user_id: user_id,
          instance_kind: "member",
          hostname: "host",
          os: "linux",
          arch: "amd64",
          machine_fingerprint: Fixtures.unique("machine"),
          token_sha256: :crypto.strong_rand_bytes(32),
          token_expires_at: DateTime.utc_now()
        },
        attrs
      )
    )
  end

  defp worktree(instance_id) do
    insert!("worktrees", %{
      instance_id: instance_id,
      git_dir_fs_id: Fixtures.unique("git"),
      toplevel_fs_id: Fixtures.unique("top"),
      git_common_dir_fs_id: Fixtures.unique("common")
    })
  end

  defp turn(context, attrs \\ %{}) do
    attrs =
      Map.merge(
        %{
          session_id: context.session_id,
          incarnation_seq: 1,
          turn_seq: System.unique_integer([:positive]),
          role: "assistant",
          content_text: "content",
          content_sha256: :crypto.hash(:sha256, "content"),
          occurred_at: DateTime.utc_now()
        },
        attrs
      )

    Map.put(attrs, :id, insert!("collected_turns", attrs))
  end

  defp event(context, attrs) do
    insert!(
      "room_events",
      Map.merge(
        %{
          workroom_id: context.workroom_id,
          seq: System.unique_integer([:positive]),
          kind: "message",
          author_kind: "agent"
        },
        attrs
      )
    )
  end

  defp link(turn) do
    %{
      archive_turn_id: turn.id,
      archive_session_id: turn.session_id,
      archive_incarnation_seq: turn.incarnation_seq,
      archive_turn_seq: turn.turn_seq
    }
  end

  defp request(context, attrs \\ %{}) do
    insert!(
      "execution_requests",
      Map.merge(
        %{
          workroom_id: context.workroom_id,
          kind: "chat_turn",
          disposition: "wake",
          access_mode: "writer",
          cause_event_seq: System.unique_integer([:positive]),
          epoch_id: 0
        },
        attrs
      )
    )
  end

  defp run(context, attrs \\ %{}) do
    insert!(
      "runs",
      Map.merge(
        %{
          execution_request_id: request(context),
          instance_id: context.instance_id,
          generation: 1,
          claim_id: Ecto.UUID.generate(),
          access_mode: "writer",
          admission_worktree_id: context.worktree_id
        },
        attrs
      )
    )
  end

  defp revision(context, body) do
    note_id =
      insert!("memory_notes", %{project_id: context.project_id, slug: Fixtures.unique("note"), category: "repo_gotcha"})

    insert!("memory_revisions", %{
      note_id: note_id,
      project_id: context.project_id,
      revision: 1,
      title: "title",
      summary_line: "summary",
      body_markdown: body,
      authored_by_kind: "human"
    })
  end

  defp citation(revision_id, turn, attrs) do
    Repo.insert_all("memory_citations", [
      Map.merge(
        %{
          revision_id: Ecto.UUID.dump!(revision_id),
          turn_id: Ecto.UUID.dump!(turn.id),
          session_id: Ecto.UUID.dump!(turn.session_id),
          incarnation_seq: turn.incarnation_seq,
          turn_seq: turn.turn_seq,
          excerpt: "excerpt"
        },
        attrs
      )
    ])
  end

  # The sandbox savepoints each statement, so the test transaction survives the violation.
  defp violated(fun) do
    fun.()
    :accepted
  rescue
    error in Postgrex.Error -> error.postgres.constraint
  end

  defp assert_violations(cases) do
    for {constraint, fun} <- cases, do: assert(violated(fun) == constraint, constraint)
  end

  test "long text is stored past 255 characters", context do
    long = String.duplicate("a", 1_010)
    excerpt = String.duplicate("e", 360)

    login_id =
      insert!("auth_login_transactions", %{
        state_hash: "s",
        nonce_hash: "n",
        browser_binding_hash: "b",
        code_challenge: "c",
        return_to: "/" <> long,
        expires_at: DateTime.utc_now()
      })

    turn = turn(context, %{content_text: long, files_touched: [long], files_touched_text: long})
    revision_id = revision(context, long)
    citation(revision_id, turn, %{excerpt: excerpt})

    assert row!("auth_login_transactions", id: login_id).return_to == "/" <> long
    assert %{content_text: ^long, files_touched: [^long]} = row!("collected_turns", id: turn.id)
    assert row!("memory_revisions", id: revision_id).body_markdown == long
    assert row!("memory_citations", turn_id: turn.id).excerpt == excerpt
  end

  test "256-character identifiers are stored whole", context do
    id = String.duplicate("i", 256)

    instance_id = instance(context.user.id, %{machine_fingerprint: id})
    turn = turn(context, %{native_entry_id: id})
    event_id = event(context, %{source_turn_id: id})

    assert row!("instances", id: instance_id).machine_fingerprint == id
    assert row!("collected_turns", id: turn.id).native_entry_id == id
    assert row!("room_events", id: event_id).source_turn_id == id
  end

  test "turn search weighs files over tool over content and indexes only searchable turns", context do
    turn =
      turn(context, %{
        files_touched: ["lib/runs.ex"],
        files_touched_text: "lib/runs.ex",
        tool_name: "apply_patch",
        content_text: "verified search weights"
      })

    assert %{rows: [[true, true, true]]} =
             Repo.query!(
               """
               SELECT search_tsv @@ to_tsquery('simple', '''lib/runs.ex'':A'),
                      search_tsv @@ to_tsquery('english', 'apply:B'),
                      search_tsv @@ to_tsquery('english', 'weights:C')
                 FROM collected_turns WHERE id = $1
               """,
               [Ecto.UUID.dump!(turn.id)]
             )

    %{rows: rows} =
      Repo.query!(
        "SELECT indexname, indexdef FROM pg_indexes WHERE indexname LIKE 'collected\\_turns\\_%\\_gin' ORDER BY 1"
      )

    assert [["collected_turns_files_gin", files], ["collected_turns_search_tsv_gin", search]] = rows
    assert files =~ ~r/USING gin .*WHERE \(NOT is_quarantined\)$/
    assert search =~ ~r/USING gin .*WHERE \(\(NOT is_quarantined\) AND \(NOT is_imported_seed\)\)$/
  end

  test "identity and coordinate references cannot be mixed up", context do
    event_id = Ecto.UUID.generate()
    event(context, %{id: event_id})
    other_room = insert!("workrooms", %{project_id: context.project_id})
    other_instance = instance(context.user.id)
    cited = turn(context)
    sibling = turn(context)
    revision_id = revision(context, "body")

    assert_violations([
      {"room_events_id_index", fn -> event(%{context | workroom_id: other_room}, %{id: event_id}) end},
      {"worktree_claims_worktree_coordinates_fkey",
       fn -> insert!("worktree_claims", %{instance_id: other_instance, worktree_id: context.worktree_id}) end},
      {"memory_citations_turn_coordinates_fkey", fn -> citation(revision_id, cited, %{turn_seq: sibling.turn_seq}) end},
      {"room_events_archive_turn_fkey", fn -> event(context, %{link(cited) | archive_turn_seq: sibling.turn_seq}) end},
      {"room_events_source_run_id_fkey", fn -> event(context, %{source_run_id: Ecto.UUID.generate()}) end}
    ])
  end

  test "an event's archive link is all null or the full coordinate tuple", context do
    full = context |> turn() |> link()
    assert event(context, full)

    for size <- 1..3, partial <- [Enum.take(full, size), Enum.take(full, -size)] do
      attrs = Map.new(partial)
      assert violated(fn -> event(context, attrs) end) == "room_events_archive_turn_fkey", inspect(Map.keys(attrs))
    end
  end

  test "archive sequence coordinates are positive 32-bit integers", context do
    for coords <- [%{incarnation_seq: 0}, %{turn_seq: 0}, %{incarnation_seq: -1}] do
      assert violated(fn -> turn(context, coords) end) == "collected_turns_positive_coords_check", inspect(coords)
    end

    max = turn(context, %{incarnation_seq: @int32_max, turn_seq: @int32_max})
    assert event(context, link(max))
  end

  test "enumerated columns reject unknown values", context do
    assert_violations([
      {"execution_requests_disposition_check", fn -> request(context, %{disposition: "bogus"}) end},
      {"execution_requests_access_mode_check", fn -> request(context, %{access_mode: "rw"}) end},
      {"execution_requests_state_check", fn -> request(context, %{state: "bogus"}) end},
      {"runs_state_check", fn -> run(context, %{state: "bogus"}) end}
    ])
  end

  test "only a writer Run needs an admission worktree", context do
    assert violated(fn -> run(context, %{admission_worktree_id: nil}) end) == "runs_writer_admission_check"
    assert run(context, %{access_mode: "readonly", admission_worktree_id: nil})
  end

  test "stop evidence pins its Run, and a claim has one NoLaunchStop", context do
    now = DateTime.utc_now()
    base = %{worktree_id: context.worktree_id, instance_id: context.instance_id}
    claim_id = Ecto.UUID.generate()

    no_launch = fn run_id ->
      insert!(
        "run_no_launch_stops",
        Map.merge(base, %{
          run_id: run_id,
          claim_id: claim_id,
          local_worktree_id: "local",
          ack_lock_version: 1,
          recorded_at: now
        })
      )
    end

    evidence = [
      {"run_stops_run_id_fkey",
       fn run_id ->
         insert!("run_stops", %{
           run_id: run_id,
           claim_id: claim_id,
           worktree_id: context.worktree_id,
           release_lock_version: 1,
           stop_proof: %{},
           proof_sha256: "p",
           accepted_at: now
         })
       end},
      {"run_no_launch_stops_run_id_fkey", no_launch},
      {"run_admin_stops_run_id_fkey",
       fn run_id ->
         insert!("run_admin_stops", Map.merge(base, %{run_id: run_id, revoke_epoch: 1, recorded_at: now}))
       end}
    ]

    for {constraint, record} <- evidence do
      run_id = run(context)
      record.(run_id)

      delete = fn -> Repo.query!("DELETE FROM runs WHERE id = $1", [Ecto.UUID.dump!(run_id)]) end
      assert violated(delete) == constraint
    end

    assert violated(fn -> no_launch.(run(context)) end) == "run_no_launch_stops_claim_id_index"
  end

  test "occupancy lookups are indexed and probe each stop table by its key" do
    %{rows: rows} =
      Repo.query!(
        "SELECT indexname FROM pg_indexes WHERE schemaname = 'public' AND tablename IN ('runs', 'worktree_claims')"
      )

    indexes = List.flatten(rows)

    for index <- ~w(runs_instance_id_index runs_writer_worktree_index worktree_claims_owner_run_id_index
                    worktree_claims_fenced_until_stop_of_run_id_index) do
      assert index in indexes
    end

    %{rows: [[view]]} = Repo.query!("SELECT pg_get_viewdef('protocol_unstopped_writer_runs'::regclass)")
    refute view =~ "protocol_run_resolutions"
    for table <- ~w(run_stops run_no_launch_stops run_admin_stops), do: assert(view =~ table)
  end

  test "the baseline has the stop evidence tables and no retired object" do
    assert %{rows: [["run_stops", "run_no_launch_stops", "run_admin_stops", nil, nil, 0]]} =
             Repo.query!("""
             SELECT to_regclass('run_stops')::text,
                    to_regclass('run_no_launch_stops')::text,
                    to_regclass('run_admin_stops')::text,
                    to_regclass('cutover_drain_state')::text,
                    to_regclass('run_stops_legacy')::text,
                    (SELECT count(*) FROM information_schema.columns
                      WHERE table_name = 'worktrees' AND column_name = 'registration_version')
             """)
  end
end
