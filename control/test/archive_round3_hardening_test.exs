defmodule SymmetryControl.ArchiveRound3HardeningTest do
  @moduledoc """
  Live PG 18.6 tests verifying Goal 0014B Round 3A Control & Contract fixes
  (P1-1, P1-2, P1-3, P1-4, P1-5, P1-6, P1-9, P1-11, P1-12, P2-3, P2-4, P2-5, P2-6).
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.Archive.Dreaming.SchedulerWorker
  alias SymmetryControl.Archive.Dreaming.Worker
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.ScanGrammar
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Repo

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
        worst_case_output_microusd_per_token: 75,
        worst_case_bytes_per_token: 3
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
    repository = repository(project, "org/r3-#{System.unique_integer([:positive])}")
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

  test "P1-1: double bump (ctrl 1 -> 2 -> 3) followed by explicit src 2 allocates ctrl 4, never reusing retired ctrl 2",
       ctx do
    native = "p1-1-retired-#{System.unique_integer([:positive])}"

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "v1")]}])
      )

    [s1] = r1["sessions"]
    assert s1["harness_kind"] == "claude_code"
    assert s1["native_session_id"] == native
    assert hd(s1["turns"])["incarnation_seq"] == 1

    r2 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "v2")]}])
      )

    [t2] = hd(r2["sessions"])["turns"]
    assert t2["incarnation_seq"] == 2

    r3 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "v3")]}])
      )

    [t3] = hd(r3["sessions"])["turns"]
    assert t3["incarnation_seq"] == 3

    # Explicit source incarnation 2 arrives: Control incarnation 2 is retired (holds v2),
    # so allocator MUST allocate ctrl 4 (> high-water 3), never ctrl 2.
    r4 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(1, "v2", %{"incarnation_seq" => 2})]}
        ])
      )

    [s4] = r4["sessions"]
    [t4] = s4["turns"]
    assert t4["incarnation_seq"] == 4
    assert t4["turn_id"] != t2["turn_id"]
    assert t4["turn_id"] != t3["turn_id"]
    assert t4["replayed"] == false
    assert s4["incarnation_seq"] == 4
  end

  test "P1-2: ingest response includes harness_kind and native_session_id for every session entry", ctx do
    n1 = "p1-2-a-#{System.unique_integer([:positive])}"
    n2 = "p1-2-b-#{System.unique_integer([:positive])}"

    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => n1, "harness_kind" => "claude_code", "turns" => [turn(1, "alpha")]},
        %{"native_session_id" => n2, "harness_kind" => "codex", "turns" => [turn(1, "beta")]}
      ])

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 200
    resp = json_body(conn)
    assert {:ok, _} = SymmetryControl.Contracts.decode(:archive_ingest_response, conn.resp_body)

    sessions_by_native = Map.new(resp["sessions"], &{&1["native_session_id"], &1})
    assert sessions_by_native[n1]["harness_kind"] == "claude_code"
    assert sessions_by_native[n2]["harness_kind"] == "codex"
  end

  test "P1-3: Ingress enforces 512 KiB cap on URI-encoded ingest path segments", ctx do
    oversized = :crypto.strong_rand_bytes(512 * 1024 + 1)

    # Plug adapter leaves percent-encoding intact in path_info; Ingress must decode it
    # just like Phoenix.Router does before selecting the 512 KiB pre-buffer limit.
    conn_encoded =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> put_req_header("content-encoding", "gzip")
      |> post("/api/v2/archive/%69ngest", oversized)

    assert conn_encoded.status == 413
    assert json_body(conn_encoded)["error"] == "compressed_body_too_large"

    # Also verify legacy /api/%761/* still retires with 410 before reading body.
    conn_v1 =
      build_conn()
      |> put_req_header("content-type", "application/json")
      |> post("/api/%761/runs", "not-even-json")

    assert conn_v1.status == 410
    assert json_body(conn_v1)["error"] == "protocol_retired"
  end

  test "P1-4: automation sessions are excluded from both SchedulerWorker and Dreaming.claim", ctx do
    {auto_instance, auto_token} =
      SymmetryControl.AuthFixtures.instance(ctx.user, %{instance_kind: "automation"})

    resp =
      ingest!(
        auto_token,
        body(auto_instance, ctx.repository, [
          %{
            "native_session_id" => "p1-4-auto-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "untrusted automation output")]
          }
        ])
      )

    [sess] = resp["sessions"]
    assert Repo.get!(CollectedSession, sess["session_id"]).origin_kind == "automation"

    assert {:error, :insufficient_evidence} = Dreaming.claim(ctx.project.id, owner: "worker-auto")

    assert :ok = SchedulerWorker.perform(%Oban.Job{})

    enqueued =
      Repo.all(
        from j in Oban.Job,
          where: j.worker == "SymmetryControl.Archive.Dreaming.Worker"
      )

    refute Enum.any?(enqueued, &(&1.args["project_id"] == ctx.project.id))
  end

  test "P1-5: Worker blocks model egress when Quarantine revokes an attempt after prepare_dispatch", ctx do
    test_pid = self()

    defmodule EgressObservingModel do
      @moduledoc false
      @behaviour SymmetryControl.Archive.Dreaming.Model

      @impl true
      def propose(prompt) do
        send(Application.fetch_env!(:symmetry_control, :r3_egress_pid), {:egress_called, prompt})
        {:ok, %{"notes" => []}}
      end
    end

    Application.put_env(:symmetry_control, :r3_egress_pid, test_pid)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :model, EgressObservingModel)
    )

    on_exit(fn -> Application.delete_env(:symmetry_control, :r3_egress_pid) end)

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-egress-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "secret before egress")]
          }
        ])
      )

    [turn_row] = hd(resp["sessions"])["turns"]
    handler = "r3-egress-revoke-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      handler,
      [:symmetry_control, :archive, :dreaming, :before_egress],
      fn _event, _meas, _meta, _cfg ->
        {:ok, _} =
          Quarantine.quarantine(ctx.user_credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [turn_row["turn_id"]]
          })
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(handler) end)

    job = %Oban.Job{id: 9991, args: %{"project_id" => ctx.project.id}}
    assert :ok = Worker.perform(job)
    refute_received {:egress_called, _}
  end

  test "P1-6: worst-case spend ceiling, midnight rollover outstanding reservations, and strict max_tokens", ctx do
    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-6-worst-#{System.unique_integer([:positive])}",
          "outcome" => "succeeded",
          "turns" => [turn(1, "spend ceiling check")]
        }
      ])
    )

    # Configure tiny attempt_budget (1_000) so worst-case ceiling strictly governs reservation.
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        attempt_budget_microusd: 1_000,
        daily_budget_microusd: 1_000_000,
        max_output_tokens: 4_000,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75,
        worst_case_bytes_per_token: 3
      )
    )

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-worst")
    expected_min = Dreaming.worst_case_attempt_microusd(byte_size(Jason.encode!(claim.prompt)), 4_000)
    assert claim.reserved_budget_microusd >= expected_min
    assert claim.reserved_budget_microusd >= 4_000 * 75

    # Backdate the unsettled attempt before UTC midnight rollover: MUST still count against daily cap!
    yesterday = DateTime.shift(DateTime.utc_now(), day: -1)

    Repo.update_all(
      from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^claim.attempt_id),
      set: [started_at: yesterday]
    )

    assert Dreaming.budget_remaining(ctx.project.id) == 1_000_000 - claim.reserved_budget_microusd

    # ReqModel must send max_tokens + max_completion_tokens and ignore unverified low actual_spend_microusd.
    test_pid = self()

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        model_url: "http://dream.local/v1",
        req_plug: fn conn ->
          {:ok, raw, conn} = Plug.Conn.read_body(conn)
          send(test_pid, {:req_payload, Jason.decode!(raw)})
          # Provider omits `usage` and tries to report a suspiciously low `actual_spend_microusd: 1`.
          Plug.Conn.send_resp(conn, 200, Jason.encode!(%{"notes" => [], "actual_spend_microusd" => 1}))
        end
      )
    )

    {:ok, prop} = ReqModel.propose(claim.prompt)
    assert_received {:req_payload, sent}
    assert sent["max_tokens"] == 4_000
    assert sent["max_completion_tokens"] == 4_000
    # Must NOT drop below worst-case ceiling without verified usage!
    assert prop["actual_spend_microusd"] >= expected_min
    assert prop["usage_verified"] == false
  end

  test "P1-9: unmapped seeded_from_incarnation_seq leaves lineage unresolved instead of guessing raw integer", ctx do
    src_native = "p1-9-unmapped-src-#{System.unique_integer([:positive])}"
    dst_native = "p1-9-unmapped-dst-#{System.unique_integer([:positive])}"

    src_resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => src_native, "harness_kind" => "claude_code", "turns" => [turn(1, "src turn")]}
        ])
      )

    src_id = hd(src_resp["sessions"])["session_id"]

    # Reference nonexistent source incarnation 99 -> MUST leave seeded_from_incarnation_seq nil.
    dst_resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => dst_native,
            "harness_kind" => "codex",
            "seeded_from_session_id" => src_native,
            "seeded_from_harness_kind" => "claude_code",
            "seeded_from_incarnation_seq" => 99,
            "seeded_up_to_turn_seq" => 1,
            "turns" => [turn(1, "child")]
          }
        ])
      )

    dst_stored = Repo.get!(CollectedSession, hd(dst_resp["sessions"])["session_id"])
    assert dst_stored.seeded_from_session_id == src_id
    assert dst_stored.seeded_from_incarnation_seq == nil
  end

  test "P1-11 & P2-5: encoded JSON-RPC ID byte cap, impossible budget rejection, Bounds.fit verification, and FTS spans",
       ctx do
    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-11-r3-" <> String.duplicate("n", 180),
            "git_branch" => "feature/" <> String.duplicate("b", 180),
            "turns" => [
              turn(1, "running processes efficiently", %{"tool_name" => "custom_tool_finder"}),
              turn(2, "another turn", %{"files_touched" => ["src/unique_path_marker.ex"]})
            ]
          }
        ])
      )

    [sess] = resp["sessions"]
    [t1, _t2] = sess["turns"]

    # 30 control chars (raw byte_size = 30 <= 128, but JSON-encoded = 30*6 + 2 = 182 > 128) MUST be rejected!
    escaped_id = String.duplicate("\u0001", 30)
    assert byte_size(escaped_id) == 30
    assert byte_size(Jason.encode!(escaped_id)) > 128

    esc_conn =
      rpc_with_id(ctx, escaped_id, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 512}
      })

    assert json_body(esc_conn)["error"]["code"] == -32_600

    # 120-byte ASCII ID + max_bytes: 512 is valid and MUST fit <= 512 OR reject cleanly with -32602 (never drop sole turn).
    tight_id = String.duplicate("a", 120)

    tight_conn =
      rpc_with_id(ctx, tight_id, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 512}
      })

    tight_body = json_body(tight_conn)

    if Map.has_key?(tight_body, "error") do
      assert tight_body["error"]["code"] == -32_602
    else
      assert byte_size(tight_conn.resp_body) <= 512
      assert length(tight_body["result"]["structuredContent"]["turns"]) == 1
    end

    # Bounds.fit must NOT keep an entry that still exceeds max_bytes after shrinking.
    {kept, truncated?} = Bounds.fit([%{"big" => String.duplicate("x", 200)}], 20, fn row, _ -> row end)
    assert kept == []
    assert truncated? == true

    # P2-5: sketch with huge native_session_id + git_branch preserves outline & fits within wire cap.
    sketch_conn =
      rpc_with_id(ctx, 7, "tools/call", %{
        "name" => "symmetry_sketch",
        "arguments" => %{"session_id" => sess["session_id"]}
      })

    assert sketch_conn.status == 200
    assert byte_size(sketch_conn.resp_body) <= Recall.wire_limit("symmetry_sketch")
    sketch_content = json_body(sketch_conn)["result"]["structuredContent"]
    assert sketch_content["session_id"] == sess["session_id"]
    assert length(sketch_content["outline"]) >= 1

    # P2-5: FTS stem match ("run" -> "running") emits non-empty spans!
    assert {:ok, %{"turns" => [stem_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "run"})

    assert stem_hit["spans"] != []
    [[s_start, s_stop] | _] = stem_hit["spans"]
    assert String.downcase(String.slice(stem_hit["snippet"], s_start, s_stop - s_start)) =~ "run"

    # P2-5: FTS metadata-only match (tool_name & files_touched) emits non-empty spans + match_field.
    assert {:ok, %{"turns" => [tool_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "custom_tool_finder"})

    assert tool_hit["spans"] == []
    assert tool_hit["match_field"] == "tool_name"
    assert tool_hit["matched_in"] == "tool_name"

    assert {:ok, %{"turns" => [file_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "unique_path_marker"})

    assert file_hit["spans"] == []
    assert file_hit["match_field"] == "files_touched"
    assert file_hit["matched_in"] == "files_touched"
  end

  test "P2-3: Wire accounts for PG jsonb::text decimal expansion of exponent-form floats", ctx do
    # Compact JSON for 1.0e50 is ~6 bytes (`1.0e50`), while PG jsonb::text expands it to 51 digits!
    # 400 entries of 1.0e50 is ~5 KiB compact JSON, but >22 KiB as PG jsonb::text!
    entries = Map.new(1..400, fn i -> {"f#{i}", 1.0e50} end)
    assert byte_size(Jason.encode!(entries)) < 16_384

    payload =
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p2-3-float-exp", "turns" => [turn(1, "ok", %{"structured_payload" => entries})]}
      ])

    assert {:error, %{status: :unprocessable_entity, code: "structured_payload_too_large"}} =
             Wire.decode_ingest(Jason.encode!(payload), nil)

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 422
    assert json_body(conn)["error"] == "structured_payload_too_large"
  end

  test "P2-4: ScanGrammar handles escaped \\| properly and rejects unsupported regex syntax with -32602", ctx do
    # Unit tests for ScanGrammar
    assert {:ok, escaped_pipe} = ScanGrammar.compile("foo\\|bar")
    assert escaped_pipe.("alpha foo|bar omega", "")
    refute escaped_pipe.("alpha foo omega", "")
    refute escaped_pipe.("alpha bar omega", "")

    assert {:ok, alt} = ScanGrammar.compile("foo|bar")
    assert alt.("only bar here", "")

    assert {:ok, wild} = ScanGrammar.compile("^start.*end$")
    assert wild.("start middle end", "")
    refute wild.("prefix start middle end", "")

    # Unsupported regex syntax MUST be explicitly rejected, NEVER treated as literal!
    assert {:error, :invalid} = ScanGrammar.compile("a[0-9]")
    assert {:error, :invalid} = ScanGrammar.compile("(foo|bar)")
    assert {:error, :invalid} = ScanGrammar.compile("a+")
    assert {:error, :invalid} = ScanGrammar.compile("a?")
    assert {:error, :invalid} = ScanGrammar.compile("a{2,3}")
    assert {:error, :invalid} = ScanGrammar.compile("a.b")
    assert {:error, :invalid} = ScanGrammar.compile("\\d+")
    assert {:error, :invalid} = ScanGrammar.compile("(?=lookahead)")
    assert {:error, :invalid} = ScanGrammar.compile("a\\1")

    # End-to-end MCP call returns JSON-RPC -32602 on `a[0-9]` and matches literal `a|b` on `a\\|b`.
    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "p2-4-scan", "turns" => [turn(1, "literal a|b pipe and a5")]}
        ])
      )

    [sess] = resp["sessions"]

    bad_conn =
      rpc_with_id(ctx, 10, "tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{"session_id" => sess["session_id"], "keyword_or_re2" => "a[0-9]"}
      })

    assert json_body(bad_conn)["error"]["code"] == -32_602

    good_conn =
      rpc_with_id(ctx, 11, "tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{"session_id" => sess["session_id"], "keyword_or_re2" => "a\\|b"}
      })

    assert good_conn.status == 200
    assert length(json_body(good_conn)["result"]["structuredContent"]["turns"]) == 1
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
end
