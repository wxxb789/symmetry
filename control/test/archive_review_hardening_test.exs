defmodule SymmetryControl.ArchiveReviewHardeningTest do
  @moduledoc """
  PG 18.6 integration tests verifying Goal 0014B Round 1A quarantine, ingest,
  wire gzip, Dreaming, and retention hardening (P0-2, P1-1..7).
  """

  use SymmetryControl.ConnCase, async: false

  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.ReqModel
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Archive.Retention
  alias SymmetryControl.Archive.Wire
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs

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
        adhoc_idle_minutes: 30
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
    repository = repository(project, "org/harden-#{System.unique_integer([:positive])}")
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

  test "P0-2: quarantine clears room_events payload in place and retention hard-delete never re-exposes it", ctx do
    old_time = DateTime.utc_now() |> DateTime.shift(day: -400) |> DateTime.to_iso8601()

    response =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p0-2-room",
            "turns" => [turn(1, "TOP_SECRET_ROOM_CANARY", %{"occurred_at" => old_time})]
          }
        ])
      )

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
        payload: %{"text" => "TOP_SECRET_ROOM_CANARY"},
        archive_turn_id: Ecto.UUID.dump!(stored_turn["turn_id"]),
        archive_session_id: Ecto.UUID.dump!(session["session_id"]),
        archive_incarnation_seq: 1,
        archive_turn_seq: 1
      },
      %{
        workroom_id: Ecto.UUID.dump!(workroom_id),
        seq: 2,
        kind: "chat_message",
        author_kind: "user",
        payload: %{"text" => "safe room message"}
      }
    ])

    assert {:ok, _} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [stored_turn["turn_id"]],
               "reason" => "secret leak do not copy to room"
             })

    %{rows: [[kind1, quarantined1, payload1]]} =
      Repo.query!(
        "SELECT kind, is_quarantined, payload FROM room_events WHERE workroom_id = $1::uuid AND seq = 1",
        [Ecto.UUID.dump!(workroom_id)]
      )

    assert kind1 == "quarantined_tombstone"
    assert quarantined1 == true
    assert payload1 == %{}

    %{rows: [[redaction_version]]} =
      Repo.query!("SELECT redaction_version FROM workrooms WHERE id = $1::uuid", [Ecto.UUID.dump!(workroom_id)])

    assert redaction_version == 1

    %{rows: [[red_payload]]} =
      Repo.query!(
        "SELECT payload FROM room_events WHERE workroom_id = $1::uuid AND kind = 'redaction_applied'",
        [Ecto.UUID.dump!(workroom_id)]
      )

    assert red_payload["target_seq"] == 1
    assert red_payload["redaction_version"] == 1
    refute Map.has_key?(red_payload, "reason")

    assert {:ok, %{"deleted_turns" => 1}} = Retention.run(ctx.user_credential, %{"days" => 365})

    assert {:ok, %{"events" => events}} =
             Recall.execute(ctx.recall_credential, "symmetry_get_room_turns", %{
               "workroom_id" => workroom_id,
               "from_seq" => 1,
               "to_seq" => 10
             })

    refute Enum.any?(events, &(&1["seq"] == 1))
    refute Jason.encode!(events) =~ "TOP_SECRET_ROOM_CANARY"
  end

  test "P1-1: new incarnation with unchanged prefix creates fresh turn_ids and advances current_incarnation_seq", ctx do
    native = "p1-1-inc-#{System.unique_integer([:positive])}"

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(1, "prefix"), turn(2, "old suffix")]}
        ])
      )

    [s1] = r1["sessions"]
    [t1_a, t2_a] = s1["turns"]
    assert s1["incarnation_seq"] == 1

    r2 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => native,
            "turns" => [
              turn(1, "prefix", %{"incarnation_seq" => 2}),
              turn(2, "new suffix", %{"incarnation_seq" => 2})
            ]
          }
        ])
      )

    [s2] = r2["sessions"]
    [t1_b, t2_b] = s2["turns"]
    assert s2["incarnation_seq"] == 2
    assert t1_b["incarnation_seq"] == 2
    assert t1_b["turn_id"] != t1_a["turn_id"]
    assert t2_b["turn_id"] != t2_a["turn_id"]
    assert Repo.get!(CollectedSession, s1["session_id"]).current_incarnation_seq == 2

    r3 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(2, "third suffix", %{"incarnation_seq" => 2})]}
        ])
      )

    [s3] = r3["sessions"]
    [t2_c] = s3["turns"]
    assert t2_c["incarnation_seq"] == 3
    assert s3["incarnation_seq"] == 3

    r4 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => native, "turns" => [turn(3, "appended after bump", %{"incarnation_seq" => 2})]}
        ])
      )

    [s4] = r4["sessions"]
    [t3_c] = s4["turns"]
    assert t3_c["incarnation_seq"] == 3
  end

  test "P1-2: persisted batch_id replays idempotently even after retention and returns 409 on body mismatch", ctx do
    old_time = DateTime.utc_now() |> DateTime.shift(day: -400) |> DateTime.to_iso8601()
    batch_id = Ecto.UUID.generate()

    payload =
      ctx.instance
      |> body(ctx.repository, [
        %{"native_session_id" => "p1-2-receipt", "turns" => [turn(1, "receipt turn", %{"occurred_at" => old_time})]}
      ])
      |> Map.put("batch_id", batch_id)

    conn1 = post_gzip(ctx, payload)
    assert conn1.status == 200
    resp1 = json_body(conn1)
    assert resp1["batch_id"] == batch_id
    refute resp1["replayed"]

    assert {:ok, %{"deleted_turns" => 1}} = Retention.run(ctx.user_credential, %{"days" => 365})

    conn2 = post_gzip(ctx, payload)
    assert conn2.status == 200
    resp2 = json_body(conn2)
    assert resp2["replayed"] == true
    assert resp2["sessions"] == resp1["sessions"]

    different_payload =
      ctx.instance
      |> body(ctx.repository, [
        %{"native_session_id" => "p1-2-different", "turns" => [turn(1, "different content")]}
      ])
      |> Map.put("batch_id", batch_id)

    conn3 = post_gzip(ctx, different_payload)
    assert conn3.status == 409
    assert json_body(conn3)["error"] == "batch_id_conflict"
  end

  test "P1-3: multi-chunk gzip (>4 KiB compressed) decodes completely and truncated/oversized gzip fails cleanly",
       ctx do
    turns =
      for i <- 1..8 do
        text = "chunk-#{i}:" <> Base.encode64(:crypto.strong_rand_bytes(1800))
        turn(i, text)
      end

    payload = body(ctx.instance, ctx.repository, [%{"native_session_id" => "p1-3-multichunk", "turns" => turns}])
    compressed = gzip(payload)
    assert byte_size(compressed) > 8192
    assert byte_size(compressed) < 512 * 1024

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> ctx.token)
      |> put_req_header("content-type", "application/json")
      |> put_req_header("content-encoding", "gzip")
      |> post("/api/v2/archive/ingest", compressed)

    assert conn.status == 200
    assert length(hd(json_body(conn)["sessions"])["turns"]) == 8

    truncated = binary_part(compressed, 0, byte_size(compressed) - 12)
    assert {:error, %{status: :bad_request, code: "invalid_gzip"}} = Wire.decompress(truncated, "gzip")

    bomb = :zlib.gzip(String.duplicate("A", 2 * 1024 * 1024 + 64))
    assert byte_size(bomb) < 512 * 1024

    assert {:error, %{status: :request_entity_too_large, code: "decompressed_body_too_large"}} =
             Wire.decompress(bomb, "gzip")
  end

  test "P1-4: managed run terminal settlement and idle ad-hoc sessions become Dream-eligible", ctx do
    run_ctx = create_run_in_project(ctx.instance, ctx.project.id)

    ingest_resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-4-managed",
            "origin" => "symmetry_run",
            "run_id" => run_ctx.run_id,
            "turns" => [turn(1, "managed run output fact")]
          }
        ])
      )

    [sess] = ingest_resp["sessions"]
    assert Repo.get!(CollectedSession, sess["session_id"]).outcome == nil
    assert {:error, :insufficient_evidence} = Dreaming.claim(ctx.project.id, owner: "w1")

    {:ok, inst_cred} = Accounts.authenticate_instance(ctx.token)

    assert {:ok, {:accepted, _}} =
             Runs.settle_terminal(
               run_ctx.run_id,
               Ecto.UUID.generate(),
               %{
                 "schema_version" => "symmetry.v2.terminal_transition",
                 "run_id" => run_ctx.run_id,
                 "claim_id" => run_ctx.claim_id,
                 "generation" => 1,
                 "runtime_epoch" => 0,
                 "state" => "succeeded"
               },
               inst_cred
             )

    assert Repo.get!(CollectedSession, sess["session_id"]).outcome == "succeeded"
    assert {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w1")
    assert length(claim.turns) == 1
  end

  test "P1-5: quarantine committed between claim and dispatch aborts worker without calling model", ctx do
    test_pid = self()

    defmodule ObservingDreamModel do
      @moduledoc false
      @behaviour SymmetryControl.Archive.Dreaming.Model

      @impl true
      def propose(prompt) do
        send(Application.fetch_env!(:symmetry_control, :observing_dream_pid), {:model_called, prompt})
        {:ok, %{"notes" => []}}
      end
    end

    Application.put_env(:symmetry_control, :observing_dream_pid, test_pid)
    on_exit(fn -> Application.delete_env(:symmetry_control, :observing_dream_pid) end)

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-5-predispatch",
            "outcome" => "succeeded",
            "turns" => [turn(1, "secret before model")]
          }
        ])
      )

    [turn_row] = hd(resp["sessions"])["turns"]
    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-predispatch")

    assert {:ok, _} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [turn_row["turn_id"]]
             })

    assert {:error, :quarantined_input} = Dreaming.prepare_dispatch(claim)
    refute_received {:model_called, _}
  end

  test "P1-6: Dream prompt enforces total byte cap and ReqModel enforces response/output/cost bounds & spend settlement",
       ctx do
    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        max_input_bytes: 1_200,
        attempt_budget_microusd: 50_000
      )
    )

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-6-cap",
          "outcome" => "succeeded",
          "turns" => [
            turn(1, String.duplicate("a", 300)),
            turn(2, String.duplicate("b", 300)),
            turn(3, String.duplicate("c", 300)),
            turn(4, String.duplicate("d", 300))
          ]
        }
      ])
    )

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-cap")
    assert byte_size(Jason.encode!(claim.prompt)) <= 1_200
    assert length(claim.turns) < 4

    Application.put_env(
      :symmetry_control,
      :dreaming,
      Keyword.merge(Application.get_env(:symmetry_control, :dreaming),
        model_url: "http://dream.local/v1",
        max_response_bytes: 128,
        worst_case_input_microusd_per_token: 15,
        worst_case_output_microusd_per_token: 75,
        req_plug: fn conn ->
          Plug.Conn.send_resp(conn, 200, String.duplicate("x", 512))
        end
      )
    )

    assert {:error, {:spend, _, :response_too_large}} = ReqModel.propose(claim.prompt)

    before_remaining = Dreaming.budget_remaining(ctx.project.id)
    settled_spend = claim.reserved_budget_microusd + 25_000
    Dreaming.settle_spend(claim.attempt_id, settled_spend)
    attempt = Repo.get!(DreamClaimAttempt, claim.attempt_id)
    assert attempt.actual_spend_microusd == settled_spend
    assert attempt.finished_at
    assert Dreaming.budget_remaining(ctx.project.id) == before_remaining - 25_000
  end

  test "P1-7: retention uses real days (86400s) and expired transitive lineage does not block future Dreaming", ctx do
    ten_min_ago = DateTime.utc_now() |> DateTime.shift(minute: -10) |> DateTime.to_iso8601()
    now_iso = DateTime.to_iso8601(DateTime.utc_now())

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-7-recent",
          "last_activity_at" => now_iso,
          "turns" => [turn(1, "ten minutes old", %{"occurred_at" => ten_min_ago})]
        }
      ])
    )

    assert {:ok, %{"expired_turns" => 0, "deleted_turns" => 0}} = Retention.run(ctx.user_credential)

    old_time = DateTime.utc_now() |> DateTime.shift(day: -400) |> DateTime.to_iso8601()

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-7-old-source",
          "outcome" => "succeeded",
          "turns" => [turn(1, "ancient fact", %{"occurred_at" => old_time})]
        }
      ])
    )

    {:ok, claim1} = Dreaming.claim(ctx.project.id, owner: "w1")
    [t1] = claim1.turns

    assert {:ok, _} =
             Commit.commit(claim1.claim_id, claim1.attempt_id, "w1", %{
               "notes" => [
                 %{
                   "slug" => "ancient-note",
                   "category" => "repo_gotcha",
                   "title" => "Ancient",
                   "summary_line" => "Summary",
                   "body_markdown" => "Body",
                   "citations" => [%{"turn_id" => t1["turn_id"], "excerpt" => "ancient fact"}]
                 }
               ]
             })

    assert {:ok, %{"expired_turns" => 1, "deleted_turns" => 0}} = Retention.run(ctx.user_credential, %{"days" => 365})
    assert Repo.get!(CollectedTurn, t1["turn_id"]).payload_expired_at
    refute Repo.get!(CollectedTurn, t1["turn_id"]).is_quarantined

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{"native_session_id" => "p1-7-fresh", "outcome" => "succeeded", "turns" => [turn(1, "fresh new fact")]}
      ])
    )

    {:ok, claim2} = Dreaming.claim(ctx.project.id, owner: "w2")
    assert t1["turn_id"] in claim2.prompt["transitive_turn_ids"]
    assert {:ok, _} = Dreaming.prepare_dispatch(claim2)

    [t2] = claim2.turns

    assert {:ok, _} =
             Commit.commit(claim2.claim_id, claim2.attempt_id, "w2", %{
               "notes" => [
                 %{
                   "slug" => "fresh-note",
                   "category" => "repo_gotcha",
                   "title" => "Fresh",
                   "summary_line" => "Summary",
                   "body_markdown" => "Body",
                   "citations" => [%{"turn_id" => t2["turn_id"], "excerpt" => "fresh new fact"}]
                 }
               ]
             })
  end

  defp post_gzip(ctx, payload) do
    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.token)
    |> put_req_header("content-type", "application/json")
    |> put_req_header("content-encoding", "gzip")
    |> post("/api/v2/archive/ingest", gzip(payload))
  end

  defp create_run_in_project(instance, project_id) do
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
            kind: "chat_turn",
            disposition: "wake",
            access_mode: "writer",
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
            access_mode: "writer",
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
