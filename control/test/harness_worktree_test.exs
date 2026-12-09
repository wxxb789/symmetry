defmodule SymmetryControlWeb.HarnessWorktreeTest do
  use SymmetryControl.AuthCase, async: false

  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  @manifest "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
  @digest "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
  @local_id String.duplicate("a", 64)
  @local_id_alt String.duplicate("b", 64)

  defp identity do
    user = user()
    {instance, token} = instance(user)
    %{user: user, instance: instance, token: token}
  end

  defp session(conn, user) do
    {_session, raw} = session_token(user)
    conn |> send_cookie(Settings.session_cookie_name(), raw) |> send_csrf(raw)
  end

  defp registration_body(instance_id, local_id, fs_digest) do
    %{
      "schema_version" => "symmetry.v2.worktree_registration",
      "instance_id" => instance_id,
      "worktree_id" => local_id,
      "git_dir_fs_id" => fs_digest,
      "toplevel_fs_id" => "ino:toplevel",
      "git_common_dir_fs_id" => fs_digest,
      "toplevel" => "/src/symmetry",
      "git_dir" => "/src/symmetry/.git",
      "display_path" => "/src/symmetry",
      "read_only" => %{"branch" => "main", "head" => "", "dirty" => false, "changed_paths" => 0}
    }
  end

  defp register(conn, identity, local_id, fs_digest) do
    conn
    |> send_bearer(identity.token)
    |> json_put(
      "/api/v2/instances/#{identity.instance.id}/worktrees/#{local_id}",
      registration_body(identity.instance.id, local_id, fs_digest)
    )
  end

  defp heartbeat_body(instance_id, local_ids, harness \\ %{}) do
    %{
      "schema_version" => "symmetry.v2.worktree_heartbeat",
      "instance_id" => instance_id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" =>
        Enum.map(local_ids, fn local_id ->
          %{
            "local_worktree_id" => local_id,
            "claim" => %{"state" => "unclaimed"},
            "read_only" => %{"branch" => "main", "head" => "", "dirty" => true, "changed_paths" => 2}
          }
        end),
      "harnesses" => [],
      "harness" =>
        Map.merge(
          %{
            "drift" => %{
              "missing" => [],
              "modified" => ["skill-a"],
              "untracked" => [],
              "pending_approval" => [],
              "merge_required" => []
            },
            "pending_merge_proposals" => 0
          },
          harness
        )
    }
  end

  defp artifact(kind \\ "skill") do
    %{
      "id" => "skill-review",
      "kind" => kind,
      "scope" => "team",
      "target_path" => "~/.agents/skills/team--review",
      "transport" => "skill_directory",
      "mixed_config" => false,
      "managed_keys" => [],
      "content_sha256" => @digest,
      "files" => [
        %{"path" => "SKILL.md", "mode" => 420, "content_base64" => "IyBSZXZpZXcK"},
        %{"path" => "run.sh", "mode" => 493, "content_base64" => "IyEvYmluL3NoCg=="}
      ]
    }
  end

  defp publish_body(executable? \\ true) do
    %{
      "schema_version" => "symmetry.v2.harness_bundle_publish",
      "executable_change_acknowledged" => executable?,
      "note" => "test revision",
      "revision" => %{
        "manifest_sha256" => @manifest,
        "git_commit_oid" => "cfaf081c00000000000000000000000000000000",
        "artifacts" => [artifact()]
      }
    }
  end

  test "one physical identity collapses aliases into a single Control worktree", %{conn: conn} do
    identity = identity()

    first = register(conn, identity, @local_id, "dev:2049/ino:42")
    assert first.status == 201
    body = json_body(first)
    assert body["outcome"] == "created"
    assert body["local_worktree_id"] == @local_id
    assert body["state"] == "unclaimed"

    replay = register(conn, identity, @local_id, "dev:2049/ino:42")
    assert replay.status == 200
    assert json_body(replay)["outcome"] == "updated"
    assert json_body(replay)["worktree_id"] == body["worktree_id"]

    conflicting = register(conn, identity, @local_id_alt, "dev:2049/ino:42")
    assert conflicting.status == 409
    assert json_body(conflicting)["error"] == "worktree_identity_conflict"

    count =
      Repo.aggregate(
        from(w in "worktrees", where: w.instance_id == ^Ecto.UUID.dump!(identity.instance.id)),
        :count
      )

    assert count == 1
  end

  test "registration rejects a path payload that disagrees with the URL", %{conn: conn} do
    identity = identity()

    response =
      conn
      |> send_bearer(identity.token)
      |> json_put(
        "/api/v2/instances/#{identity.instance.id}/worktrees/#{@local_id}",
        registration_body(identity.instance.id, @local_id_alt, "dev:1/ino:1")
      )

    assert response.status == 409
    assert json_body(response)["error"] == "worktree_payload_path_mismatch"
  end

  test "heartbeat stores drift and provenance and rejects an unregistered worktree", %{conn: conn} do
    identity = identity()
    assert register(conn, identity, @local_id, "dev:1/ino:1").status == 201

    body =
      heartbeat_body(identity.instance.id, [@local_id], %{
        "bundle_revision_id" => Ecto.UUID.generate(),
        "manifest_sha256" => @manifest,
        "provenance" => [
          %{
            "artifact_id" => "skill-review",
            "kind" => "skill",
            "scope" => "team",
            "target_path" => "~/.agents/skills/team--review",
            "bundle_revision_id" => Ecto.UUID.generate(),
            "content_sha256" => @digest,
            "received_at" => DateTime.to_iso8601(DateTime.utc_now()),
            "summary" => "skill-review installed"
          }
        ]
      })

    response =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/heartbeat", body)

    assert response.status == 200
    ack = json_body(response)
    assert ack["schema_version"] == "symmetry.v2.worktree_heartbeat_ack"
    assert ack["registered_worktrees"] == 1

    drift =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/drift")

    assert drift.status == 200
    payload = json_body(drift)
    assert payload["clean"] == false
    assert payload["drift"]["modified"] == ["skill-a"]
    assert [%{"artifact_id" => "skill-review"}] = payload["provenance"]

    unknown = heartbeat_body(identity.instance.id, [@local_id_alt])

    missing =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/heartbeat", unknown)

    assert missing.status == 404
    assert json_body(missing)["error"] == "worktree_not_registered"
  end

  test "at most one writer owns a worktree and only the same owner may release it", %{conn: conn} do
    identity = identity()
    assert register(conn, identity, @local_id, "dev:1/ino:1").status == 201
    run = run(identity.instance)

    claim = %{
      "schema_version" => "symmetry.v2.worktree_claim",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-1",
      "access_mode" => "writer"
    }

    first =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", claim)

    assert first.status == 200
    assert json_body(first)["state"] == "writer"

    retained =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", claim)

    assert retained.status == 200
    assert json_body(retained)["outcome"] == "retained"

    other_run = run(identity.instance)

    taken =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims",
        Map.put(claim, "owner_run_id", other_run.run_id)
      )

    assert taken.status == 409
    assert json_body(taken)["error"] == "worktree_claim_conflict"

    release = %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-1",
      "stop_proof" => %{"wait_stopped" => true, "os_mechanism" => "windows_job_object"}
    }

    foreign =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims/release",
        Map.put(release, "owner_run_id", other_run.run_id)
      )

    assert foreign.status == 409

    released =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims/release", release)

    assert released.status == 200
    assert json_body(released)["state"] == "unclaimed"

    turn_completion =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims/release",
        update_in(release, ["stop_proof"], &Map.put(&1, "wait_stopped", false))
      )

    assert turn_completion.status == 400
    assert json_body(turn_completion)["code"] == "schema_invalid"
  end

  test "bundle publication is immutable and rejects unacknowledged executable changes", %{conn: conn} do
    identity = identity()

    rejected =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(false))

    assert rejected.status == 409
    assert json_body(rejected)["error"] == "executable_config_change_unacknowledged"

    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert created.status == 201
    bundle = json_body(created)["bundle"]
    assert bundle["manifest_sha256"] == @manifest
    assert bundle["revision"] == 1
    assert [%{"id" => "skill-review"}] = bundle["artifacts"]

    replay = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert replay.status == 200
    assert json_body(replay)["bundle"]["revision_id"] == bundle["revision_id"]

    current =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/bundle")

    assert current.status == 200
    assert json_body(current)["bundle"]["revision_id"] == bundle["revision_id"]
  end

  test "an executable artifact needs the exact content digest approval", %{conn: conn} do
    identity = identity()
    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert created.status == 201

    approval = %{
      "schema_version" => "symmetry.v2.harness_approval",
      "artifact_id" => "skill-review",
      "content_sha256" => @digest,
      "executable_change_acknowledged" => true
    }

    wrong_digest =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/approvals",
        Map.put(approval, "content_sha256", String.duplicate("d", 64))
      )

    assert wrong_digest.status == 409
    assert json_body(wrong_digest)["error"] == "artifact_not_in_bundle"

    unacknowledged =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/approvals",
        Map.put(approval, "executable_change_acknowledged", false)
      )

    assert unacknowledged.status == 409

    approved =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/instances/#{identity.instance.id}/harness/approvals", approval)

    assert approved.status == 200
    assert [%{"artifact_id" => "skill-review", "content_sha256" => @digest}] = json_body(approved)["approvals"]

    listed =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/approvals")

    assert listed.status == 200
    assert length(json_body(listed)["approvals"]) == 1
  end

  test "a mixed-config merge proposal requires explicit user consent", %{conn: conn} do
    identity = identity()

    proposal = %{
      "schema_version" => "symmetry.v2.harness_merge_proposal",
      "proposal_id" => "proposal-1",
      "artifact_id" => "rule-a",
      "target_path" => "/home/dev/.codex/config.toml",
      "bundle_revision_id" => Ecto.UUID.generate(),
      "manifest_sha256" => @manifest,
      "content_sha256" => @digest,
      "unified_diff" => "--- a\n+++ b\n",
      "managed_keys" => ["model"]
    }

    submitted =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals", proposal)

    assert submitted.status == 201
    assert json_body(submitted)["state"] == "pending"

    declined = %{"schema_version" => "symmetry.v2.harness_proposal_consent", "consent" => false}

    rejected =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/merge-proposals/proposal-1/consent", declined)

    assert rejected.status == 400
    assert json_body(rejected)["code"] == "schema_invalid"

    consent = %{"schema_version" => "symmetry.v2.harness_proposal_consent", "consent" => true}

    consented =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/merge-proposals/proposal-1/consent", consent)

    assert consented.status == 200
    assert json_body(consented)["state"] == "consented"

    replay =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/merge-proposals/proposal-1/consent", consent)

    assert replay.status == 200
    assert json_body(replay)["state"] == "consented"
  end

  test "instance credentials cannot publish bundles and drift needs a heartbeat", %{conn: conn} do
    identity = identity()

    forbidden =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/harness/bundles", publish_body())

    assert forbidden.status == 403

    missing =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/drift")

    assert missing.status == 404
    assert json_body(missing)["error"] == "harness_status_missing"
  end

  test "a malformed registration body is rejected before any write", %{conn: conn} do
    identity = identity()

    duplicate =
      ~s({"schema_version":"symmetry.v2.worktree_registration","schema_version":"symmetry.v2.worktree_registration"})

    response =
      conn
      |> send_bearer(identity.token)
      |> raw_put("/api/v2/instances/#{identity.instance.id}/worktrees/#{@local_id}", duplicate)

    assert response.status == 400
    assert json_body(response)["code"] == "duplicate_key"
  end

  defp raw_put(conn, path, body) do
    conn
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> Phoenix.ConnTest.dispatch(SymmetryControlWeb.Endpoint, :put, path, body)
  end
end
