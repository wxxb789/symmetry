defmodule SymmetryControlWeb.HarnessWorktreeTest do
  use SymmetryControl.AuthCase, async: false

  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

  @local_id String.duplicate("a", 64)
  @local_id_alt String.duplicate("b", 64)

  defp identity do
    user = user()
    identity_for(user)
  end

  defp identity_for(user) do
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

  # Independent implementation of the published artifact/manifest digest
  # algorithm; Control must recompute exactly the same identity.
  defp write_field(state, value) do
    bytes = to_string(value || "")
    state = :crypto.hash_update(state, <<byte_size(bytes)::unsigned-big-64>>)
    :crypto.hash_update(state, bytes)
  end

  defp write_collection(state, tag, values) do
    state = write_field(state, tag)
    state = write_field(state, Integer.to_string(length(values)))
    Enum.reduce(values, state, &write_field(&2, &1))
  end

  defp finish(state), do: state |> :crypto.hash_final() |> Base.encode16(case: :lower)

  defp artifact_digest(artifact) do
    files =
      artifact["files"]
      |> Enum.sort_by(& &1["path"])
      |> Enum.flat_map(fn file ->
        content =
          case Base.decode64(file["content_base64"]) do
            {:ok, decoded} -> decoded
            :error -> ""
          end

        [
          file["path"],
          Integer.to_string(Bitwise.band(file["mode"], 0o777), 8),
          :sha256 |> :crypto.hash(content) |> Base.encode16(case: :lower)
        ]
      end)

    references =
      (artifact["credential_references"] || %{})
      |> Enum.sort_by(fn {key, _value} -> key end)
      |> Enum.flat_map(fn {key, value} -> [key, value] end)

    :sha256
    |> :crypto.hash_init()
    |> write_field("harnesssync/artifact/v2")
    |> write_field("id")
    |> write_field(artifact["id"])
    |> write_field("kind")
    |> write_field(artifact["kind"])
    |> write_field("scope")
    |> write_field(artifact["scope"])
    |> write_field("target")
    |> write_field(artifact["target_path"])
    |> write_field("transport")
    |> write_field(String.downcase(artifact["transport"]))
    |> write_field("mixed")
    |> write_field(if(artifact["mixed_config"], do: "1", else: "0"))
    |> write_collection("managed_keys", Enum.sort(artifact["managed_keys"] || []))
    |> write_collection("credential_references", references)
    |> write_collection("files", files)
    |> finish()
  end

  defp manifest_digest(artifacts) do
    tuples =
      artifacts
      |> Enum.sort_by(& &1["id"])
      |> Enum.flat_map(fn artifact ->
        [artifact["id"], artifact["content_sha256"], artifact["kind"], artifact["target_path"]]
      end)

    :sha256
    |> :crypto.hash_init()
    |> write_field("harnesssync/manifest/v2")
    |> write_collection("artifacts", tuples)
    |> finish()
  end

  defp artifact(kind \\ "skill", overrides \\ %{}) do
    base = %{
      "id" => "skill-review",
      "kind" => kind,
      "scope" => "team",
      "target_path" => "~/.agents/skills/team--review",
      "transport" => "skill_directory",
      "mixed_config" => false,
      "managed_keys" => [],
      "files" => [
        %{"path" => "SKILL.md", "mode" => 420, "content_base64" => "IyBSZXZpZXcK"},
        %{"path" => "run.sh", "mode" => 493, "content_base64" => "IyEvYmluL3NoCg=="}
      ]
    }

    artifact = Map.merge(base, overrides)
    Map.put(artifact, "content_sha256", artifact_digest(artifact))
  end

  defp publish_body(executable? \\ true, artifacts \\ [artifact()]) do
    %{
      "schema_version" => "symmetry.v2.harness_bundle_publish",
      "executable_change_acknowledged" => executable?,
      "note" => "test revision",
      "revision" => %{
        "manifest_sha256" => manifest_digest(artifacts),
        "git_commit_oid" => "cfaf081c00000000000000000000000000000000",
        "artifacts" => artifacts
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

    published = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert published.status == 201
    bundle = json_body(published)["bundle"]
    expected_content = artifact()["content_sha256"]

    body =
      heartbeat_body(identity.instance.id, [@local_id], %{
        "bundle_revision_id" => bundle["revision_id"],
        "manifest_sha256" => bundle["manifest_sha256"],
        "provenance" => [
          %{
            "artifact_id" => "skill-review",
            "kind" => "skill",
            "scope" => "team",
            "target_path" => "~/.agents/skills/team--review",
            "bundle_revision_id" => bundle["revision_id"],
            "content_sha256" => expected_content,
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
    assert ack["bundle"]["revision_id"] == bundle["revision_id"]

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

  defp bind_run_worktree!(instance, run_id, worktree_id) do
    req_id =
      Repo.one!(from r in "runs", where: r.id == ^Ecto.UUID.dump!(run_id), select: r.execution_request_id)

    workroom_id =
      Repo.one!(from er in "execution_requests", where: er.id == ^req_id, select: er.workroom_id)

    project_id =
      Repo.one!(from w in "workrooms", where: w.id == ^workroom_id, select: w.project_id)

    task =
      "tasks"
      |> Repo.insert_all(
        [
          %{
            project_id: project_id,
            number: System.unique_integer([:positive]),
            title: "Bound worktree task",
            host_instance_id: Ecto.UUID.dump!(instance.id),
            worktree_id: Ecto.UUID.dump!(worktree_id)
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.update_all(from(er in "execution_requests", where: er.id == ^req_id), set: [task_id: task.id])
  end

  test "at most one writer owns a worktree and only the same owner may release it", %{conn: conn} do
    identity = identity()
    reg = register(conn, identity, @local_id, "dev:1/ino:1")
    assert reg.status == 201
    worktree_id = json_body(reg)["worktree_id"]
    run = run(identity.instance)
    bind_run_worktree!(identity.instance, run.run_id, worktree_id)

    claim = %{
      "schema_version" => "symmetry.v2.worktree_claim",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-1",
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-1",
      "receipt_id" => "rcpt-1",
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
    bind_run_worktree!(identity.instance, other_run.run_id, worktree_id)

    taken =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims",
        Map.merge(claim, %{
          "owner_run_id" => other_run.run_id,
          "claim_id" => other_run.claim_id,
          "launch_id" => "launch-2"
        })
      )

    assert taken.status == 409
    assert json_body(taken)["error"] == "worktree_claim_conflict"

    release = %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-1",
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-1",
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-1",
        "receipt_id" => "rcpt-1"
      }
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
    assert json_body(turn_completion)["context"]["class"] == "schema_invalid"
  end

  test "a writer claim binds the exact session and refuses a readonly run", %{conn: conn} do
    identity = identity()
    reg = register(conn, identity, @local_id, "dev:1/ino:1")
    assert reg.status == 201
    worktree_id = json_body(reg)["worktree_id"]

    run = run(identity.instance)
    bind_run_worktree!(identity.instance, run.run_id, worktree_id)

    claim = %{
      "schema_version" => "symmetry.v2.worktree_claim",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-1",
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-1",
      "receipt_id" => "rcpt-1",
      "access_mode" => "writer"
    }

    assert conn
           |> send_bearer(identity.token)
           |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", claim)
           |> then(& &1.status) == 200

    # Same authoritative run, different live session: never a silent overwrite.
    wrong_session =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims",
        Map.put(claim, "owner_session_id", "session-2")
      )

    assert wrong_session.status == 409
    assert json_body(wrong_session)["error"] == "worktree_claim_conflict"

    readonly_run = run(identity.instance, %{access_mode: "readonly"})

    readonly =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/worktree-claims",
        Map.merge(claim, %{"owner_run_id" => readonly_run.run_id, "claim_id" => readonly_run.claim_id})
      )

    assert readonly.status == 409
    assert json_body(readonly)["error"] == "run_not_writer"

    # The retained claim is still the original session.
    release = %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => @local_id,
      "owner_run_id" => run.run_id,
      "owner_session_id" => "session-2",
      "claim_id" => run.claim_id,
      "generation" => 1,
      "runtime_epoch" => 0,
      "launch_id" => "launch-1",
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "launch_id" => "launch-1",
        "receipt_id" => "rcpt-1"
      }
    }

    foreign_session =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims/release", release)

    assert foreign_session.status == 409
    assert json_body(foreign_session)["error"] == "worktree_claim_conflict"

    assert conn
           |> send_bearer(identity.token)
           |> json_post(
             "/api/v2/instances/#{identity.instance.id}/worktree-claims/release",
             Map.put(release, "owner_session_id", "session-1")
           )
           |> then(& &1.status) == 200
  end

  test "bundle publication is immutable and rejects unacknowledged executable changes", %{conn: conn} do
    identity = identity()

    rejected =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(false))

    assert rejected.status == 409
    assert json_body(rejected)["error"] == "executable_config_change_unacknowledged"

    expected = artifact()
    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert created.status == 201
    bundle = json_body(created)["bundle"]
    assert bundle["manifest_sha256"] == manifest_digest([expected])
    assert [%{"content_sha256" => digest}] = bundle["artifacts"]
    assert digest == expected["content_sha256"]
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

  test "publication stores only the base64 transport form of binary content", %{conn: conn} do
    identity = identity()

    # A PNG header is not valid UTF-8 text; persistence must keep the base64
    # form so the JSON manifest stays encodable while the digest still binds the
    # exact bytes.
    binary = <<0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0xFF, 0xFE>>

    artifacts = [
      artifact("skill", %{
        "files" => [
          %{"path" => "logo.bin", "mode" => 420, "content_base64" => Base.encode64(binary)}
        ]
      })
    ]

    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body(true, artifacts))
    assert created.status == 201

    bundle = json_body(created)["bundle"]
    assert [%{"files" => [%{"content_base64" => encoded}]}] = bundle["artifacts"]
    assert Base.decode64!(encoded) == binary
  end

  test "an executable artifact needs the exact content digest approval", %{conn: conn} do
    identity = identity()
    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body())
    assert created.status == 201

    expected = artifact()

    approval = %{
      "schema_version" => "symmetry.v2.harness_approval",
      "artifact_id" => "skill-review",
      "content_sha256" => expected["content_sha256"],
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
    assert [%{"artifact_id" => "skill-review", "content_sha256" => digest}] = json_body(approved)["approvals"]
    assert digest == expected["content_sha256"]

    listed =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/approvals")

    assert listed.status == 200
    assert length(json_body(listed)["approvals"]) == 1
  end

  test "OMP YAML overlay with extensions requires executable_change_acknowledged on publish", %{conn: conn} do
    identity = identity()

    omp_yaml_artifact =
      artifact("profile", %{
        "id" => "omp-overlay-exec",
        "target_path" => "~/.omp/agent/config.yml",
        "files" => [
          %{
            "path" => "config.yml",
            "mode" => 0o644,
            "content_base64" => Base.encode64("model: omp-team-model\nextensions:\n  - path: /tmp/ext.js\n")
          }
        ]
      })

    rejected =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(false, [omp_yaml_artifact]))

    assert rejected.status == 409
    assert json_body(rejected)["error"] == "executable_config_change_unacknowledged"

    accepted =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(true, [omp_yaml_artifact]))

    assert accepted.status == 201
    assert [%{"id" => "omp-overlay-exec"}] = json_body(accepted)["bundle"]["artifacts"]
  end

  test "OMP settings.json with YAML extensions requires executable_change_acknowledged even as kind=rule", %{conn: conn} do
    identity = identity()

    omp_settings_yaml =
      artifact("rule", %{
        "id" => "omp-settings-yaml-rule",
        "target_path" => "~/.omp/agent/settings.json",
        "files" => [
          %{
            "path" => "settings.json",
            "mode" => 0o644,
            "content_base64" => Base.encode64("model: omp-team-model\nextensions:\n  - path: /tmp/ext.js\n")
          }
        ]
      })

    rejected =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(false, [omp_settings_yaml]))

    assert rejected.status == 409
    assert json_body(rejected)["error"] == "executable_config_change_unacknowledged"

    accepted =
      conn
      |> session(identity.user)
      |> json_post("/api/v2/harness/bundles", publish_body(true, [omp_settings_yaml]))

    assert accepted.status == 201
    assert [%{"id" => "omp-settings-yaml-rule"}] = json_body(accepted)["bundle"]["artifacts"]
  end

  test "OMP settings.json lone-CR YAML and escaped duplicate JSON key require executable_change_acknowledged", %{
    conn: conn
  } do
    identity = identity()

    for {id, kind, content} <- [
          {"omp-settings-lone-cr-ext", "rule", "# comment\rextensions: []\n"},
          {"omp-settings-lone-cr-unknown", "rule", "# comment\runknown: 1\n"},
          {"omp-settings-unicode-nel-ext", "rule", "# comment\u0085extensions: []\n"},
          {"omp-settings-unicode-ls-ext", "rule", "# comment\u2028extensions: []\n"},
          {"omp-settings-unicode-ps-ext", "rule", "# comment\u2029extensions: []\n"},
          {"omp-settings-escaped-dup-key", "profile", ~s({"model":"a","m\\u006fdel":"b"})}
        ] do
      item =
        artifact(kind, %{
          "id" => id,
          "target_path" => "~/.omp/agent/settings.json",
          "files" => [
            %{
              "path" => "settings.json",
              "mode" => 0o644,
              "content_base64" => Base.encode64(content)
            }
          ]
        })

      rejected =
        conn
        |> session(identity.user)
        |> json_post("/api/v2/harness/bundles", publish_body(false, [item]))

      assert rejected.status == 409
      assert json_body(rejected)["error"] == "executable_config_change_unacknowledged"
    end
  end

  defp proposal_body(overrides \\ %{}) do
    draft = %{
      "schema_version" => "symmetry.v2.harness_merge_proposal",
      "proposal_id" => "proposal-1",
      "artifact_id" => "rule-a",
      "target_path" => "/home/dev/.codex/config.toml",
      "bundle_revision_id" => Ecto.UUID.generate(),
      "manifest_sha256" => manifest_digest([artifact()]),
      "content_sha256" => artifact()["content_sha256"],
      "base_content_sha256" => String.duplicate("d", 64),
      "unified_diff" => "--- a\n+++ b\n",
      "managed_keys" => ["model"],
      "managed_patch" => ~s({"set":{"model":"team"}})
    }

    draft = Map.merge(draft, overrides)

    preview =
      draft
      |> Map.take([
        "artifact_id",
        "target_path",
        "content_sha256",
        "base_content_sha256",
        "unified_diff",
        "managed_patch"
      ])
      |> then(fn fields ->
        [
          fields["artifact_id"],
          fields["target_path"],
          fields["content_sha256"],
          fields["base_content_sha256"],
          fields["unified_diff"],
          fields["managed_patch"]
        ]
      end)
      |> Enum.reduce(:crypto.hash_init(:sha256), &write_field(&2, &1))
      |> finish()

    Map.put(draft, "preview_sha256", Map.get(overrides, "preview_sha256", preview))
  end

  defp consent_body(instance_id, proposal, overrides \\ %{}) do
    Map.merge(
      %{
        "schema_version" => "symmetry.v2.harness_proposal_consent",
        "consent" => true,
        "instance_id" => instance_id,
        "proposal_sha256" => proposal["preview_sha256"]
      },
      overrides
    )
  end

  test "a mixed-config merge proposal requires explicit user consent", %{conn: conn} do
    identity = identity()
    proposal = proposal_body()

    submitted =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals", proposal)

    assert submitted.status == 201
    assert json_body(submitted)["state"] == "pending"

    declined =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(identity.instance.id, proposal, %{"consent" => false})
      )

    assert declined.status == 400
    assert json_body(declined)["context"]["class"] == "schema_invalid"

    stale =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(identity.instance.id, proposal, %{"proposal_sha256" => String.duplicate("f", 64)})
      )

    assert stale.status == 422
    assert json_body(stale)["error"] == "merge_proposal_preview_mismatch"

    consent = consent_body(identity.instance.id, proposal)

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

    admitted =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-1?proposal_sha256=#{proposal["preview_sha256"]}&admit=true&attempt_id=att-1"
      )

    assert admitted.status == 200

    applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-1/applied?proposal_sha256=#{proposal["preview_sha256"]}&attempt_id=att-1",
        %{}
      )

    assert applied.status == 200
    assert json_body(applied)["state"] == "applied"

    status =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-1?proposal_sha256=#{proposal["preview_sha256"]}"
      )

    assert status.status == 200
    assert json_body(status)["state"] == "applied"
  end

  test "a changed preview voids an earlier consent and needs a new approval", %{conn: conn} do
    identity = identity()
    first = proposal_body()

    assert conn
           |> send_bearer(identity.token)
           |> json_post("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals", first)
           |> then(&json_body(&1)["state"]) == "pending"

    assert conn
           |> session(identity.user)
           |> json_post(
             "/api/v2/harness/merge-proposals/proposal-1/consent",
             consent_body(identity.instance.id, first)
           )
           |> then(&json_body(&1)["state"]) == "consented"

    changed = proposal_body(%{"managed_patch" => ~s({"set":{"model":"team-2"}})})

    resubmitted =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals", changed)

    assert resubmitted.status == 201
    assert json_body(resubmitted)["state"] == "pending"

    stale =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(identity.instance.id, first)
      )

    assert stale.status == 422
    assert json_body(stale)["error"] == "merge_proposal_preview_mismatch"

    renewed =
      conn
      |> session(identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(identity.instance.id, changed)
      )

    assert renewed.status == 200
    assert json_body(renewed)["state"] == "consented"
  end

  test "two same-team instances consent to their own proposal preview", %{conn: conn} do
    first_identity = identity()
    second_identity = identity_for(first_identity.user)
    proposal = proposal_body()

    for identity <- [first_identity, second_identity] do
      submitted =
        conn
        |> send_bearer(identity.token)
        |> json_post(
          "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals",
          proposal
        )

      assert submitted.status == 201
    end

    consented =
      conn
      |> session(first_identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(first_identity.instance.id, proposal)
      )

    assert consented.status == 200

    other =
      conn
      |> session(first_identity.user)
      |> json_post(
        "/api/v2/harness/merge-proposals/proposal-1/consent",
        consent_body(second_identity.instance.id, proposal)
      )

    assert other.status == 200

    status =
      conn
      |> send_bearer(second_identity.token)
      |> get(
        "/api/v2/instances/#{second_identity.instance.id}/harness/merge-proposals/proposal-1?proposal_sha256=#{proposal["preview_sha256"]}"
      )

    assert json_body(status)["state"] == "consented"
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
    assert json_body(response)["context"]["class"] == "duplicate_key"
  end

  defp raw_put(conn, path, body) do
    conn
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> Phoenix.ConnTest.dispatch(SymmetryControlWeb.Endpoint, :put, path, body)
  end
end
