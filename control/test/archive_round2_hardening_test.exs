defmodule SymmetryControl.ArchiveRound2HardeningTest do
  @moduledoc """
  Live PG 18.6 tests verifying Goal 0014B Round 2A Control & Contract fixes
  (P1-1..6, P1-9, P1-11, P1-12, P2-3..7, New P2).
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.Archive.Dreaming.SchedulerWorker
  alias SymmetryControl.Archive.Ingest
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Credentials
  alias SymmetryControl.Repo
  alias SymmetryControlWeb.Ingress

  setup do
    previous = Application.get_env(:symmetry_control, :dreaming)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(previous || [],
        min_sessions: 1,
        max_sessions: 40,
        daily_budget_microusd: 10_000_000,
        attempt_budget_microusd: 100_000,
        lease_seconds: 120,
        max_input_bytes: 192 * 1024,
        max_output_tokens: 8_000,
        max_response_bytes: 128 * 1024,
        adhoc_idle_minutes: 30,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75
      )
    )

    on_exit(fn ->
      if previous,
        do: Application.put_env(:symmetry_control, :dreaming, previous),
        else: Application.delete_env(:symmetry_control, :dreaming)
    end)

    user = SymmetryControl.AuthFixtures.user()
    {instance, token} = SymmetryControl.AuthFixtures.instance(user)
    team = Accounts.ensure_team!()
    project = project(team)
    repository = repository(project, "org/r2-#{System.unique_integer([:positive])}")
    {_recall, recall_token} = SymmetryControl.AuthFixtures.recall_token(user, instance)
    {_sess, raw_session} = SymmetryControl.AuthFixtures.session_token(user)
    {:ok, user_credential} = Accounts.authenticate_session(raw_session)
    {:ok, recall_credential} = Accounts.authenticate_recall(recall_token)

    %{
      user: user,
      instance: instance,
      token: token,
      team: team,
      project: project,
      repository: repository,
      recall_token: recall_token,
      recall_credential: recall_credential,
      user_credential: user_credential
    }
  end

  test "P1-1: bump (src 1 -> ctrl 2) followed by explicit src 2 allocates ctrl 3 without colliding", ctx do
    native = "p1-1-injective-#{System.unique_integer([:positive])}"

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "original")]}])
      )

    [s1] = r1["sessions"]
    [t1_a] = s1["turns"]
    assert t1_a["incarnation_seq"] == 1

    r2 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "rewritten")]}])
      )

    [s2] = r2["sessions"]
    [t1_b] = s2["turns"]
    assert t1_b["incarnation_seq"] == 2

    # Explicit source incarnation 2 MUST NOT reuse Control incarnation 2 (owned by src 1).
    r3 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(1, "rewritten", %{"incarnation_seq" => 2})]}
        ])
      )

    [s3] = r3["sessions"]
    [t1_c] = s3["turns"]
    assert t1_c["incarnation_seq"] == 3
    assert t1_c["turn_id"] != t1_b["turn_id"]
    assert s3["incarnation_seq"] == 3

    # Verify DB unique constraint on (session_id, control_incarnation_seq).
    assert_raise Postgrex.Error, fn ->
      Repo.query!(
        """
        INSERT INTO collected_session_incarnations (session_id, source_incarnation_seq, control_incarnation_seq)
        VALUES ($1::uuid, 99, 2)
        """,
        [Ecto.UUID.dump!(s1["session_id"])]
      )
    end
  end

  test "P1-2: ingest rejects requests missing batch_id at both Wire and Ingest boundaries", ctx do
    payload =
      ctx.instance
      |> body(ctx.repository, [%{"native_session_id" => "p1-2-no-batch", "turns" => [turn(1, "x")]}])
      |> Map.delete("batch_id")

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422

    assert {:error, :batch_id_required} = Ingest.ingest(instance_credential(ctx.token), payload)
  end

  test "P1-3: Ingress enforces 512 KiB limit on trailing-slash ingest path and accepts exact 512 KiB chunked body",
       ctx do
    oversized = :crypto.strong_rand_bytes(512 * 1024 + 1)

    conn_slash =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> put_req_header("content-encoding", "gzip")
      |> post("/api/v2/archive/ingest/", oversized)

    assert conn_slash.status == 413
    assert json_body(conn_slash)["error"] == "compressed_body_too_large"

    # Simulate Bandit's chunked adapter returning `{:more, exact_512_kib, conn}` followed by `{:ok, "", conn}`.
    exact_512 = :binary.copy(<<"A">>, 512 * 1024)

    defmodule ChunkedExactAdapter do
      @moduledoc false
      def read_req_body({data, false}, opts) do
        limit = Keyword.get(opts, :length, 512 * 1024)

        if byte_size(data) == limit do
          {:more, data, {<<>>, true}}
        else
          {:ok, data, {<<>>, true}}
        end
      end

      def read_req_body({rest, true}, _opts), do: {:ok, rest, {<<>>, true}}
      def send_resp(state, status, headers, body), do: {:ok, body, {state, status, headers}}
    end

    exact_conn =
      Ingress.call(
        %Plug.Conn{
          method: "POST",
          request_path: "/api/v2/archive/ingest/",
          path_info: ["api", "v2", "archive", "ingest"],
          adapter: {ChunkedExactAdapter, {exact_512, false}}
        },
        []
      )

    refute exact_conn.halted
    assert byte_size(exact_conn.assigns.raw_body) == 512 * 1024

    defmodule ChunkedPlusOneAdapter do
      @moduledoc false
      def read_req_body({first, extra, false}, _opts), do: {:more, first, {<<>>, extra, true}}
      def read_req_body({<<>>, extra, true}, _opts), do: {:ok, extra, {<<>>, <<>>, true}}
      def send_resp(state, status, headers, body), do: {:ok, body, {state, status, headers}}
    end

    over_conn =
      Ingress.call(
        %Plug.Conn{
          method: "POST",
          request_path: "/api/v2/archive/ingest",
          path_info: ["api", "v2", "archive", "ingest"],
          adapter: {ChunkedPlusOneAdapter, {exact_512, "B", false}}
        },
        []
      )

    assert over_conn.halted
    assert over_conn.status == 413
  end

  test "P1-4: SchedulerWorker schedules idle local_adhoc-only projects and nonterminal managed runs ignore body outcome",
       ctx do
    old_iso = DateTime.utc_now() |> DateTime.shift(hour: -1) |> DateTime.to_iso8601()

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-4-idle-adhoc",
          "origin" => "local_adhoc",
          "started_at" => old_iso,
          "last_activity_at" => old_iso,
          "turns" => [turn(1, "idle adhoc turn")]
        }
      ])
    )

    assert :ok = SchedulerWorker.perform(%Oban.Job{})

    enqueued =
      Repo.all(
        from j in Oban.Job,
          where: j.worker == "SymmetryControl.Archive.Dreaming.Worker"
      )

    assert Enum.any?(enqueued, &(&1.args["project_id"] == ctx.project.id))

    # Nonterminal managed run MUST NOT accept client-supplied terminal outcome.
    run_ctx = create_run_in_project(ctx.instance, ctx.project.id)

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-4-managed-spoof",
            "origin" => "symmetry_run",
            "run_id" => run_ctx.run_id,
            "outcome" => "succeeded",
            "turns" => [turn(1, "still running")]
          }
        ])
      )

    [sess] = resp["sessions"]
    assert Repo.get!(CollectedSession, sess["session_id"]).outcome == nil
  end

  test "P1-6: ReqModel rejects oversized final JSON before HTTP send and streams/halts oversized 500 responses",
       ctx do
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        model_url: "http://dream.local/v1",
        model_name: "very-long-model-name-that-pushes-payload-over-cap",
        model_pricing: %{
          "very-long-model-name-that-pushes-payload-over-cap" => %{
            input_microusd_per_token: 15,
            output_microusd_per_token: 75
          }
        },
        max_input_bytes: 200,
        max_response_bytes: 64,
        attempt_budget_microusd: 50_000,
        req_plug: fn conn ->
          send(self(), :http_called)
          Plug.Conn.send_resp(conn, 200, "{}")
        end
      )
    )

    oversized_prompt = %{
      "project_id" => ctx.project.id,
      "turns" => [%{"content_text" => String.duplicate("z", 180)}]
    }

    assert {:error, {:spend, 0, :input_budget_exceeded}} = ReqModel.propose(oversized_prompt)
    refute_received :http_called

    # Oversized non-2xx response must also be halted at stream boundary.
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        max_input_bytes: 64_000,
        max_response_bytes: 64,
        attempt_budget_microusd: 1_000_000,
        req_plug: fn conn ->
          Plug.Conn.send_resp(conn, 500, String.duplicate("E", 4096))
        end
      )
    )

    assert {:error, {:spend, booked_spend, :response_too_large}} =
             ReqModel.propose(%{"project_id" => ctx.project.id, "turns" => []})

    assert booked_spend >= 1_000_000

    # Zero-spend settled pre-dispatch abort must NOT consume daily budget.
    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p1-6-zero", "outcome" => "succeeded", "turns" => [turn(1, "fact")]}
      ])
    )

    before = Dreaming.budget_remaining(ctx.project.id)
    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-zero")
    assert Dreaming.budget_remaining(ctx.project.id) == before - claim.reserved_budget_microusd
    :ok = Dreaming.fail(claim.claim_id, claim.attempt_id, "w-zero", :quarantined_input, actual_spend_microusd: 0)
    assert Dreaming.budget_remaining(ctx.project.id) == before
  end

  test "P1-9: seeded_from_incarnation_seq translates conflict-bumped source incarnation to Control incarnation", ctx do
    src_native = "p1-9-src-bump-#{System.unique_integer([:positive])}"
    dst_native = "p1-9-dst-bump-#{System.unique_integer([:positive])}"

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => src_native, "harness_kind" => "claude_code", "turns" => [turn(1, "v1")]}
      ])
    )

    # Rewrite turn 1 under source incarnation 1 -> bumps source 1 to Control incarnation 2.
    src_r2 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => src_native, "harness_kind" => "claude_code", "turns" => [turn(1, "v2")]}
        ])
      )

    src_id = hd(src_r2["sessions"])["session_id"]
    assert hd(hd(src_r2["sessions"])["turns"])["incarnation_seq"] == 2

    dst_resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => dst_native,
            "harness_kind" => "codex",
            "seeded_from_session_id" => src_native,
            "seeded_from_harness_kind" => "claude_code",
            "seeded_from_incarnation_seq" => 1,
            "seeded_up_to_turn_seq" => 1,
            "turns" => [turn(1, "v2", %{"is_imported_seed" => true}), turn(2, "child work")]
          }
        ])
      )

    dst_stored = Repo.get!(CollectedSession, hd(dst_resp["sessions"])["session_id"])
    assert dst_stored.seeded_from_session_id == src_id
    assert dst_stored.seeded_from_incarnation_seq == 2
  end

  test "P1-11/P2-4/P2-5: MCP enforces full envelope byte cap, rejects huge IDs and out-of-range cursors, guarantees forward paging, and uses linear scan",
       ctx do
    long_files = Enum.map(1..30, &("very/long/directory/path/segment/#{&1}/" <> String.duplicate("f", 90) <> ".ex"))

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-11-r2",
            "turns" => [
              turn(1, String.duplicate("A", 8000), %{"files_touched" => long_files, "tool_name" => "special_tool_xyz"}),
              turn(2, "running processes and stemmed_match_only", %{"files_touched" => ["src/stem_target.ex"]})
            ]
          }
        ])
      )

    [sess] = resp["sessions"]
    [t1, _t2] = sess["turns"]

    # Reject oversized JSON-RPC id (>128 bytes).
    big_id_conn =
      rpc_with_id(ctx, String.duplicate("i", 200), "tools/call", %{
        "name" => "symmetry_search_turns",
        "arguments" => %{"query" => "running"}
      })

    assert json_body(big_id_conn)["error"]["code"] == -32_600

    # Reject max_bytes below minimum 512.
    small_cap =
      rpc_with_id(ctx, 1, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 256}
      })

    assert json_body(small_cap)["error"]["code"] == -32_602

    # Full encoded JSON-RPC envelope (including 100-byte id) MUST stay <= 512 bytes.
    tight_conn =
      rpc_with_id(ctx, String.duplicate("k", 100), "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 512}
      })

    assert tight_conn.status == 200
    assert byte_size(tight_conn.resp_body) <= 512

    # Reject out-of-int32 cursor with -32602 (never raises in SQL).
    bad_cursor =
      rpc_with_id(ctx, 2, "tools/call", %{
        "name" => "symmetry_search_turns",
        "arguments" => %{"query" => "running", "cursor" => "9999999999999999"}
      })

    assert json_body(bad_cursor)["error"]["code"] == -32_602

    # P2-5: oversized first search hit still advances cursor (`next_cursor` != "0").
    assert {:ok, page} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{
               "query" => "special_tool_xyz",
               "limit" => 10
             })

    assert length(page["turns"]) == 1
    assert page["next_cursor"] in [nil, "1"]

    # P2-5: FTS stem match ("run" matches "running") returns bounded head excerpt even without literal substring.
    assert {:ok, %{"turns" => [stem_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "run"})

    assert stem_hit["snippet"] =~ "running"

    # P2-4: linear scan handles alternation and wildcards without PCRE backtracking.
    assert {:ok, %{"turns" => [_]}} =
             Recall.execute(ctx.recall_credential, "symmetry_scan", %{
               "session_id" => sess["session_id"],
               "keyword_or_re2" => "nope|running.*stemmed"
             })
  end

  test "P1-12: commit supersedes replaced proposed revision, never revives archived notes, and postgres_fts excludes historical revisions",
       ctx do
    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p1-12-r2-1", "outcome" => "succeeded", "turns" => [turn(1, "old_unique_token_alpha")]}
      ])
    )

    {:ok, c1} = Dreaming.claim(ctx.project.id, owner: "w1")
    [t1] = c1.turns

    {:ok, res1} =
      Commit.commit(c1.claim_id, c1.attempt_id, "w1", %{
        "notes" => [
          %{
            "slug" => "evolving-note",
            "category" => "repo_gotcha",
            "title" => "V1",
            "summary_line" => "V1",
            "body_markdown" => "old_unique_token_alpha",
            "citations" => [%{"turn_id" => t1["turn_id"], "excerpt" => "old_unique_token_alpha"}]
          }
        ]
      })

    rev1_id = hd(res1["notes"])["revision_id"]
    note_id = hd(res1["notes"])["note_id"]

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p1-12-r2-2", "outcome" => "succeeded", "turns" => [turn(1, "new_unique_token_beta")]}
      ])
    )

    {:ok, c2} = Dreaming.claim(ctx.project.id, owner: "w2")
    [t2] = c2.turns

    {:ok, res2} =
      Commit.commit(c2.claim_id, c2.attempt_id, "w2", %{
        "notes" => [
          %{
            "slug" => "evolving-note",
            "category" => "repo_gotcha",
            "title" => "V2",
            "summary_line" => "V2",
            "body_markdown" => "new_unique_token_beta",
            "citations" => [%{"turn_id" => t2["turn_id"], "excerpt" => "new_unique_token_beta"}]
          }
        ]
      })

    rev2_id = hd(res2["notes"])["revision_id"]
    assert Repo.get!(MemoryRevision, rev1_id).disposition == "superseded"
    assert Repo.get!(MemoryRevision, rev2_id).disposition == "proposed"

    # Historical superseded revision must NOT surface in memory search.
    assert {:ok, %{"memories" => []}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_memories", %{"query" => "old_unique_token_alpha"})

    # Reject current revision -> archives note. Subsequent Dream proposal MUST NOT revive it.
    assert {:ok, %{"state" => "archived"}} = Lifecycle.reject(ctx.user_credential, rev2_id)

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p1-12-r2-3", "outcome" => "succeeded", "turns" => [turn(1, "revive_attempt_gamma")]}
      ])
    )

    {:ok, c3} = Dreaming.claim(ctx.project.id, owner: "w3")
    [t3] = c3.turns

    {:ok, res3} =
      Commit.commit(c3.claim_id, c3.attempt_id, "w3", %{
        "notes" => [
          %{
            "slug" => "evolving-note",
            "category" => "repo_gotcha",
            "title" => "V3",
            "summary_line" => "V3",
            "body_markdown" => "revive_attempt_gamma",
            "citations" => [%{"turn_id" => t3["turn_id"], "excerpt" => "revive_attempt_gamma"}]
          }
        ]
      })

    assert hd(res3["notes"])["state"] == "archived"
    assert Repo.get!(MemoryNote, note_id).state == "archived"

    assert {:ok, %{"memories" => []}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_memories", %{"query" => "revive_attempt_gamma"})
  end

  test "P2-3: near-cap structured_payload rejects cleanly via jsonb::text accounting and incarnation overflow returns 409",
       ctx do
    # Build an object whose compact Jason encoding is <= 16_384 bytes, but whose
    # PG `jsonb::text` (with `: ` and `, ` spaces) exceeds 16_384 bytes.
    entries = Map.new(1..1350, fn i -> {"k#{i}", i} end)
    compact_bytes = entries |> Jason.encode!() |> byte_size()
    assert compact_bytes < 16_384
    assert compact_bytes > 13_500

    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p2-3-jsonb", "turns" => [turn(1, "ok", %{"structured_payload" => entries})]}
      ])

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422
    assert json_body(conn)["error"] == "structured_payload_too_large"

    # Also ensure Wire.decode_ingest rejects directly.
    assert {:error, %{status: :unprocessable_entity, code: "structured_payload_too_large"}} =
             Wire.decode_ingest(Jason.encode!(payload), nil)

    # Max int32 incarnation bump returns clean 409 incarnation_overflow instead of PG error.
    max_int = 2_147_483_647
    native = "p2-3-overflow-#{System.unique_integer([:positive])}"

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => native, "turns" => [turn(1, "at max", %{"incarnation_seq" => max_int})]}
      ])
    )

    overflow_payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => native, "turns" => [turn(1, "conflicting at max", %{"incarnation_seq" => max_int})]}
      ])

    conn_overflow = post_gzip(ctx, overflow_payload, "/api/v2/archive/ingest")
    assert conn_overflow.status == 409
    assert json_body(conn_overflow)["error"] == "incarnation_overflow"
  end

  test "P2-6: credential rotation scopes strictly to overlapping run_session_segments", ctx do
    run1 = create_run_in_project(ctx.instance, ctx.project.id)
    run2 = create_run_in_project(ctx.instance, ctx.project.id)
    {:ok, enc} = SymmetryControl.Vault.Binary.dump("secret-val")

    cred1_name = "SEG_CRED_1_#{System.unique_integer([:positive])}"
    cred2_name = "SEG_CRED_2_#{System.unique_integer([:positive])}"

    Repo.insert_all("team_credentials", [
      %{
        team_id: Ecto.UUID.dump!(ctx.team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: cred1_name,
        kind: "OPENAI_API_KEY",
        ciphertext: enc
      },
      %{
        team_id: Ecto.UUID.dump!(ctx.team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: cred2_name,
        kind: "OPENAI_API_KEY",
        ciphertext: enc
      }
    ])

    inst_cred = instance_credential(ctx.token)

    assert {:ok, _} =
             Credentials.fetch(
               ctx.instance.id,
               cred1_name,
               %{"run_id" => run1.run_id, "claim_id" => run1.claim_id, "generation" => 1, "runtime_epoch" => 0},
               inst_cred
             )

    assert {:ok, _} =
             Credentials.fetch(
               ctx.instance.id,
               cred2_name,
               %{"run_id" => run2.run_id, "claim_id" => run2.claim_id, "generation" => 1, "runtime_epoch" => 0},
               inst_cred
             )

    native = "p2-6-shared-sess-#{System.unique_integer([:positive])}"

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => native,
            "origin" => "symmetry_run",
            "run_id" => run1.run_id,
            "turns" => [turn(1, "run1 turn")]
          }
        ])
      )

    r2 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => native,
            "origin" => "symmetry_run",
            "run_id" => run2.run_id,
            "turns" => [turn(2, "run2 turn")]
          }
        ])
      )

    t1_id = hd(hd(r1["sessions"])["turns"])["turn_id"]
    _t2_id = hd(hd(r2["sessions"])["turns"])["turn_id"]

    assert {:ok, res} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [t1_id]
             })

    assert res["rotation_flagged"] == true

    assert Repo.one!(
             from c in "team_credentials",
               where: c.team_id == ^Ecto.UUID.dump!(ctx.team.id) and c.name == ^cred1_name,
               select: c.rotation_required
           )

    # Unrelated run2 segment on the SAME session MUST NOT be rotated.
    refute Repo.one!(
             from c in "team_credentials",
               where: c.team_id == ^Ecto.UUID.dump!(ctx.team.id) and c.name == ^cred2_name,
               select: c.rotation_required
           )
  end

  test "P2-7: trusted member readonly_review run_token IS allowed to access team Recall", ctx do
    member_review_run =
      create_run_in_project(ctx.instance, ctx.project.id, kind: "readonly_review", access_mode: "readonly")

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> member_review_run.run_token)
      |> put_req_header("content-type", "application/json")
      |> post(
        "/mcp/symmetry?run_id=#{member_review_run.run_id}",
        Jason.encode!(%{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list", "params" => %{}})
      )

    assert conn.status == 200
    assert is_list(json_body(conn)["result"]["tools"])

    {:ok, run_cred} = Accounts.authenticate_run(member_review_run.run_id, member_review_run.run_token)
    assert Accounts.recall_allowed?(run_cred)
  end

  defp post_gzip(ctx, payload, path) do
    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.token)
    |> put_req_header("content-type", "application/json")
    |> put_req_header("content-encoding", "gzip")
    |> post(path, gzip(payload))
  end

  defp rpc_with_id(ctx, id, method, params) do
    body = %{"jsonrpc" => "2.0", "id" => id, "method" => method, "params" => params}

    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.recall_token)
    |> put_req_header("content-type", "application/json")
    |> post("/mcp/symmetry", Jason.encode!(body))
  end

  defp create_run_in_project(instance, project_id, opts \\ []) do
    kind = Keyword.get(opts, :kind, "chat_turn")
    access_mode = Keyword.get(opts, :access_mode, "writer")

    workroom =
      "workrooms"
      |> Repo.insert_all([%{project_id: Ecto.UUID.dump!(project_id)}], returning: [:id])
      |> elem(1)
      |> hd()

    request =
      "execution_requests"
      |> Repo.insert_all(
        [
          %{
            workroom_id: workroom.id,
            kind: kind,
            disposition: "wake",
            access_mode: access_mode,
            cause_event_seq: System.unique_integer([:positive]),
            epoch_id: 0
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    claim_id = Ecto.UUID.generate()
    run_token = Token.random("sym_run_", 32)
    expires_at = DateTime.shift(DateTime.utc_now(), minute: 5)

    run =
      "runs"
      |> Repo.insert_all(
        [
          %{
            execution_request_id: request.id,
            instance_id: Ecto.UUID.dump!(instance.id),
            generation: 1,
            claim_id: Ecto.UUID.dump!(claim_id),
            access_mode: access_mode,
            state: "running"
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.insert_all("leases", [
      %{
        run_id: run.id,
        claim_id: Ecto.UUID.dump!(claim_id),
        lease_token_sha256: Token.hash(run_token),
        runtime_epoch: 0,
        expires_at: expires_at
      }
    ])

    %{run_id: Ecto.UUID.load!(run.id), claim_id: claim_id, run_token: run_token}
  end
end
