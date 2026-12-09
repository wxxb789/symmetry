defmodule SymmetryControlWeb.HarnessWorktreeRound2Test do
  use SymmetryControl.AuthCase, async: false

  alias SymmetryControl.Repo
  alias SymmetryControl.Settings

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

  defp registration_body(instance_id, local_id, fs_digest, toplevel_fs_id) do
    %{
      "schema_version" => "symmetry.v2.worktree_registration",
      "instance_id" => instance_id,
      "worktree_id" => local_id,
      "git_dir_fs_id" => fs_digest,
      "toplevel_fs_id" => toplevel_fs_id,
      "git_common_dir_fs_id" => fs_digest,
      "toplevel" => "/src/symmetry",
      "git_dir" => "/src/symmetry/.git",
      "display_path" => "/src/symmetry",
      "read_only" => %{"branch" => "main", "head" => "", "dirty" => false, "changed_paths" => 0}
    }
  end

  defp register(conn, identity, local_id, fs_digest, toplevel_fs_id) do
    conn
    |> send_bearer(identity.token)
    |> json_put(
      "/api/v2/instances/#{identity.instance.id}/worktrees/#{local_id}",
      registration_body(identity.instance.id, local_id, fs_digest, toplevel_fs_id)
    )
  end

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

  defp normalize_mode(mode) when is_integer(mode) do
    perm = Bitwise.band(mode, 0o777)
    if perm == 0, do: 0o644, else: perm
  end

  defp artifact_digest(artifact) do
    files =
      artifact["files"]
      |> Enum.sort_by(& &1["path"])
      |> Enum.flat_map(fn file ->
        {:ok, decoded} = Base.decode64(file["content_base64"])

        [
          file["path"],
          Integer.to_string(normalize_mode(file["mode"]), 8),
          :sha256 |> :crypto.hash(decoded) |> Base.encode16(case: :lower)
        ]
      end)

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
    |> write_collection("credential_references", [])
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

  defp skill_artifact(id, files) do
    base = %{
      "id" => id,
      "kind" => "skill",
      "scope" => "team",
      "target_path" => "~/.agents/skills/team--#{id}",
      "transport" => "skill_directory",
      "mixed_config" => false,
      "managed_keys" => [],
      "files" => files
    }

    Map.put(base, "content_sha256", artifact_digest(base))
  end

  defp publish_body(executable?, artifacts) do
    %{
      "schema_version" => "symmetry.v2.harness_bundle_publish",
      "executable_change_acknowledged" => executable?,
      "note" => "round2",
      "revision" => %{
        "manifest_sha256" => manifest_digest(artifacts),
        "git_commit_oid" => "cfaf081c00000000000000000000000000000000",
        "artifacts" => artifacts
      }
    }
  end

  test "multi-row physical worktree collision returns 409 without mutating either row", %{conn: conn} do
    identity = identity()
    assert register(conn, identity, @local_id, "dev:1/ino:A", "ino:top-A").status == 201
    assert register(conn, identity, @local_id_alt, "dev:2/ino:B", "ino:top-B").status == 201

    third_id = String.duplicate("c", 64)
    response = register(conn, identity, third_id, "dev:1/ino:A", "ino:top-B")
    assert response.status == 409
    assert json_body(response)["error"] == "worktree_identity_conflict"

    count =
      Repo.aggregate(
        from(w in "worktrees", where: w.instance_id == ^Ecto.UUID.dump!(identity.instance.id)),
        :count
      )

    assert count == 2
  end

  test "mode 0 is normalized to 0644 on publish and matches daemon SealBundle digest", %{conn: conn} do
    identity = identity()
    file_base64 = Base.encode64("# Review\n")

    mode_644 = skill_artifact("review", [%{"path" => "SKILL.md", "mode" => 0o644, "content_base64" => file_base64}])
    mode_0 = skill_artifact("review", [%{"path" => "SKILL.md", "mode" => 0, "content_base64" => file_base64}])
    assert mode_0["content_sha256"] == mode_644["content_sha256"]

    created = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body(false, [mode_0]))
    assert created.status == 201
    bundle = json_body(created)["bundle"]
    assert [%{"content_sha256" => digest, "files" => [%{"mode" => 420}]}] = bundle["artifacts"]
    assert digest == mode_644["content_sha256"]
  end

  test "merge proposal status and applied ACK bind strictly to proposal_sha256", %{conn: conn} do
    identity = identity()
    file_base64 = Base.encode64("# Review\n")
    art = skill_artifact("review", [%{"path" => "SKILL.md", "mode" => 420, "content_base64" => file_base64}])

    preview =
      SymmetryControl.HarnessArtifacts.proposal_preview_sha256([
        "rule-a",
        "/home/dev/.codex/config.toml",
        art["content_sha256"],
        String.duplicate("d", 64),
        "--- a\n+++ b\n",
        ~s({"set":{"model":"team"}})
      ])

    proposal = %{
      "schema_version" => "symmetry.v2.harness_merge_proposal",
      "proposal_id" => "proposal-r2",
      "artifact_id" => "rule-a",
      "target_path" => "/home/dev/.codex/config.toml",
      "bundle_revision_id" => Ecto.UUID.generate(),
      "manifest_sha256" => manifest_digest([art]),
      "content_sha256" => art["content_sha256"],
      "base_content_sha256" => String.duplicate("d", 64),
      "unified_diff" => "--- a\n+++ b\n",
      "managed_keys" => ["model"],
      "managed_patch" => ~s({"set":{"model":"team"}}),
      "preview_sha256" => preview
    }

    assert conn
           |> send_bearer(identity.token)
           |> json_post("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals", proposal)
           |> then(& &1.status) == 201

    assert conn
           |> session(identity.user)
           |> json_post("/api/v2/harness/merge-proposals/proposal-r2/consent", %{
             "schema_version" => "symmetry.v2.harness_proposal_consent",
             "consent" => true,
             "instance_id" => identity.instance.id,
             "proposal_sha256" => preview
           })
           |> then(& &1.status) == 200

    wrong_sha = String.duplicate("9", 64)

    # Missing/empty proposal_sha256 MUST be rejected on both status and applied.
    missing_status =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2")

    assert missing_status.status == 422
    assert json_body(missing_status)["error"] == "merge_proposal_preview_mismatch"

    missing_applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied",
        %{}
      )

    assert missing_applied.status == 422
    assert json_body(missing_applied)["error"] == "merge_proposal_preview_mismatch"

    # Reject alternate preview_sha256 parameter; strictly require proposal_sha256.
    alt_param_status =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?preview_sha256=#{preview}")

    assert alt_param_status.status == 422
    assert json_body(alt_param_status)["error"] == "merge_proposal_preview_mismatch"

    # Un-admitted consented row MUST NOT be settled by mark_applied.
    unadmitted_applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied?proposal_sha256=#{preview}&attempt_id=att-1",
        %{}
      )

    assert unadmitted_applied.status == 409
    assert json_body(unadmitted_applied)["error"] == "merge_proposal_apply_not_admitted"

    mismatch_status =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{wrong_sha}")

    assert mismatch_status.status == 422
    assert json_body(mismatch_status)["error"] == "merge_proposal_preview_mismatch"

    # Default status GET is strictly read-only (does NOT admit); admitting
    # requires explicit admit=true and an exclusive attempt_id token.
    readonly_status =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}")

    assert readonly_status.status == 200
    assert json_body(readonly_status)["state"] == "consented"

    still_unadmitted =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied?proposal_sha256=#{preview}&attempt_id=att-1",
        %{}
      )

    assert still_unadmitted.status == 409
    assert json_body(still_unadmitted)["error"] == "merge_proposal_apply_not_admitted"

    admit_missing_attempt =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}&admit=true"
      )

    assert admit_missing_attempt.status == 422
    assert json_body(admit_missing_attempt)["error"] == "merge_proposal_apply_attempt_required"

    admitted =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}&admit=true&attempt_id=att-1"
      )

    assert admitted.status == 200
    assert json_body(admitted)["state"] == "consented"

    # Same attempt_id is idempotent (reconcilable after a lost ACK), while a
    # second attempt_id is fenced out from admitting, releasing, or settling.
    reconciled =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}&admit=true&attempt_id=att-1"
      )

    assert reconciled.status == 200

    competing_admit =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}&admit=true&attempt_id=att-2"
      )

    assert competing_admit.status == 409
    assert json_body(competing_admit)["error"] == "merge_proposal_apply_in_flight"

    competing_release =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/release-admission?proposal_sha256=#{preview}&attempt_id=att-2",
        %{}
      )

    assert competing_release.status == 409
    assert json_body(competing_release)["error"] == "merge_proposal_apply_in_flight"

    competing_applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied?proposal_sha256=#{preview}&attempt_id=att-2",
        %{}
      )

    assert competing_applied.status == 409
    assert json_body(competing_applied)["error"] == "merge_proposal_apply_in_flight"

    competing_preview =
      SymmetryControl.HarnessArtifacts.proposal_preview_sha256([
        "rule-a",
        "/home/dev/.codex/config.toml",
        art["content_sha256"],
        String.duplicate("d", 64),
        "--- a\n+++ b\n+new\n",
        ~s({"set":{"model":"team-v2"}})
      ])

    raced_submit =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals",
        Map.merge(proposal, %{
          "unified_diff" => "--- a\n+++ b\n+new\n",
          "managed_patch" => ~s({"set":{"model":"team-v2"}}),
          "preview_sha256" => competing_preview
        })
      )

    assert raced_submit.status == 409
    assert json_body(raced_submit)["error"] == "merge_proposal_apply_in_flight"

    # Releasing an abandoned admission (proven no-write) allows a corrected
    # preview or re-admission instead of bricking the proposal permanently.
    released =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/release-admission?proposal_sha256=#{preview}&attempt_id=att-1",
        %{}
      )

    assert released.status == 200
    assert json_body(released)["state"] == "consented"

    # Re-admit before settling applied.
    re_admitted =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2?proposal_sha256=#{preview}&admit=true&attempt_id=att-3"
      )

    assert re_admitted.status == 200

    mismatch_applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied?proposal_sha256=#{wrong_sha}&attempt_id=att-3",
        %{}
      )

    assert mismatch_applied.status == 422
    assert json_body(mismatch_applied)["error"] == "merge_proposal_preview_mismatch"

    exact_applied =
      conn
      |> send_bearer(identity.token)
      |> json_post(
        "/api/v2/instances/#{identity.instance.id}/harness/merge-proposals/proposal-r2/applied?proposal_sha256=#{preview}&attempt_id=att-3",
        %{}
      )

    assert exact_applied.status == 200
    assert json_body(exact_applied)["state"] == "applied"
    assert json_body(exact_applied)["preview_sha256"] == preview
  end

  test "live fenced team credential fetch decrypts and returns secret, and rejects stale fence", %{conn: conn} do
    identity = identity()
    team_id = Repo.one!(from u in "users", where: u.id == ^Ecto.UUID.dump!(identity.user.id), select: u.team_id)
    secret_value = "sk-ant-team-live-secret-999999"
    ciphertext = SymmetryControl.Vault.encrypt!(secret_value)

    Repo.insert_all("team_credentials", [
      %{
        team_id: team_id,
        name: "anthropic-team",
        kind: "ANTHROPIC_API_KEY",
        ciphertext: ciphertext
      }
    ])

    live = run(identity.instance)

    ok =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/credentials/anthropic-team" <>
          "?run_id=#{live.run_id}&claim_id=#{live.claim_id}&generation=1&runtime_epoch=0"
      )

    assert ok.status == 200
    body = json_body(ok)
    assert body["schema_version"] == "symmetry.v2.harness_team_credential"
    assert body["name"] == "anthropic-team"
    assert body["provider_key"] == "ANTHROPIC_API_KEY"
    assert body["value"] == secret_value

    stale =
      conn
      |> send_bearer(identity.token)
      |> get(
        "/api/v2/instances/#{identity.instance.id}/credentials/anthropic-team" <>
          "?run_id=#{live.run_id}&claim_id=#{Ecto.UUID.generate()}&generation=1&runtime_epoch=0"
      )

    assert stale.status == 409
    assert json_body(stale)["error"] == "run_fence_stale"
  end

  test "writer claim enforces authoritative run worktree, session, and full fence tuple", %{conn: conn} do
    identity = identity()
    reg_a = register(conn, identity, @local_id, "dev:1/ino:10", "ino:top-10")
    assert reg_a.status == 201
    worktree_a_id = json_body(reg_a)["worktree_id"]

    reg_b = register(conn, identity, @local_id_alt, "dev:1/ino:20", "ino:top-20")
    assert reg_b.status == 201

    # A run without a bound authoritative worktree MUST fail closed on claim.
    unbound_live = run(identity.instance)

    unbound_claim =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "local_worktree_id" => @local_id,
        "owner_run_id" => unbound_live.run_id,
        "owner_session_id" => "sess-unbound",
        "claim_id" => unbound_live.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "launch_id" => "launch-unbound",
        "access_mode" => "writer"
      })

    assert unbound_claim.status == 409
    assert json_body(unbound_claim)["error"] == "worktree_claim_conflict"

    live = run(identity.instance)

    req_id =
      Repo.one!(from r in "runs", where: r.id == ^Ecto.UUID.dump!(live.run_id), select: r.execution_request_id)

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
            host_instance_id: Ecto.UUID.dump!(identity.instance.id),
            worktree_id: Ecto.UUID.dump!(worktree_a_id)
          }
        ],
        returning: [:id]
      )
      |> elem(1)
      |> hd()

    Repo.update_all(from(er in "execution_requests", where: er.id == ^req_id), set: [task_id: task.id])

    Repo.update_all(from(r in "runs", where: r.id == ^Ecto.UUID.dump!(live.run_id)),
      set: [harness_session_id: "sess-auth"]
    )

    wrong_wt =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "local_worktree_id" => @local_id_alt,
        "owner_run_id" => live.run_id,
        "owner_session_id" => "sess-auth",
        "claim_id" => live.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "launch_id" => "launch-1",
        "access_mode" => "writer"
      })

    assert wrong_wt.status == 409
    assert json_body(wrong_wt)["error"] == "worktree_claim_conflict"

    wrong_sess =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "local_worktree_id" => @local_id,
        "owner_run_id" => live.run_id,
        "owner_session_id" => "sess-other",
        "claim_id" => live.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "launch_id" => "launch-1",
        "access_mode" => "writer"
      })

    assert wrong_sess.status == 409

    # Missing required fence / launch_id fails schema validation (400).
    missing_fence =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "local_worktree_id" => @local_id,
        "owner_run_id" => live.run_id,
        "owner_session_id" => "sess-auth",
        "access_mode" => "writer"
      })

    assert missing_fence.status == 400

    claimed =
      conn
      |> send_bearer(identity.token)
      |> json_post("/api/v2/instances/#{identity.instance.id}/worktree-claims", %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "local_worktree_id" => @local_id,
        "owner_run_id" => live.run_id,
        "owner_session_id" => "sess-auth",
        "claim_id" => live.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "launch_id" => "launch-1",
        "access_mode" => "writer"
      })

    assert claimed.status == 200

    fence =
      Repo.one!(
        from c in "worktree_claims",
          where:
            c.instance_id == ^Ecto.UUID.dump!(identity.instance.id) and
              c.worktree_id == ^Ecto.UUID.dump!(worktree_a_id),
          select: c.owner_fence
      )

    assert fence["claim_id"] == live.claim_id
    assert fence["generation"] == 1
    assert fence["runtime_epoch"] == 0
    assert fence["launch_id"] == "launch-1"
  end

  test "current_bundle with run_id returns the run's bound bundle_revision_id", %{conn: conn} do
    identity = identity()
    file_base64 = Base.encode64("# Review\n")
    art1 = skill_artifact("review-1", [%{"path" => "SKILL.md", "mode" => 420, "content_base64" => file_base64}])
    art2 = skill_artifact("review-2", [%{"path" => "SKILL.md", "mode" => 420, "content_base64" => file_base64}])

    first = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body(false, [art1]))
    assert first.status == 201
    rev1_id = json_body(first)["bundle"]["revision_id"]

    second = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body(false, [art2]))
    assert second.status == 201
    rev2_id = json_body(second)["bundle"]["revision_id"]
    assert rev1_id != rev2_id

    bound_run = run(identity.instance)

    Repo.update_all(
      from(r in "runs", where: r.id == ^Ecto.UUID.dump!(bound_run.run_id)),
      set: [bundle_revision_id: Ecto.UUID.dump!(rev1_id)]
    )

    fetched =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/bundle?run_id=#{bound_run.run_id}")

    assert fetched.status == 200
    assert json_body(fetched)["bundle"]["revision_id"] == rev1_id

    # An initially unbound run (bundle_revision_id IS NULL) MUST atomically
    # bind and persist the team's head revision on first fetch so publishing a
    # newer revision later never changes what that run receives.
    unbound_run = run(identity.instance)

    first_fetch =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/bundle?run_id=#{unbound_run.run_id}")

    assert first_fetch.status == 200
    assert json_body(first_fetch)["bundle"]["revision_id"] == rev2_id

    art3 = skill_artifact("review-3", [%{"path" => "SKILL.md", "mode" => 420, "content_base64" => file_base64}])
    third = conn |> session(identity.user) |> json_post("/api/v2/harness/bundles", publish_body(false, [art3]))
    assert third.status == 201
    rev3_id = json_body(third)["bundle"]["revision_id"]
    assert rev3_id != rev2_id

    second_fetch =
      conn
      |> send_bearer(identity.token)
      |> get("/api/v2/instances/#{identity.instance.id}/harness/bundle?run_id=#{unbound_run.run_id}")

    assert second_fetch.status == 200
    assert json_body(second_fetch)["bundle"]["revision_id"] == rev2_id
  end
end
