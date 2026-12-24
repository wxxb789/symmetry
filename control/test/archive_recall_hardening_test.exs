defmodule SymmetryControl.ArchiveRecallHardeningTest do
  @moduledoc """
  PG 18.6 integration tests verifying Goal 0014B Round 1A scope, ancestry,
  session search, MCP/Recall, memory lifecycle, wire schema, credential
  remediation, and trust-class hardening (P1-8..12, P2-3..7).
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.ArchiveFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Clock
  alias SymmetryControl.Credentials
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
        max_input_bytes: 192 * 1024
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
    repository = repository(project, "org/recall-harden-#{System.unique_integer([:positive])}")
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

  test "P1-8: rejects short suffix repo, rejects cross-project re-ingest, rejects cross-project run, and scopes room recall by project_id",
       ctx do
    other_project = project(ctx.team)
    other_repo = repository(other_project, "other-org/other-repo-#{System.unique_integer([:positive])}")
    short_suffix = ctx.repository.full_name |> String.split("/") |> List.last()

    suffix_payload =
      ctx.instance
      |> body(ctx.repository, [%{"native_session_id" => "p1-8-suffix", "turns" => [turn(1, "hi")]}])
      |> put_in(["sessions", Access.at(0), "repository_slug"], short_suffix)

    assert post_gzip(ctx, suffix_payload).status == 422

    missing_repo =
      ctx.instance
      |> body(ctx.repository, [%{"native_session_id" => "p1-8-norepo", "turns" => [turn(1, "hi")]}])
      |> update_in(["sessions", Access.at(0)], &Map.delete(&1, "repository_slug"))

    assert post_gzip(ctx, missing_repo).status == 422

    native = "p1-8-immutable-proj-#{System.unique_integer([:positive])}"

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [%{"native_session_id" => native, "turns" => [turn(1, "a")]}])
      )

    session_id = hd(r1["sessions"])["session_id"]

    reattrib =
      body(ctx.instance, other_repo, [%{"native_session_id" => native, "turns" => [turn(2, "b")]}])

    conn = post_gzip(ctx, reattrib)
    assert conn.status == 409
    assert json_body(conn)["error"] == "project_mismatch"
    assert Repo.get!(CollectedSession, session_id).project_id == ctx.project.id

    other_run = create_run_in_project(ctx.instance, other_project.id)

    bad_run_payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-8-bad-run",
          "origin" => "symmetry_run",
          "run_id" => other_run.run_id,
          "turns" => [turn(1, "x")]
        }
      ])

    assert post_gzip(ctx, bad_run_payload).status == 422

    other_workroom_id = Ecto.UUID.generate()

    Repo.insert_all("workrooms", [
      %{id: Ecto.UUID.dump!(other_workroom_id), project_id: Ecto.UUID.dump!(other_project.id)}
    ])

    Repo.insert_all("room_events", [
      %{
        workroom_id: Ecto.UUID.dump!(other_workroom_id),
        seq: 1,
        kind: "chat_message",
        author_kind: "user",
        payload: %{"t" => 1}
      }
    ])

    assert {:error, %{code: "workroom_not_found"}} =
             Recall.execute(ctx.recall_credential, "symmetry_get_room_turns", %{
               "workroom_id" => other_workroom_id,
               "project_id" => ctx.project.id,
               "from_seq" => 1,
               "to_seq" => 5
             })
  end

  test "P1-9: cross-harness seeded_from_session_id resolves across harnesses and excludes seeds from rollups", ctx do
    src_native = "p1-9-claude-#{System.unique_integer([:positive])}"
    dst_native = "p1-9-codex-#{System.unique_integer([:positive])}"

    src_resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => src_native, "harness_kind" => "claude_code", "turns" => [turn(1, "origin turn")]}
        ])
      )

    src_id = hd(src_resp["sessions"])["session_id"]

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
            "turns" => [
              turn(1, "origin turn", %{"is_imported_seed" => true, "input_tokens" => 500, "cost_microusd" => 999}),
              turn(2, "fresh codex work", %{
                "is_imported_seed" => false,
                "input_tokens" => 120,
                "output_tokens" => 80,
                "cost_microusd" => 42
              })
            ]
          }
        ])
      )

    dst_id = hd(dst_resp["sessions"])["session_id"]
    stored = Repo.get!(CollectedSession, dst_id)
    assert stored.seeded_from_session_id == src_id
    assert stored.turn_count == 1
    assert stored.total_input_tokens == 120
    assert stored.total_output_tokens == 80
    assert stored.cost_microusd == 42
  end

  test "P1-10: symmetry_search_sessions succeeds on pathless turns and uneven files_touched arrays", ctx do
    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-10-pathless",
          "turns" => [
            turn(1, "unique_session_search_token with no files"),
            turn(2, "unique_session_search_token with one file", %{"files_touched" => ["a.ex"]}),
            turn(3, "unique_session_search_token with two files", %{"files_touched" => ["b.ex", "c.ex"]})
          ]
        }
      ])
    )

    assert {:ok, %{"sessions" => [hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_sessions", %{
               "query" => "unique_session_search_token"
             })

    assert hit["matching_turns"] == 3
    assert Enum.sort(hit["files_touched"]) == ["a.ex", "b.ex", "c.ex"]
  end

  test "P1-11/P2-4/P2-5: MCP wire budget, get_turn dynamic truncation, required incarnation_seq, -32602 validation, role_filter scan, paging & UTF-8 spans",
       ctx do
    huge_content = String.duplicate("X", 20_000)

    resp =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p1-11-mcp",
            "turns" => [
              turn(1, huge_content, %{"role" => "assistant"}),
              turn(2, "İstanbul café needle_utf8 marker", %{"role" => "user"}),
              turn(3, "scan_target in assistant", %{"role" => "assistant"}),
              turn(4, "scan_target in user", %{"role" => "user"})
            ]
          }
        ])
      )

    [sess] = resp["sessions"]
    [t1 | _] = sess["turns"]

    conn =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"turn_id" => t1["turn_id"], "max_bytes" => 2_048}
      })

    assert conn.status == 200
    assert byte_size(conn.resp_body) <= 2_048
    [got] = json_body(conn)["result"]["structuredContent"]["turns"]
    assert got["turn_id"] == t1["turn_id"]
    assert got["truncated"] == true
    assert got["total_bytes"] == 20_000
    assert byte_size(got["content_text"]) > 0

    missing_inc =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_get_turn",
        "arguments" => %{"session_id" => sess["session_id"], "turn_seq" => 1}
      })

    assert json_body(missing_inc)["error"]["code"] == -32_602

    bad_uuid =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_sketch",
        "arguments" => %{"session_id" => "not-a-uuid"}
      })

    assert json_body(bad_uuid)["error"]["code"] == -32_602

    scan_user =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{
          "session_id" => sess["session_id"],
          "keyword_or_re2" => "scan_target",
          "role_filter" => "user"
        }
      })

    assert [scan_hit] = json_body(scan_user)["result"]["structuredContent"]["turns"]
    assert scan_hit["role"] == "user"
    assert scan_hit["turn_seq"] == 4

    bad_regex =
      rpc(ctx, "tools/call", %{
        "name" => "symmetry_scan",
        "arguments" => %{"session_id" => sess["session_id"], "keyword_or_re2" => "(a+)+$"}
      })

    assert json_body(bad_regex)["error"]["code"] == -32_602

    assert {:ok, %{"turns" => [utf_hit]}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "needle_utf8"})

    assert [[s1, e1] | _] = utf_hit["spans"]

    highlighted_tokens =
      Enum.map(utf_hit["spans"], fn [s, e] -> String.downcase(String.slice(utf_hit["snippet"], s, e - s)) end)

    assert Enum.join(highlighted_tokens, "_") == "needle_utf8"
    assert e1 > s1

    assert {:ok, page1} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{"query" => "scan_target", "limit" => 1})

    assert page1["truncated"] == true
    assert page1["next_cursor"] == "1"
    assert length(page1["turns"]) == 1

    assert {:ok, page2} =
             Recall.execute(ctx.recall_credential, "symmetry_search_turns", %{
               "query" => "scan_target",
               "limit" => 1,
               "cursor" => page1["next_cursor"]
             })

    assert length(page2["turns"]) == 1
    assert hd(page2["turns"])["turn_id"] != hd(page1["turns"])["turn_id"]
    assert page2["truncated"] == false
    assert page2["next_cursor"] == nil
  end

  test "P1-12: rejecting a non-current pending revision marks it rejected, blocks approval, and hides it from recall/list",
       ctx do
    note_id = Ecto.UUID.generate()
    human_rev_id = Ecto.UUID.generate()

    Repo.insert_all(MemoryNote, [
      %{
        id: note_id,
        project_id: ctx.project.id,
        slug: "p1-12-note",
        category: "repo_gotcha",
        state: "active",
        lock_version: 1,
        inserted_at: DateTime.utc_now(),
        updated_at: DateTime.utc_now()
      }
    ])

    Repo.insert_all(MemoryRevision, [
      %{
        id: human_rev_id,
        note_id: note_id,
        project_id: ctx.project.id,
        revision: 1,
        title: "Human title",
        summary_line: "Human summary",
        body_markdown: "approved_human_marker",
        authored_by_kind: "human",
        authored_by_user_id: ctx.user.id,
        human_verified: true,
        disposition: "approved",
        is_quarantined: false,
        inserted_at: DateTime.utc_now()
      }
    ])

    Repo.update_all(from(n in MemoryNote, where: n.id == ^note_id), set: [current_revision_id: human_rev_id])

    ingest!(
      ctx.token,
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p1-12-dream",
          "outcome" => "succeeded",
          "turns" => [turn(1, "rejected_proposal_marker")]
        }
      ])
    )

    {:ok, claim} = Dreaming.claim(ctx.project.id, owner: "w-p1-12")
    [t] = claim.turns

    {:ok, committed} =
      Commit.commit(claim.claim_id, claim.attempt_id, "w-p1-12", %{
        "notes" => [
          %{
            "slug" => "p1-12-note",
            "category" => "repo_gotcha",
            "title" => "Conflicting proposal",
            "summary_line" => "Summary",
            "body_markdown" => "rejected_proposal_marker",
            "citations" => [%{"turn_id" => t["turn_id"], "excerpt" => "rejected_proposal_marker"}]
          }
        ]
      })

    [pending] = committed["notes"]
    assert pending["state"] == "proposed_conflict"
    pending_rev_id = pending["revision_id"]

    assert {:ok, rejected} = Lifecycle.reject(ctx.user_credential, pending_rev_id)
    assert rejected["disposition"] == "rejected"
    assert rejected["state"] == "active"
    assert Repo.get!(MemoryRevision, pending_rev_id).disposition == "rejected"

    assert {:error, :revision_rejected} = Lifecycle.approve(ctx.user_credential, pending_rev_id)

    assert {:ok, %{"memories" => []}} =
             Recall.execute(ctx.recall_credential, "symmetry_search_memories", %{"query" => "rejected_proposal_marker"})

    assert {:ok, %{"state" => "archived"}} = Lifecycle.reject(ctx.user_credential, human_rev_id)
    assert {:ok, listed} = Lifecycle.list(ctx.user_credential)
    refute Enum.any?(listed, &(&1["note_id"] == note_id))
  end

  test "P2-3: persists parent_entry_id, model, structured_payload, truncation metadata and allows empty content_text",
       ctx do
    payload =
      body(ctx.instance, ctx.repository, [
        %{
          "native_session_id" => "p2-3-fields",
          "turns" => [
            turn(1, "", %{
              "role" => "tool_call",
              "native_entry_id" => "e-2",
              "parent_entry_id" => "e-1",
              "model" => "claude-opus-5",
              "tool_name" => "read_file",
              "structured_payload" => %{"path" => "lib/a.ex"},
              "content_truncated" => true,
              "omitted_bytes" => 4096
            })
          ]
        }
      ])

    conn = post_gzip(ctx, payload)
    assert conn.status == 200
    [stored_turn] = hd(json_body(conn)["sessions"])["turns"]
    row = Repo.get!(CollectedTurn, stored_turn["turn_id"])
    assert row.content_text == ""
    assert row.parent_entry_id == "e-1"
    assert row.model == "claude-opus-5"
    assert row.structured_payload == %{"path" => "lib/a.ex"}
    assert row.content_truncated == true
    assert row.omitted_bytes == 4096
  end

  test "P2-6: quarantine reports rotation_flagged=false when 0 matched, revokes leases, emits alert, and blocks fetch when flagged",
       ctx do
    r0 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{"native_session_id" => "p2-6-none", "turns" => [turn(1, "no creds")]}
        ])
      )

    [t0] = hd(r0["sessions"])["turns"]

    assert {:ok, res0} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [t0["turn_id"]]
             })

    assert res0["rotation_flagged"] == false

    run_ctx = create_run_in_project(ctx.instance, ctx.project.id)
    cred_name = "LIVE_KEY_#{System.unique_integer([:positive])}"
    {:ok, enc} = SymmetryControl.Vault.Binary.dump("super-secret-val")

    Repo.insert_all("team_credentials", [
      %{
        team_id: Ecto.UUID.dump!(ctx.team.id),
        project_id: Ecto.UUID.dump!(ctx.project.id),
        name: cred_name,
        kind: "OPENAI_API_KEY",
        ciphertext: enc
      }
    ])

    {:ok, inst_cred} = Accounts.authenticate_instance(ctx.token)

    fence = %{
      "run_id" => run_ctx.run_id,
      "claim_id" => run_ctx.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0
    }

    assert {:ok, %{"value" => "super-secret-val"}} = Credentials.fetch(ctx.instance.id, cred_name, fence, inst_cred)

    r1 =
      ingest!(
        ctx.token,
        body(ctx.instance, ctx.repository, [
          %{
            "native_session_id" => "p2-6-granted",
            "origin" => "symmetry_run",
            "run_id" => run_ctx.run_id,
            "turns" => [turn(1, "leaked during run")]
          }
        ])
      )

    [t1] = hd(r1["sessions"])["turns"]

    expiry = Repo.one!(from(l in "leases", where: l.run_id == type(^run_ctx.run_id, :binary_id), select: l.expires_at))
    Clock.put_test_time(expiry)
    assert {:ok, _} = Accounts.authenticate_run(run_ctx.run_id, run_ctx.run_token)

    assert {:ok, res1} =
             Quarantine.quarantine(ctx.user_credential, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [t1["turn_id"]]
             })

    assert res1["rotation_flagged"] == true
    assert res1["revoked_lease_count"] == 1
    assert {:error, :credential_invalid} = Accounts.authenticate_run(run_ctx.run_id, run_ctx.run_token)

    %{rows: [[alert_count]]} =
      Repo.query!(
        "SELECT count(*) FROM operator_alerts WHERE team_id = $1::uuid AND kind = 'credential_rotation_required'",
        [Ecto.UUID.dump!(ctx.team.id)]
      )

    assert alert_count >= 1
    assert {:error, _} = Credentials.fetch(ctx.instance.id, cred_name, fence, inst_cred)
  end

  test "P2-7: isolated automation run_token is rejected from /mcp/symmetry and Recall.execute", ctx do
    {auto_instance, _auto_token} =
      SymmetryControl.AuthFixtures.instance(ctx.user, %{instance_kind: "automation"})

    auto_run = create_run_in_project(auto_instance, ctx.project.id)

    conn =
      build_conn()
      |> put_req_header("authorization", "Bearer " <> auto_run.run_token)
      |> put_req_header("content-type", "application/json")
      |> post(
        "/mcp/symmetry?run_id=#{auto_run.run_id}",
        Jason.encode!(%{"jsonrpc" => "2.0", "id" => 1, "method" => "tools/list", "params" => %{}})
      )

    assert conn.status == 403
    assert json_body(conn)["error"] == "unauthorized_credential_class"

    {:ok, run_cred} = Accounts.authenticate_run(auto_run.run_id, auto_run.run_token)

    assert {:error, %{code: "unauthorized_credential_class"}} =
             Recall.execute(run_cred, "symmetry_search_turns", %{"query" => "anything"})
  end

  defp post_gzip(ctx, payload) do
    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.token)
    |> put_req_header("content-type", "application/json")
    |> put_req_header("content-encoding", "gzip")
    |> post("/api/v2/archive/ingest", gzip(payload))
  end

  defp rpc(ctx, method, params) do
    body = %{"jsonrpc" => "2.0", "id" => 1, "method" => method, "params" => params}

    build_conn()
    |> put_req_header("authorization", "Bearer " <> ctx.recall_token)
    |> put_req_header("content-type", "application/json")
    |> post("/mcp/symmetry", Jason.encode!(body))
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
