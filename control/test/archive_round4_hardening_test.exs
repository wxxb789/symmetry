defmodule SymmetryControl.ArchiveRound4HardeningTest do
  @moduledoc """
  Live PG 18.6 tests verifying Goal 0014B Round 4 fixes:
  - P1-2: explicit `source_incarnation_seq` on every ACK turn in archive_ingest_response
  - P1-5: atomic `dispatching -> in_flight` admission state (both pre-admission
          revocation AND post-admission `quarantine_pending_abort`)
  - P1-6: exact final JSON payload reservation, local over-reservation rejection
          in ReqModel, `max(reported, recomputed)` settlement in Worker, and
          UTC-day spend retention across midnight rollover on `finished_at`/`dispatched_at`
  - P1-11: preserving `total_bytes` & `portal_path` in `symmetry_get_turn` (or
           bounded JSON-RPC `-32602` when too tight)
  - P2-3: `1e-20` JSONB float decimal-scale boundary (16,383 / 16,384 / 16,385 B)
          against live PG 18.6
  - P2-4: `^$` matches ONLY empty fields, never non-empty fields
  - P2-5: `shrink_row/2` shrinks `title`/`summary_line` for forward cursor
          progress + PG `ts_headline` stem-only span ("running" -> "runs") and
          `spans: []` + `matched_in` for metadata-only matches
  - P2-6: durable `quarantine_remediations` outbox recovery after simulated crash
          post-redaction (multi-session `[B, A]` concurrency tested in
          `archive_dreaming_concurrency_test.exs`)
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.Archive.Dreaming.Worker
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.QuarantineRemediationWorker
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.ScanGrammar
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Repo
  alias SymmetryControl.Vault.Binary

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
        worst_case_bytes_per_token: 1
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
    repository = repository(project, "org/r4-#{System.unique_integer([:positive])}")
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

  test "P1-2: ingest response emits explicit source_incarnation_seq on every turn and passes contract schema", ctx do
    native = "p1-2-r4-#{System.unique_integer([:positive])}"

    _ =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(1, "v1", %{"incarnation_seq" => 1})]}
        ])
      )

    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => native,
          "turns" => [
            turn(1, "v2", %{"incarnation_seq" => 1}),
            turn(1, "s2", %{"incarnation_seq" => 2})
          ]
        }
      ])

    conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")
    assert conn.status == 200
    assert {:ok, _} = SymmetryControl.Contracts.decode(:archive_ingest_response, conn.resp_body)

    [sess] = json_body(conn)["sessions"]
    [t1, t2] = sess["turns"]
    assert t1["source_incarnation_seq"] == 1
    assert t1["incarnation_seq"] == 3
    assert t2["source_incarnation_seq"] == 2
    assert t2["incarnation_seq"] == 2
    assert t1["incarnation_seq"] != t2["incarnation_seq"]
  end

  test "P1-5: atomic dispatching->in_flight admission handles BOTH pre-admission revoke and post-admission pending abort",
       ctx do
    test_pid = self()

    defmodule R4AdmissionModel do
      @moduledoc false
      @behaviour Model

      @impl true
      def propose(prompt) do
        pid = Application.fetch_env!(:symmetry_control, :r4_admission_pid)
        send(pid, {:model_called, prompt})
        [turn | _] = prompt["turns"]

        {:ok,
         %{
           "notes" => [
             %{
               "slug" => "should-never-publish",
               "category" => "repo_gotcha",
               "title" => "Aborted",
               "summary_line" => "Must not commit",
               "body_markdown" => "Aborted body",
               "citations" => [%{"turn_id" => turn["turn_id"], "excerpt" => turn["content_text"]}]
             }
           ],
           "usage" => %{"prompt_tokens" => 10, "completion_tokens" => 5},
           "usage_verified" => true
         }}
      end
    end

    Application.put_env(:symmetry_control, :r4_admission_pid, test_pid)

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :model, R4AdmissionModel)
    )

    on_exit(fn -> Application.delete_env(:symmetry_control, :r4_admission_pid) end)

    # Case A: Quarantine commits BEFORE atomic `dispatching -> in_flight`:
    # attempt transitions to `revoked` and model adapter is NEVER invoked.
    r_pre =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-pre-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "pre admission quarantine")]
          }
        ])
      )

    [t_pre] = hd(r_pre["sessions"])["turns"]
    h_pre = "r4-pre-admit-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      h_pre,
      [:symmetry_control, :archive, :dreaming, :before_egress],
      fn _ev, _meas, meta, _cfg ->
        {:ok, _} =
          Quarantine.quarantine(ctx.user_credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t_pre["turn_id"]]
          })

        attempt = Repo.get!(DreamClaimAttempt, meta.claim_attempt_id)
        send(test_pid, {:pre_state_after_quarantine, attempt.dispatch_state, attempt.admitted_at})
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(h_pre) end)

    assert :ok = Worker.perform(%Oban.Job{id: 1001, args: %{"project_id" => ctx.project.id}})
    assert_received {:pre_state_after_quarantine, "revoked", nil}
    refute_received {:model_called, _}
    :telemetry.detach(h_pre)

    # Case B: Quarantine commits AFTER atomic `dispatching -> in_flight`:
    # attempt has `admitted_at != nil`, Quarantine marks `quarantine_pending_abort`
    # (NOT `revoked`), and Commit unconditionally rejects publishing any revision!
    r_post =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-post-#{System.unique_integer([:positive])}",
            "outcome" => "succeeded",
            "turns" => [turn(1, "post admission quarantine")]
          }
        ])
      )

    [t_post] = hd(r_post["sessions"])["turns"]
    h_post = "r4-post-admit-#{System.unique_integer([:positive])}"

    :telemetry.attach(
      h_post,
      [:symmetry_control, :archive, :dreaming, :after_admission],
      fn _ev, _meas, meta, _cfg ->
        admitted = Repo.get!(DreamClaimAttempt, meta.claim_attempt_id)
        send(test_pid, {:state_at_admission, admitted.dispatch_state, admitted.admitted_at})

        {:ok, _} =
          Quarantine.quarantine(ctx.user_credential, %{
            "schema_version" => "symmetry.v2.archive_quarantine_request",
            "turn_ids" => [t_post["turn_id"]]
          })

        after_q = Repo.get!(DreamClaimAttempt, meta.claim_attempt_id)
        send(test_pid, {:post_state_after_quarantine, after_q.dispatch_state})
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(h_post) end)

    assert :ok = Worker.perform(%Oban.Job{id: 1002, args: %{"project_id" => ctx.project.id}})
    assert_received {:state_at_admission, "in_flight", admitted_at}
    assert admitted_at
    assert_received {:post_state_after_quarantine, "quarantine_pending_abort"}
    assert_received {:model_called, _}

    # Verify ZERO memory notes/revisions were published from the aborted in_flight call!
    assert Repo.aggregate(from(n in MemoryNote, where: n.project_id == ^ctx.project.id), :count) == 0
  end

  test "P1-6: exact payload reservation, local over-reservation rejection, max(reported, recomputed) spend, and UTC rollover",
       ctx do
    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-6-r4-#{System.unique_integer([:positive])}",
          "outcome" => "succeeded",
          "turns" => [turn(1, "budget precision check")]
        }
      ])
    )

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        attempt_budget_microusd: 1_000,
        daily_budget_microusd: 5_000_000,
        max_output_tokens: 1_000,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75,
        worst_case_bytes_per_token: 1,
        model_url: "http://dream.local/v1",
        req_plug: fn conn ->
          Plug.Conn.send_resp(conn, 500, "should not be called")
        end
      )
    )

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-r4-p16")
    assert claim.prompt["max_completion_tokens"] == 1_000

    assert claim.reserved_budget_microusd >=
             Dreaming.worst_case_attempt_microusd(byte_size(Jason.encode!(claim.prompt)), 1_000)

    # ReqModel MUST reject locally with zero spend if final payload exceeds max_cost_microusd!
    under_reserved = Map.put(claim.prompt, "max_cost_microusd", 10)
    assert {:error, {:spend, 0, :cost_limit_exceeded}} = ReqModel.propose(under_reserved)

    # Worker MUST settle max(reported_charge, recomputed_token_cost) when provider reports higher charge!
    defmodule HigherChargeModel do
      @moduledoc false
      @behaviour Model

      @impl true
      def propose(_prompt) do
        # Verified token cost: 10*15 + 10*75 = 900, but provider reports higher actual_spend_microusd: 45_000.
        {:ok,
         %{
           "notes" => [],
           "usage" => %{"prompt_tokens" => 10, "completion_tokens" => 10},
           "usage_verified" => true,
           "actual_spend_microusd" => 45_000
         }}
      end
    end

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.put(Application.get_env(:symmetry_control, :dreaming), :model, HigherChargeModel)
    )

    # Settle this attempt manually after backdating started_at to yesterday:
    # because `finished_at` (and `dispatched_at`) is TODAY UTC, today's daily budget MUST retain 45_000!
    yesterday = DateTime.shift(DateTime.utc_now(), day: -1)
    Dreaming.fail(claim.claim_id, claim.attempt_id, claim.owner, :manual_close, actual_spend_microusd: 45_000)

    Repo.update_all(
      from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^claim.attempt_id),
      set: [started_at: yesterday]
    )

    assert Dreaming.budget_remaining(ctx.project.id) == 5_000_000 - 45_000

    # Also prove Worker settles 45_000 (not 900) end-to-end.
    assert :ok = Worker.perform(%Oban.Job{id: 1006, args: %{"project_id" => ctx.project.id}})

    latest_attempt =
      Repo.one!(
        from a in DreamClaimAttempt,
          where: a.claim_attempt_id != ^claim.attempt_id,
          order_by: [desc: a.started_at],
          limit: 1
      )

    assert latest_attempt.actual_spend_microusd == 45_000
  end

  test "P1-11: symmetry_get_turn preserves total_bytes and portal_path or returns bounded -32602", ctx do
    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "p1-11-r4-prov", "turns" => [turn(1, String.duplicate("x", 2_000))]}
        ])
      )

    [t1] = hd(resp["sessions"])["turns"]

    # Standard tight budget (640B) MUST succeed with total_bytes AND portal_path intact.
    ok_conn =
      rpc_with_id(ctx, 41, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 640}
      })

    assert ok_conn.status == 200
    assert byte_size(ok_conn.resp_body) <= 640
    [got] = json_body(ok_conn)["result"]["structuredContent"]["turns"]
    assert got["total_bytes"] == 2_000
    assert is_binary(got["portal_path"]) and String.contains?(got["portal_path"], "#turn-1")

    # Impossibly tight budget (120B id + 512B cap) MUST return -32602 rather than stripping total_bytes/portal_path!
    tight_conn =
      rpc_with_id(ctx, String.duplicate("z", 120), "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 512}
      })

    tight_body = json_body(tight_conn)
    assert tight_body["error"]["code"] == -32_602
  end

  test "P2-3: live PG 18.6 boundary test for 1e-20 jsonb::text fractional trailing zero at 16,383 / 16,384 / 16,385 bytes",
       ctx do
    %{rows: [[pg_text, pg_len]]} =
      Repo.query!("SELECT ($1::jsonb)::text, octet_length(($1::jsonb)::text)", [%{"n" => 1.0e-20}])

    assert pg_text == ~s({"n": 0.000000000000000000010})
    assert pg_len == 30

    # `{"n": 0.000000000000000000010, "p": "<pad>"}` has fixed overhead = 39 bytes.
    for {target, expect_ok?} <- [{16_383, true}, {16_384, true}, {16_385, false}] do
      pad = String.duplicate("a", target - 39)
      sp = %{"n" => 1.0e-20, "p" => pad}

      %{rows: [[actual_pg_len]]} = Repo.query!("SELECT octet_length(($1::jsonb)::text)", [sp])
      assert actual_pg_len == target

      payload =
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p2-3-r4-#{target}-#{System.unique_integer([:positive])}",
            "turns" => [turn(1, "boundary #{target}", %{"structured_payload" => sp})]
          }
        ])

      wire_res = Wire.decode_ingest(Jason.encode!(payload), nil)
      conn = post_gzip(ctx, payload, "/api/v2/archive/ingest")

      if expect_ok? do
        assert {:ok, _} = wire_res
        assert conn.status == 200
      else
        assert {:error, %{status: :unprocessable_entity, code: "structured_payload_too_large"}} = wire_res
        assert conn.status == 422
        assert json_body(conn)["error"] == "structured_payload_too_large"
      end
    end
  end

  test "P2-4: ScanGrammar ^$ matches ONLY empty fields, never non-empty fields", ctx do
    assert {:ok, empty_only} = ScanGrammar.compile("^$")
    assert empty_only.("", "")
    assert empty_only.("", "bash")
    assert empty_only.("non-empty", "")
    refute empty_only.("non-empty content", "non-empty tool")

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p2-4-empty-#{System.unique_integer([:positive])}",
            "turns" => [
              turn(1, "both fields populated", %{"tool_name" => "read"}),
              turn(2, "", %{"tool_name" => nil})
            ]
          }
        ])
      )

    [sess] = resp["sessions"]

    conn =
      rpc_with_id(ctx, 24, "tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{"session_id" => sess["session_id"], "keyword_or_re2" => "^$"}
      })

    assert conn.status == 200
    hits = json_body(conn)["result"]["structuredContent"]["turns"]
    assert Enum.map(hits, & &1["turn_seq"]) == [2]
  end

  test "P2-5: recall shrink_row shrinks title/summary_line (no cursor stall) and PG ts_headline emits real stem spans",
       ctx do
    escaped_title = String.duplicate(~s("), 110) <> " needle"
    escaped_summary = String.duplicate(~s(\\), 185) <> " needle"
    note_id = Ecto.UUID.generate()
    rev_id = Ecto.UUID.generate()
    now = DateTime.truncate(DateTime.utc_now(), :microsecond)

    Repo.insert_all(MemoryNote, [
      %{
        id: note_id,
        project_id: ctx.project.id,
        slug: "p2-5-escaped-memory",
        category: "repo_gotcha",
        state: "active",
        lock_version: 1,
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert_all(MemoryRevision, [
      %{
        id: rev_id,
        note_id: note_id,
        project_id: ctx.project.id,
        revision: 1,
        title: String.slice(escaped_title, 0, 120),
        summary_line: String.slice(escaped_summary, 0, 200),
        body_markdown: "needle body " <> String.duplicate("x", 400),
        authored_by_kind: "human",
        authored_by_user_id: ctx.user.id,
        human_verified: true,
        is_quarantined: false,
        disposition: "approved",
        inserted_at: now
      }
    ])

    Repo.update_all(from(n in MemoryNote, where: n.id == ^note_id), set: [current_revision_id: rev_id])

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p2-5-stem-#{System.unique_integer([:positive])}",
          "turns" => [
            turn(1, "unrelated opening preamble before the background scheduler runs cleanly at night"),
            turn(2, "unrelated body text", %{"tool_name" => "only_metadata_needle"})
          ]
        }
      ])
    )

    assert {:ok, recall_res} =
             Recall.execute(
               ctx.recall_credential,
               "symmetry_recall",
               %{"query" => "needle"},
               envelope_reserve: 1_900
             )

    assert length(recall_res["memories"]) >= 1
    assert recall_res["next_cursor"] != "m:0,t:0"

    # Stem-only match: query "running" against content containing "runs" (no "runn" substring!).
    assert {:ok, %{"turns" => [stem_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "running"})

    assert stem_hit["matched_in"] == "content_text"
    assert [[s_start, s_stop] | _] = stem_hit["spans"]
    highlighted = String.slice(stem_hit["snippet"], s_start, s_stop - s_start)
    assert String.downcase(highlighted) == "runs"
    refute s_start == 0 and s_stop == 16

    # Metadata-only match: spans MUST be [] (never fabricated over content) with matched_in = "tool_name".
    assert {:ok, %{"turns" => [meta_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "only_metadata_needle"})

    assert meta_hit["spans"] == []
    assert meta_hit["matched_in"] == "tool_name"
  end

  test "P2-6: durable quarantine remediation survives simulated post-redaction crash", ctx do
    {:ok, enc} = Binary.dump("crash-recovery-secret")
    cred_name = "CRASH_RECOVER_CRED_#{System.unique_integer([:positive])}"

    [cred] =
      "team_credentials"
      |> Repo.insert_all(
        [
          %{
            team_id: Ecto.UUID.dump!(ctx.team.id),
            project_id: Ecto.UUID.dump!(ctx.project.id),
            name: cred_name,
            kind: "OPENAI_API_KEY",
            ciphertext: enc
          }
        ],
        returning: [:id]
      )
      |> elem(1)

    r_cred =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "p2-6-crash-#{System.unique_integer([:positive])}", "turns" => [turn(1, "leaked")]}
        ])
      )

    [t_cred] = hd(r_cred["sessions"])["turns"]

    # Insert a pending remediation row as if core redaction committed and crashed right before post-commit apply.
    rem_id = Ecto.UUID.generate()

    Repo.query!(
      """
      INSERT INTO quarantine_remediations (id, team_id, affected_project_ids, turn_ids, credential_ids, status, inserted_at)
      VALUES ($1::uuid, $2::uuid, $3::uuid[], $4::uuid[], $5::uuid[], 'pending', now())
      """,
      [
        Ecto.UUID.dump!(rem_id),
        Ecto.UUID.dump!(ctx.team.id),
        [Ecto.UUID.dump!(ctx.project.id)],
        [Ecto.UUID.dump!(t_cred["turn_id"])],
        [cred.id]
      ]
    )

    assert :ok = QuarantineRemediationWorker.perform(%Oban.Job{args: %{"remediation_id" => rem_id}})

    %{rows: [[rotation_required]]} =
      Repo.query!("SELECT rotation_required FROM team_credentials WHERE id = $1::uuid", [cred.id])

    assert rotation_required == true

    %{rows: [[rem_status]]} =
      Repo.query!("SELECT status FROM quarantine_remediations WHERE id = $1::uuid", [Ecto.UUID.dump!(rem_id)])

    assert rem_status == "completed"

    # Re-running worker is idempotent.
    assert :ok = QuarantineRemediationWorker.perform(%Oban.Job{args: %{"remediation_id" => rem_id}})

    # Also confirm normal Quarantine.quarantine persists and completes a durable remediation row.
    assert {:ok, %{"rotation_flagged" => true}} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [t_cred["turn_id"]],
               "credential_names" => [cred_name]
             })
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
