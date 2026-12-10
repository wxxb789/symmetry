defmodule SymmetryControlWeb.PortalApiTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.MemoryCitation
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Repo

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

  test "portal endpoints reject unauthenticated and non-user-session credentials", ctx do
    assert build_conn() |> get("/portal/api/inbox") |> Map.fetch!(:status) == 401
    assert build_conn() |> send_bearer(ctx.instance_token) |> get("/portal/api/board") |> Map.fetch!(:status) == 403
    assert build_conn() |> send_bearer(ctx.instance_token) |> get("/portal/api/fleet") |> Map.fetch!(:status) == 403
  end

  test "inbox surfaces pending approvals, steer_unknown, held_for_human, relays, dreaming conflicts, and threads", ctx do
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
        manifest: %{"files" => []},
        excluded_paths: [".env"],
        state: "staged",
        expires_at: DateTime.shift(now, hour: 1),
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

    resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/inbox")
    assert resp.status == 200
    body = json_body(resp)

    assert body["user_id"] == ctx.alice.id
    assert body["counts"]["approvals"] == 1
    assert body["counts"]["attention"] == 2
    assert body["counts"]["relays"] == 1
    assert body["counts"]["conflicts"] == 1
    assert body["counts"]["total"] == 5

    kinds = Enum.map(body["items"], & &1["kind"])
    assert "pending_approval" in kinds
    assert "steer_unknown" in kinds
    assert "held_for_human" in kinds
    assert "incoming_relay" in kinds
    assert "proposed_conflict" in kinds

    approval = Enum.find(body["items"], &(&1["kind"] == "pending_approval"))
    assert approval["title"] == "Approval needed · bash"

    # Cross-team isolation: another team's user sees zero items from this team
    {_other_team_id, _outsider, outsider_token} = create_other_team_user!()
    outsider_resp = build_conn() |> send_bearer(outsider_token) |> get("/portal/api/inbox")
    assert outsider_resp.status == 200
    assert json_body(outsider_resp)["counts"]["total"] == 0
  end

  test "board lists, filters, creates tasks/workrooms, updates state, and rejects invalid/cross-team access", ctx do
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
    assert created["title"] == "Portal created task"
    assert created["execution_mode"] == "co_working"
    assert created["default_agent_profile"] == "omp"
    assert is_binary(created["workroom_id"])

    # Update task state
    update_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{created["id"]}/state", %{"state" => "in_progress"})

    assert update_resp.status == 200
    assert json_body(update_resp)["state"] == "in_progress"

    # Invalid state returns 422
    bad_state =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_put("/portal/api/tasks/#{created["id"]}/state", %{"state" => "bogus"})

    assert bad_state.status == 422

    # Filter by state & search
    board_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/board?state=in_progress&q=Portal")

    assert board_resp.status == 200
    board = json_body(board_resp)
    assert Enum.map(board["tasks"], & &1["id"]) == [created["id"]]

    # Invalid project_id filter returns empty list instead of leaking unfiltered tasks
    invalid_proj_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/board?project_id=not-a-uuid")

    assert invalid_proj_resp.status == 200
    assert json_body(invalid_proj_resp)["tasks"] == []

    # Workroom overview returns teammates and relay info, and blocks outsiders
    overview_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> get("/portal/api/workrooms/#{created["workroom_id"]}/overview")

    assert overview_resp.status == 200
    overview = json_body(overview_resp)
    assert overview["title"] == "Portal created task"
    assert length(overview["teammates"]) >= 2

    {_other_team_id, _outsider, outsider_token} = create_other_team_user!()

    assert build_conn()
           |> send_bearer(outsider_token)
           |> get("/portal/api/workrooms/#{created["workroom_id"]}/overview")
           |> Map.fetch!(:status) == 404

    assert build_conn()
           |> send_bearer(outsider_token)
           |> send_csrf(outsider_token)
           |> json_put("/portal/api/tasks/#{created["id"]}/state", %{"state" => "done"})
           |> Map.fetch!(:status) == 404
  end

  test "archive sessions browse, FTS search with safe offset-spans, turn quarantine redaction, and memory pinning", ctx do
    now = DateTime.utc_now()
    session_id = Ecto.UUID.generate()
    turn1_id = Ecto.UUID.generate()
    turn2_id = Ecto.UUID.generate()

    Repo.insert!(%CollectedSession{
      id: session_id,
      instance_id: ctx.instance.id,
      user_id: ctx.alice.id,
      origin_kind: "human",
      project_id: ctx.project_id,
      harness_kind: "codex",
      harness_version: "0.45.0",
      native_session_id: "codex-native-1",
      origin: "symmetry_run",
      git_branch: "feat/inode-lock",
      title: "Kernel inode lock investigation",
      turn_count: 2,
      current_incarnation_seq: 1,
      outcome: "succeeded",
      started_at: now,
      last_activity_at: now
    })

    Repo.insert!(%CollectedTurn{
      id: turn1_id,
      session_id: session_id,
      incarnation_seq: 1,
      turn_seq: 1,
      role: "assistant",
      tool_name: "write_file",
      files_touched: ["daemon/internal/workspace/lock.go"],
      files_touched_text: "daemon/internal/workspace/lock.go",
      content_text: "Resolved kernel inode st_dev and st_ino lock identity cleanly.",
      content_sha256: :crypto.hash(:sha256, "turn1"),
      occurred_at: now,
      ingested_at: now
    })

    Repo.insert!(%CollectedTurn{
      id: turn2_id,
      session_id: session_id,
      incarnation_seq: 1,
      turn_seq: 2,
      role: "assistant",
      tool_name: "bash",
      files_touched: ["secret.env"],
      files_touched_text: "secret.env",
      content_text: "SECRET_TOKEN_SHOULD_NOT_LEAK",
      content_sha256: :crypto.hash(:sha256, "turn2"),
      is_quarantined: true,
      occurred_at: now,
      ingested_at: now
    })

    # Browse sessions
    browse_resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions?harness=codex")
    assert browse_resp.status == 200
    browse = json_body(browse_resp)
    assert browse["mode"] == "browse"
    assert Enum.map(browse["sessions"], & &1["session_id"]) == [session_id]

    # Invalid author UUID returns empty list (never leaks unfiltered sessions)
    bad_author_resp =
      build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions?author=not-a-uuid")

    assert bad_author_resp.status == 200
    assert json_body(bad_author_resp)["sessions"] == []

    # FTS search returns safe offset-span snippets without leaking quarantined turns
    search_resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions?query=inode")
    assert search_resp.status == 200
    search = json_body(search_resp)
    assert search["mode"] == "search"
    assert length(search["turn_hits"]) == 1
    hit = hd(search["turn_hits"])
    assert hit["turn_id"] == turn1_id
    assert is_binary(hit["snippet"]["text"])
    assert [[start_idx, end_idx]] = hit["snippet"]["match_spans"]
    assert String.slice(hit["snippet"]["text"], start_idx, end_idx - start_idx) == "inode"

    # Session turns redact quarantined turn content/tool/files
    turns_resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/sessions/#{session_id}/turns")
    assert turns_resp.status == 200
    turns_body = json_body(turns_resp)
    assert length(turns_body["turns"]) == 2
    quarantined = Enum.find(turns_body["turns"], &(&1["turn_id"] == turn2_id))
    assert quarantined["is_quarantined"] == true
    assert quarantined["content_text"] == ""
    assert quarantined["tool_name"] == nil
    assert quarantined["files_touched"] == []

    # Team Dreaming Memory listing + citations + pinning
    note_id = Ecto.UUID.generate()
    rev_id = Ecto.UUID.generate()

    Repo.insert!(%MemoryNote{
      id: note_id,
      project_id: ctx.project_id,
      slug: "inode-lock-invariant",
      category: "architecture_decision",
      state: "active",
      inserted_at: now,
      updated_at: now
    })

    Repo.insert!(%MemoryRevision{
      id: rev_id,
      note_id: note_id,
      project_id: ctx.project_id,
      revision: 1,
      title: "Inode lock invariant",
      summary_line: "Key locks on st_dev and st_ino.",
      body_markdown: "Never use lexical paths.",
      authored_by_kind: "human",
      human_verified: true,
      disposition: "approved",
      inserted_at: now
    })

    Repo.update_all(
      from(n in MemoryNote, where: n.id == ^note_id),
      set: [current_revision_id: rev_id]
    )

    Repo.insert!(%MemoryCitation{
      revision_id: rev_id,
      turn_id: turn1_id,
      session_id: session_id,
      incarnation_seq: 1,
      turn_seq: 1,
      excerpt: "Resolved kernel st_dev and st_ino lock identity cleanly."
    })

    notes_resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/archive/memory-notes")
    assert notes_resp.status == 200
    [note] = json_body(notes_resp)["notes"]
    assert note["note_id"] == note_id
    assert note["pinned"] == false
    assert length(note["current_revision"]["citations"]) == 1

    pin_resp =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/portal/api/archive/memory-notes/#{note_id}/pin", %{"pinned" => true})

    assert pin_resp.status == 200
    assert json_body(pin_resp)["pinned"] == true

    # Cross-team isolation on sessions, turns, memory notes, and pinning
    {_other_team_id, _outsider, outsider_token} = create_other_team_user!()

    assert build_conn()
           |> send_bearer(outsider_token)
           |> get("/portal/api/archive/sessions/#{session_id}/turns")
           |> Map.fetch!(:status) == 404

    assert build_conn()
           |> send_bearer(outsider_token)
           |> send_csrf(outsider_token)
           |> json_post("/portal/api/archive/memory-notes/#{note_id}/pin", %{"pinned" => false})
           |> Map.fetch!(:status) == 404
  end

  test "fleet overview projects instances, capability matrix, pending executable approvals, and merge proposals", ctx do
    now = DateTime.utc_now()
    bundle_id = Ecto.UUID.generate()
    team_bin = Ecto.UUID.dump!(ctx.alice.team_id)

    Repo.insert_all("harness_bundle_revisions", [
      %{
        id: Ecto.UUID.dump!(bundle_id),
        team_id: team_bin,
        revision: 7,
        bundle_oid: String.duplicate("c", 40),
        manifest_sha256: String.duplicate("d", 64),
        origin: "git",
        note: "Add prune skill",
        executable_change: true,
        manifest: %{
          "artifacts" => [
            %{
              "id" => "worktree-gc-prune",
              "kind" => "executable_skill",
              "scope" => "team",
              "target_path" => ".agents/skills/prune",
              "content_sha256" => String.duplicate("e", 64),
              "executable" => true
            }
          ]
        },
        inserted_at: now
      }
    ])

    Repo.insert_all("instance_harness_status", [
      %{
        instance_id: Ecto.UUID.dump!(ctx.instance.id),
        bundle_revision_id: Ecto.UUID.dump!(bundle_id),
        manifest_sha256: String.duplicate("d", 64),
        drift: %{"merge_required" => ["~/.codex/config.toml"]},
        provenance: %{
          "entries" => [
            %{"artifact_id" => "codex-mcp", "target_path" => "~/.codex/config.toml", "status" => "merge_required"}
          ]
        },
        harnesses: %{
          "reports" => [
            %{"kind" => "codex", "transport" => "RPC", "steer_mode" => "native_mid_turn", "readonly_mode" => true}
          ]
        },
        reported_at: now,
        inserted_at: now,
        updated_at: now
      }
    ])

    Repo.insert_all("harness_merge_proposals", [
      %{
        id: Ecto.UUID.dump!(Ecto.UUID.generate()),
        team_id: team_bin,
        instance_id: Ecto.UUID.dump!(ctx.instance.id),
        proposal_id: "prop-portal-1",
        artifact_id: "codex-mcp",
        target_path: "~/.codex/config.toml",
        manifest_sha256: String.duplicate("d", 64),
        content_sha256: String.duplicate("e", 64),
        base_content_sha256: String.duplicate("f", 64),
        unified_diff: "--- a/config.toml\n+++ b/config.toml\n@@ -1,1 +1,2 @@\n [mcp]\n+symmetry = true",
        preview_sha256: String.duplicate("1", 64),
        state: "pending",
        inserted_at: now,
        updated_at: now
      }
    ])

    resp = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/fleet")
    assert resp.status == 200
    fleet = json_body(resp)

    inst = Enum.find(fleet["instances"], &(&1["instance_id"] == ctx.instance.id))
    assert inst
    assert inst["hostname"] == "alice-dev01"
    assert inst["bundle_revision"] == 7
    assert inst["drift_count"] == 1
    assert length(inst["harnesses"]) == 1
    assert length(fleet["pending_approvals"]) == 1
    assert length(fleet["merge_proposals"]) == 1

    # Cross-team isolation on fleet
    {_other_team_id, _outsider, outsider_token} = create_other_team_user!()
    outsider_fleet = build_conn() |> send_bearer(outsider_token) |> get("/portal/api/fleet")
    assert outsider_fleet.status == 200
    assert json_body(outsider_fleet)["instances"] == []
    assert json_body(outsider_fleet)["merge_proposals"] == []
  end
end
