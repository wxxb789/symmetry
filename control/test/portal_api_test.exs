defmodule SymmetryControlWeb.PortalApiTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit
  alias SymmetryControl.Archive.Dreaming.Lifecycle
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.Quarantine
  alias SymmetryControl.HarnessArtifacts
  alias SymmetryControl.Repo
  alias SymmetryControlWeb.Presence

  setup do
    alice = user(%{"email" => "alice-portal@example.com", "name" => "Alice"})
    bob = user(%{"email" => "bob-portal@example.com", "name" => "Bob"})
    project_id = project()
    {inst, inst_token} = instance(alice, %{hostname: "alice-dev01"})
    wt_id = worktree(inst)
    task_id = task(project_id, alice, %{title: "Lock worktree inode", host_instance_id: inst.id, worktree_id: wt_id})
    room_id = workroom(project_id, %{task_id: task_id, default_agent_profile: "codex"})
    {_s, alice_token} = session_token(alice)
    {_s2, bob_token} = session_token(bob)

    %{
      alice: alice,
      bob: bob,
      project_id: project_id,
      instance: inst,
      instance_token: inst_token,
      worktree_id: wt_id,
      task_id: task_id,
      room_id: room_id,
      alice_token: alice_token,
      bob_token: bob_token
    }
  end

  defp create_other_team_user! do
    other_team_id = Ecto.UUID.generate()
    now = DateTime.utc_now()

    Repo.insert_all("teams", [
      %{
        id: Ecto.UUID.dump!(other_team_id),
        slug: "other-team-#{System.unique_integer([:positive])}",
        name: "Other Team",
        allowed_tenant_ids: ["99999999-9999-9999-9999-999999999999"],
        inserted_at: now,
        updated_at: now
      }
    ])

    other_user =
      Repo.insert!(%User{
        team_id: other_team_id,
        entra_tid: "99999999-9999-9999-9999-999999999999",
        entra_oid: Ecto.UUID.generate(),
        email: "outsider-#{System.unique_integer([:positive])}@other.example",
        display_name: "Outsider",
        group_verified_at: now
      })

    {_sess, other_token} = session_token(other_user)
    {other_team_id, other_user, other_token}
  end

  defp build_bundle_publish_body(artifacts, ack_exec) do
    normalized =
      Enum.map(artifacts, fn a ->
        a
        |> Map.put_new("transport", "file")
        |> Map.put_new("mixed_config", false)
        |> Map.put_new("managed_keys", [])
        |> Map.put_new("credential_references", %{})
      end)

    {:ok, canonical} = HarnessArtifacts.canonicalize(normalized)
    manifest_sha = HarnessArtifacts.manifest_digest(canonical)

    %{
      "schema_version" => "symmetry.v2.harness_bundle_publish",
      "executable_change_acknowledged" => ack_exec,
      "note" => "Test publish",
      "revision" => %{
        "git_commit_oid" => String.duplicate("c", 40),
        "manifest_sha256" => manifest_sha,
        "artifacts" =>
          Enum.map(canonical, fn a ->
            %{
              "id" => a["id"],
              "kind" => a["kind"],
              "scope" => a["scope"],
              "target_path" => a["target_path"],
              "transport" => a["transport"],
              "mixed_config" => a["mixed_config"],
              "managed_keys" => a["managed_keys"],
              "credential_references" => a["credential_references"],
              "content_sha256" => a["content_sha256"],
              "files" =>
                Enum.map(a["files"], fn f ->
                  %{
                    "path" => f["path"],
                    "mode" => f["mode"],
                    "content_base64" => f["content_base64"]
                  }
                end)
            }
          end)
      }
    }
  end

  test "portal endpoints reject unauthenticated and non-user-session credentials", ctx do
    assert build_conn() |> get("/portal/api/inbox") |> Map.fetch!(:status) == 401
    assert build_conn() |> send_bearer(ctx.instance_token) |> get("/portal/api/board") |> Map.fetch!(:status) == 403
    assert build_conn() |> send_bearer(ctx.instance_token) |> get("/portal/api/fleet") |> Map.fetch!(:status) == 403
  end

  test "P1-01: privileged portal projection reads & mutations reject stale Entra group verification while allowing fresh groups",
       ctx do
    previous_entra = Application.get_env(:symmetry_control, :entra, [])

    on_exit(fn ->
      Application.put_env(:symmetry_control, :entra, previous_entra)
    end)

    Application.put_env(
      :symmetry_control,
      :entra,
      Keyword.merge(previous_entra, required_group_id: "group-eng-01", group_revalidation_seconds: 300)
    )

    # Fresh group verification succeeds on privileged read & mutation
    fresh_at = DateTime.utc_now()
    Repo.update_all(from(u in User, where: u.id == ^ctx.alice.id), set: [group_verified_at: fresh_at])

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/inbox") |> Map.fetch!(:status) == 200

    fresh_session = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/session")
    assert fresh_session.status == 200
    refute json_body(fresh_session)["group_revalidation_required"]

    now = DateTime.utc_now()

    Repo.insert_all("instance_harness_status", [
      %{instance_id: Ecto.UUID.dump!(ctx.instance.id), reported_at: now, inserted_at: now, updated_at: now}
    ])

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/instances/#{ctx.instance.id}/harness/drift")
           |> Map.fetch!(:status) == 200

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> send_csrf(ctx.alice_token)
           |> json_post("/portal/api/ws-grant", %{})
           |> Map.fetch!(:status) == 201

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions") |> Map.fetch!(:status) ==
             200

    assert build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/fleet") |> Map.fetch!(:status) == 200

    # Stale group verification (> 300s old) is rejected across ALL 7 projection reads and mutations,
    # while `/portal/api/session` stays reachable for session bootstrap/recovery!
    stale_at = DateTime.shift(DateTime.utc_now(), minute: -10)
    Repo.update_all(from(u in User, where: u.id == ^ctx.alice.id), set: [group_verified_at: stale_at])

    stale_session = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/session")
    assert stale_session.status == 200
    assert json_body(stale_session)["group_revalidation_required"]

    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/instances/#{ctx.instance.id}/harness/drift")
           |> Map.fetch!(:status) == 403

    stale_grant =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/ws-grant", %{})

    assert stale_grant.status == 403
    assert json_body(stale_grant)["error"] == "group_revalidation_required"

    for path <- [
          "/portal/api/inbox",
          "/portal/api/board",
          "/portal/api/workrooms/#{ctx.room_id}/overview",
          "/portal/api/archive/sessions",
          "/portal/api/archive/memory-notes",
          "/portal/api/fleet"
        ] do
      resp = build_conn() |> send_bearer(ctx.alice_token) |> get(path)
      assert resp.status == 403
      assert json_body(resp)["error"] == "group_revalidation_required"
    end

    mut_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{ctx.task_id}/state", %{"state" => "in_progress"})

    assert mut_resp.status == 403
    assert json_body(mut_resp)["error"] == "group_revalidation_required"
  end

  test "P1-02: two-team executable approval isolation rejects cross-team approval before bundle access", ctx do
    {team_b_id, user_b, token_b} = create_other_team_user!()
    {inst_b, _inst_b_token} = instance(user_b, %{hostname: "team-b-host"})

    exec_skill = %{
      "id" => "team-b-prune-skill",
      "kind" => "skill",
      "scope" => "team",
      "target_path" => ".agents/skills/prune/run.sh",
      "files" => [%{"path" => "run.sh", "mode" => 0o755, "content_base64" => Base.encode64("#!/bin/sh\necho hi\n")}]
    }

    pub_body = build_bundle_publish_body([exec_skill], true)

    pub_resp =
      build_conn()
      |> send_bearer(token_b)
      |> send_csrf(token_b)
      |> json_post("/api/v2/harness/bundles", pub_body)

    assert pub_resp.status == 201
    [published_art] = json_body(pub_resp)["bundle"]["artifacts"]

    # Team A reviewer (Alice) attempts to approve Team B's artifact for Team B's instance
    # with a schema-valid request -> MUST reject and create ZERO approval rows for Team B.
    cross_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/instances/#{inst_b.id}/harness/approvals", %{
        "schema_version" => "symmetry.v2.harness_approval",
        "artifact_id" => published_art["id"],
        "content_sha256" => published_art["content_sha256"],
        "executable_change_acknowledged" => true
      })

    assert cross_resp.status == 404

    team_b_approvals =
      Repo.aggregate(
        from(a in "harness_artifact_approvals", where: a.team_id == type(^team_b_id, :binary_id)),
        :count
      )

    assert team_b_approvals == 0

    # Positive control: Team B reviewer approves Team B's artifact for Team B's instance
    ok_resp =
      build_conn()
      |> send_bearer(token_b)
      |> send_csrf(token_b)
      |> json_post("/api/v2/instances/#{inst_b.id}/harness/approvals", %{
        "schema_version" => "symmetry.v2.harness_approval",
        "artifact_id" => published_art["id"],
        "content_sha256" => published_art["content_sha256"],
        "executable_change_acknowledged" => true
      })

    assert ok_resp.status == 200
    assert length(json_body(ok_resp)["approvals"]) == 1
  end

  test "P1-06: title-only Dream note edit preserves lineage so later source quarantine redacts both revisions", ctx do
    now = DateTime.utc_now()
    session_id = Ecto.UUID.generate()
    turn_id = Ecto.UUID.generate()

    Repo.insert!(%CollectedSession{
      id: session_id,
      instance_id: ctx.instance.id,
      user_id: ctx.alice.id,
      origin_kind: "human",
      project_id: ctx.project_id,
      harness_kind: "codex",
      native_session_id: "dream-lineage-1",
      origin: "symmetry_run",
      turn_count: 1,
      current_incarnation_seq: 1,
      outcome: "succeeded",
      started_at: now,
      last_activity_at: now
    })

    Repo.insert!(%CollectedTurn{
      id: turn_id,
      session_id: session_id,
      incarnation_seq: 1,
      turn_seq: 1,
      role: "assistant",
      content_text: "SENSITIVE_LINEAGE_SECRET_42 must never survive quarantine",
      content_sha256: :crypto.hash(:sha256, "lineage"),
      occurred_at: now,
      ingested_at: now
    })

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

    {:ok, claim} = Dreaming.claim(ctx.project_id, owner: "lineage-worker")

    {:ok, committed} =
      Commit.commit(claim.claim_id, claim.attempt_id, "lineage-worker", %{
        "notes" => [
          %{
            "slug" => "lineage-note",
            "category" => "architecture_decision",
            "title" => "Original Dream Title",
            "summary_line" => "Summary referencing secret",
            "body_markdown" => "Derived body with SENSITIVE_LINEAGE_SECRET_42",
            "citations" => [%{"turn_id" => turn_id, "excerpt" => "SENSITIVE_LINEAGE_SECRET_42"}]
          }
        ]
      })

    [note] = committed["notes"]
    orig_rev_id = note["revision_id"]
    note_row = Repo.get!(MemoryNote, note["note_id"])

    # Human opens Edit and changes ONLY the title (submitting base_revision_id + expected_lock_version)
    edit_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/archive/memory-notes/#{note["note_id"]}/edit", %{
        "title" => "Updated Title Only",
        "summary_line" => "Summary referencing secret",
        "body_markdown" => "Derived body with SENSITIVE_LINEAGE_SECRET_42",
        "base_revision_id" => orig_rev_id,
        "expected_lock_version" => note_row.lock_version
      })

    assert edit_resp.status == 200
    edited_rev_id = json_body(edit_resp)["revision_id"]

    # Stale concurrent edit using old base_revision_id MUST fail with 409 version_conflict
    stale_edit =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> send_csrf(ctx.bob_token)
      |> json_post("/api/v2/archive/memory-notes/#{note["note_id"]}/edit", %{
        "title" => "Stale overwrite",
        "summary_line" => "stale",
        "body_markdown" => "stale",
        "base_revision_id" => orig_rev_id,
        "expected_lock_version" => note_row.lock_version
      })

    assert stale_edit.status == 409

    # Quarantine the source turn -> BOTH original and edited revisions AND citations MUST be redacted!
    {:ok, alice_cred} = SymmetryControl.Accounts.authenticate_session(ctx.alice_token)

    assert {:ok, _} =
             Quarantine.quarantine(alice_cred, %{
               "schema_version" => "symmetry.v2.archive_quarantine_request",
               "turn_ids" => [turn_id],
               "reason" => "Leak remediation"
             })

    orig_rev = Repo.get!(MemoryRevision, orig_rev_id)
    edited_rev = Repo.get!(MemoryRevision, edited_rev_id)
    assert orig_rev.is_quarantined == true
    assert orig_rev.body_markdown == ""
    assert edited_rev.is_quarantined == true
    assert edited_rev.title == ""
    assert edited_rev.summary_line == ""
    assert edited_rev.body_markdown == ""

    leaked_citations =
      Repo.all(
        from c in MemoryCitation,
          where: c.revision_id in ^[orig_rev_id, edited_rev_id] and (not c.is_quarantined or c.excerpt != "")
      )

    assert leaked_citations == []
  end

  test "inbox surfaces pending approvals, waiting_for_human_runner, steer_unknown, held_for_human, non-expired relevant relays, and relay invites",
       ctx do
    run = run(ctx.instance, ctx.alice, ctx.room_id, %{task_id: ctx.task_id})
    now = DateTime.utc_now()

    Repo.insert_all("approval_requests", [
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        run_id: Ecto.UUID.dump!(run.run_id),
        turn_id: "turn-approval-1",
        status: "pending",
        payload: %{"tool_name" => "bash", "command" => "git push"},
        requested_at: now
      }
    ])

    Repo.insert_all("execution_requests", [
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        task_id: Ecto.UUID.dump!(ctx.task_id),
        kind: "chat_turn",
        disposition: "steer_unknown",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: 99,
        epoch_id: 0,
        state: "pending",
        inserted_at: now,
        updated_at: now
      },
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        task_id: Ecto.UUID.dump!(ctx.task_id),
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "claude_code",
        cause_event_seq: 100,
        epoch_id: 0,
        state: "pending",
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert_all("held_drafts", [
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        run_id: Ecto.UUID.dump!(run.run_id),
        turn_id: "turn-held-1",
        source_room_seq: 1,
        event_seq: 2,
        state: "held_for_human",
        missed_events: [],
        inserted_at: now,
        updated_at: now
      }
    ])

    # Active non-expired relay + expired relay (expired MUST be filtered out!)
    Repo.insert_all("worktree_relay_transfers", [
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        task_id: Ecto.UUID.dump!(ctx.task_id),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        source_instance_id: Ecto.UUID.dump!(ctx.instance.id),
        source_worktree_id: Ecto.UUID.dump!(ctx.worktree_id),
        target_instance_id: Ecto.UUID.dump!(ctx.instance.id),
        candidate_oid: String.duplicate("a", 40),
        file_manifest_sha256: String.duplicate("b", 64),
        manifest: %{"files" => [%{"path" => "src/lock.go", "bytes" => 512}]},
        excluded_paths: [".env"],
        state: "staged",
        expires_at: DateTime.shift(now, hour: 1),
        inserted_at: now,
        updated_at: now
      },
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        task_id: Ecto.UUID.dump!(ctx.task_id),
        workroom_id: Ecto.UUID.dump!(ctx.room_id),
        source_instance_id: Ecto.UUID.dump!(ctx.instance.id),
        source_worktree_id: Ecto.UUID.dump!(ctx.worktree_id),
        target_instance_id: Ecto.UUID.dump!(ctx.instance.id),
        candidate_oid: String.duplicate("f", 40),
        file_manifest_sha256: String.duplicate("e", 64),
        manifest: %{"files" => []},
        excluded_paths: [],
        state: "staged",
        expires_at: DateTime.shift(now, hour: -1),
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert!(%MemoryNote{
      id: Ecto.UUID.generate(),
      project_id: ctx.project_id,
      slug: "worktree-lock-conflict",
      category: "architecture_decision",
      state: "proposed_conflict",
      inserted_at: now,
      updated_at: now
    })

    # P2-04: Alice sends an in-place relay invite targeted by user_id to Bob
    invite_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/workrooms/#{ctx.room_id}/relay-invite", %{
        "target_user_id" => ctx.bob.id,
        "note" => "Please inspect dirty worktree",
        "client_command_id" => "cmd-invite-1"
      })

    assert invite_resp.status == 200
    assert json_body(invite_resp)["driver_transferred"] == false
    assert json_body(invite_resp)["invited_user_id"] == ctx.bob.id

    # Bob sees the targeted human_relay_invite in his inbox, and does NOT see Alice's unrelated staged relay
    bob_inbox = build_conn() |> send_bearer(ctx.bob_token) |> get("/portal/api/inbox") |> json_body()
    assert Enum.any?(bob_inbox["items"], &(&1["kind"] == "human_relay_invite"))
    refute Enum.any?(bob_inbox["items"], &(&1["kind"] == "incoming_relay"))

    resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/inbox")
    assert resp.status == 200
    body = json_body(resp)

    room_items = Enum.filter(body["items"], &(&1["workroom_id"] == ctx.room_id))
    kinds = Enum.map(body["items"], & &1["kind"])
    room_kinds = Enum.map(room_items, & &1["kind"])

    assert body["counts"]["approvals"] >= 1
    assert Enum.count(room_items, &(&1["kind"] == "pending_approval")) == 1
    assert Enum.count(room_items, &(&1["kind"] in ["steer_unknown", "waiting_for_human_runner", "held_for_human"])) == 3
    assert Enum.count(room_items, &(&1["kind"] == "incoming_relay")) == 1
    assert body["counts"]["conflicts"] >= 1

    assert "pending_approval" in room_kinds
    assert "steer_unknown" in room_kinds
    assert "waiting_for_human_runner" in room_kinds
    assert "held_for_human" in room_kinds
    assert "incoming_relay" in room_kinds
    assert "proposed_conflict" in kinds

    approval = Enum.find(room_items, &(&1["kind"] == "pending_approval"))
    assert approval["can_act"] == true
    assert is_binary(approval["approval_id"])
    assert approval["turn_id"] == "turn-approval-1"
  end

  test "board supports ref+title search, pagination, CAS task state updates, and rejects malformed params", ctx do
    create_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/tasks", %{
        "title" => "Portal created task",
        "project_id" => ctx.project_id,
        "default_agent_profile" => "omp",
        "contract" => "Deliver clean portal contract"
      })

    assert create_resp.status == 201
    created = json_body(create_resp)
    assert created["lock_version"] == 1

    # P2-07: Non-string project_id MUST reject with 400 (never fall back to first project)
    bad_proj =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/tasks", %{"title" => "Bad", "project_id" => %{"nested" => true}})

    assert bad_proj.status == 400

    # P2-07: CAS task state update succeeds with current version, rejects stale version with 409
    # and rejects omitted expected_lock_version with 422!
    missing_cas_update =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{created["id"]}/state", %{"state" => "in_progress"})

    assert missing_cas_update.status == 422
    assert json_body(missing_cas_update)["error"] == "invalid_version"

    ok_update =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{created["id"]}/state", %{
        "state" => "in_progress",
        "expected_lock_version" => 1
      })

    assert ok_update.status == 200
    assert json_body(ok_update)["lock_version"] == 2

    stale_update =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> send_csrf(ctx.bob_token)
      |> json_put("/portal/api/tasks/#{created["id"]}/state", %{
        "state" => "done",
        "expected_lock_version" => 1
      })

    assert stale_update.status == 409
    assert json_body(stale_update)["error"] == "version_conflict"

    # P2-06: Server-side search matches task reference (e.g. PROJECT-...-N) AND title
    ref_search =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/board?q=#{URI.encode_www_form(created["reference"])}")

    assert ref_search.status == 200
    assert Enum.map(json_body(ref_search)["tasks"], & &1["id"]) == [created["id"]]

    # P2-08: Pagination returns real has_more + next_cursor
    page1 = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/board?limit=1") |> json_body()
    assert length(page1["tasks"]) == 1
    assert page1["has_more"] == true
    assert page1["next_cursor"] == "1"

    # P2-07: Malformed query filters return 400
    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/board?project_id=not-a-uuid")
           |> Map.fetch!(:status) ==
             400
  end

  test "P1-03, P2-01, P2-07, P2-08: archive detail emits user_id & incarnation_seq, bounded around_turn window, on-demand note history, and reject CAS",
       ctx do
    now = DateTime.utc_now()
    session_id = Ecto.UUID.generate()

    Repo.insert!(%CollectedSession{
      id: session_id,
      instance_id: ctx.instance.id,
      user_id: ctx.alice.id,
      origin_kind: "human",
      project_id: ctx.project_id,
      harness_kind: "codex",
      harness_version: "0.45.0",
      native_session_id: "codex-native-deep",
      origin: "symmetry_run",
      git_branch: "feat/inode-lock",
      title: "Deep session",
      turn_count: 140,
      current_incarnation_seq: 2,
      outcome: "succeeded",
      started_at: now,
      last_activity_at: now
    })

    # Insert turns up to seq 135 on incarnation 2 + turn 1 on old incarnation 1
    Repo.insert!(%CollectedTurn{
      id: Ecto.UUID.generate(),
      session_id: session_id,
      incarnation_seq: 1,
      turn_seq: 1,
      role: "assistant",
      content_text: "Old incarnation 1 content",
      content_sha256: :crypto.hash(:sha256, "old-inc"),
      occurred_at: now,
      ingested_at: now
    })

    for seq <- [1, 50, 130, 135] do
      Repo.insert!(%CollectedTurn{
        id: Ecto.UUID.generate(),
        session_id: session_id,
        incarnation_seq: 2,
        turn_seq: seq,
        role: "assistant",
        content_text: "Turn #{seq} inode detail",
        content_sha256: :crypto.hash(:sha256, "t-#{seq}"),
        occurred_at: now,
        ingested_at: now
      })
    end

    # Detail emits user_id and real incarnation_seq, and around_turn=135 fetches window containing turn 135
    detail_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/sessions/#{session_id}/turns?incarnation=2&around_turn=135")

    assert detail_resp.status == 200
    detail = json_body(detail_resp)
    assert detail["session"]["user_id"] == ctx.alice.id
    assert detail["session"]["incarnation_seq"] == 2
    assert Enum.any?(detail["turns"], &(&1["turn_seq"] == 135))

    # Old incarnation 1 fetch
    inc1_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/sessions/#{session_id}/turns?incarnation=1")

    assert inc1_resp.status == 200
    assert hd(json_body(inc1_resp)["turns"])["content_text"] == "Old incarnation 1 content"

    # P2-07: Out-of-range PG int for incarnation returns 400
    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/archive/sessions/#{session_id}/turns?incarnation=999999999999")
           |> Map.fetch!(:status) == 400

    # P2-07: Malformed filter returns 400
    assert build_conn()
           |> send_bearer(ctx.alice_token)
           |> get("/portal/api/archive/sessions?author=not-a-uuid")
           |> Map.fetch!(:status) == 400

    # P2-08 & P2-07: Dreaming note list omits full revision history; on-demand revisions endpoint loads it;
    # Reject with expected_disposition="proposed" cannot reverse an already-approved revision!
    note_id = Ecto.UUID.generate()
    rev1_id = Ecto.UUID.generate()
    rev2_id = Ecto.UUID.generate()

    Repo.insert!(%MemoryNote{
      id: note_id,
      project_id: ctx.project_id,
      slug: "cas-note",
      category: "repo_gotcha",
      state: "proposed_conflict",
      lock_version: 1,
      inserted_at: now,
      updated_at: now
    })

    Repo.insert!(%MemoryRevision{
      id: rev1_id,
      note_id: note_id,
      project_id: ctx.project_id,
      revision: 1,
      title: "V1",
      summary_line: "S1",
      body_markdown: "B1",
      authored_by_kind: "human",
      human_verified: true,
      disposition: "approved",
      inserted_at: now
    })

    Repo.insert!(%MemoryRevision{
      id: rev2_id,
      note_id: note_id,
      project_id: ctx.project_id,
      revision: 2,
      title: "V2 proposed",
      summary_line: "S2",
      body_markdown: "B2",
      authored_by_kind: "dream_worker",
      human_verified: false,
      disposition: "proposed",
      inserted_at: now
    })

    Repo.update_all(from(n in MemoryNote, where: n.id == ^note_id), set: [current_revision_id: rev1_id])

    list_body = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/memory-notes") |> json_body()
    [listed_note] = list_body["notes"]
    assert listed_note["revision_count"] == 2
    assert listed_note["revisions"] == []
    assert length(listed_note["pending_proposals"]) == 1

    revs_body =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/memory-notes/#{note_id}/revisions?limit=1")
      |> json_body()

    assert length(revs_body["revisions"]) == 1
    assert revs_body["has_more"] == true
    assert revs_body["next_cursor"] == "1"

    revs_page2 =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/memory-notes/#{note_id}/revisions?limit=1&cursor=1")
      |> json_body()

    assert length(revs_page2["revisions"]) == 1
    assert revs_page2["has_more"] == false

    # P2-08: Archive search supports independent `scope=sessions` and `scope=turns`
    scoped_sessions =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/sessions?query=Deep&scope=sessions")

    assert scoped_sessions.status == 200
    assert json_body(scoped_sessions)["turn_hits"] == []

    scoped_turns =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/sessions?query=Deep&scope=turns")

    assert scoped_turns.status == 200
    assert json_body(scoped_turns)["sessions"] == []

    bad_scope =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/archive/sessions?query=Deep&scope=invalid")

    assert bad_scope.status == 400

    # P2-07: Map-valued edit text returns 422 (never raises), and omitted CAS fields reject with 422!
    bad_edit_type =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/archive/memory-notes/#{note_id}/edit", %{
        "title" => %{"not" => "a string"},
        "summary_line" => "ok",
        "body_markdown" => "ok",
        "expected_lock_version" => 1,
        "base_revision_id" => rev1_id
      })

    assert bad_edit_type.status == 422

    missing_cas_pin =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/archive/memory-notes/#{note_id}/pin", %{"pinned" => true})

    assert missing_cas_pin.status == 422

    missing_cas_reject =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/archive/memory-revisions/#{rev2_id}/reject", %{})

    assert missing_cas_reject.status == 422

    # Alice approves rev2; Bob's concurrent stale Reject (expecting disposition="proposed") MUST fail 409!
    assert {:ok, _} =
             Lifecycle.approve(
               elem(SymmetryControl.Accounts.authenticate_session(ctx.alice_token), 1),
               rev2_id,
               %{"expected_lock_version" => 1, "expected_disposition" => "proposed"}
             )

    stale_reject =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> send_csrf(ctx.bob_token)
      |> json_post("/api/v2/archive/memory-revisions/#{rev2_id}/reject", %{
        "expected_lock_version" => 1,
        "expected_disposition" => "proposed"
      })

    assert stale_reject.status == 409
    assert Repo.get!(MemoryRevision, rev2_id).disposition == "approved"
  end

  test "P1-07 & P2-05: real bundle publication classifies executable/inert skills & MCP accurately, presence reflects live socket, absent provenance normalizes to []",
       ctx do
    # Publish a real bundle with:
    # 1. Executable skill (script mode 0755)
    # 2. Inert markdown skill
    # 3. Remote-only HTTP MCP server (inert!)
    # 4. Local stdio MCP server (executable!)
    artifacts = [
      %{
        "id" => "exec-prune-skill",
        "kind" => "skill",
        "scope" => "team",
        "target_path" => ".agents/skills/prune/run.sh",
        "files" => [%{"path" => "run.sh", "mode" => 0o755, "content_base64" => Base.encode64("#!/bin/sh\necho ok\n")}]
      },
      %{
        "id" => "inert-style-skill",
        "kind" => "skill",
        "scope" => "team",
        "target_path" => ".agents/skills/style/SKILL.md",
        "files" => [%{"path" => "SKILL.md", "mode" => 0o644, "content_base64" => Base.encode64("# Style guide\n")}]
      },
      %{
        "id" => "remote-docs-mcp",
        "kind" => "mcp_server",
        "scope" => "team",
        "transport" => "http",
        "target_path" => ".agents/mcp/docs.json",
        "files" => [
          %{
            "path" => "docs.json",
            "mode" => 0o644,
            "content_base64" => Base.encode64(Jason.encode!(%{"url" => "https://docs.example/mcp", "type" => "http"}))
          }
        ]
      },
      %{
        "id" => "local-exec-mcp",
        "kind" => "mcp_server",
        "scope" => "team",
        "transport" => "stdio",
        "target_path" => ".agents/mcp/local.json",
        "files" => [
          %{
            "path" => "local.json",
            "mode" => 0o644,
            "content_base64" => Base.encode64(Jason.encode!(%{"command" => "npx", "args" => ["tool"]}))
          }
        ]
      }
    ]

    pub_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/harness/bundles", build_bundle_publish_body(artifacts, true))

    assert pub_resp.status == 201

    # Submit a real heartbeat WITHOUT optional provenance (stores %{} in entries!) and nested capabilities
    now = DateTime.utc_now()

    Repo.insert_all("instance_harness_status", [
      %{
        instance_id: Ecto.UUID.dump!(ctx.instance.id),
        drift: %{"missing" => []},
        provenance: %{"entries" => %{}},
        harnesses: %{
          "reports" => [
            %{
              "kind" => "codex",
              "installed" => true,
              "version" => "0.45.0",
              "capabilities" => %{"start" => true, "steer_mode" => "unsupported", "readonly_enforcement" => "none"},
              "declared_capabilities" => %{"steer_mode" => "native_mid_turn", "readonly_enforcement" => "os_sandbox"},
              "verified" => %{"executable_resolved" => true, "version_responded" => true, "local_ccc_resolved" => true}
            },
            %{
              "kind" => "claude",
              "installed" => false,
              "capabilities" => %{"start" => false, "steer_mode" => "unsupported", "readonly_enforcement" => "none"}
            }
          ]
        },
        reported_at: now,
        inserted_at: now,
        updated_at: now
      }
    ])

    fleet = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/fleet") |> json_body()

    # Instance is enrolled active, but NOT tracked in Presence -> online MUST be false (disconnected)!
    inst = Enum.find(fleet["instances"], &(&1["instance_id"] == ctx.instance.id))
    assert inst["online"] == false
    assert inst["presence_state"] == "disconnected"
    assert inst["provenance"] == []

    # Track in Presence -> online flips to true!
    {:ok, _ref} = Presence.track(self(), "fleet:#{ctx.alice.team_id}", ctx.instance.id, %{})
    fleet_online = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/fleet") |> json_body()
    inst_online = Enum.find(fleet_online["instances"], &(&1["instance_id"] == ctx.instance.id))
    assert inst_online["online"] == true
    assert inst_online["presence_state"] == "online"

    # Artifact classification matches HarnessArtifacts exactly:
    # - exec-prune-skill & local-exec-mcp -> executable: true, approval_state: "pending"
    # - inert-style-skill & remote-docs-mcp -> executable: false, approval_state: "not_required" (NOT "approved"!)
    arts = Map.new(fleet["current_bundle"]["artifacts"], &{&1["id"], &1})
    assert arts["exec-prune-skill"]["executable"] == true
    assert arts["exec-prune-skill"]["approval_state"] == "pending"
    assert arts["local-exec-mcp"]["executable"] == true
    assert arts["local-exec-mcp"]["approval_state"] == "pending"
    assert arts["inert-style-skill"]["executable"] == false
    assert arts["inert-style-skill"]["approved"] == false
    assert arts["inert-style-skill"]["approval_state"] == "not_required"
    assert arts["remote-docs-mcp"]["executable"] == false
    assert arts["remote-docs-mcp"]["approved"] == false
    assert arts["remote-docs-mcp"]["approval_state"] == "not_required"

    pending_ids = fleet["pending_approvals"] |> Enum.map(& &1["id"]) |> Enum.sort()
    assert pending_ids == ["exec-prune-skill", "local-exec-mcp"]
  end
end
