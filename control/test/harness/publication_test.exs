defmodule SymmetryControlWeb.HarnessPublicationTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.HarnessArtifacts

  # A team per test: publication locks the team row.
  setup do
    team_id = insert!("teams", %{name: Fixtures.unique("team"), slug: Fixtures.unique("team")})
    %{team_id: team_id, member: member(team_id)}
  end

  defp member(team_id) do
    user = Fixtures.user()
    update!("users", [id: user.id], team_id: team_id)
    user = %{user | team_id: team_id}
    %{user: user, session: Fixtures.sign_in(user).raw_token, instance: Fixtures.enroll(user)}
  end

  # A shebang script, so publishing it needs the explicit acknowledgement.
  defp artifact(content \\ "#!/bin/sh\n") do
    raw = %{
      "id" => "skill-review",
      "kind" => "skill",
      "scope" => "team",
      "target_path" => "~/.agents/skills/team--review",
      "transport" => "skill_directory",
      "mixed_config" => false,
      "managed_keys" => [],
      "files" => [%{"path" => "run.sh", "mode" => 0o755, "content_base64" => Base.encode64(content)}]
    }

    {:ok, [canonical]} = HarnessArtifacts.canonicalize([raw])
    Map.put(raw, "content_sha256", canonical["content_sha256"])
  end

  defp publish_body(acknowledged?, artifact) do
    %{
      "schema_version" => "symmetry.v2.harness_bundle_publish",
      "executable_change_acknowledged" => acknowledged?,
      "note" => "test revision",
      "revision" => %{
        "manifest_sha256" => HarnessArtifacts.manifest_digest([artifact]),
        "git_commit_oid" => Fixtures.oid(),
        "artifacts" => [artifact]
      }
    }
  end

  defp publish(token, acknowledged? \\ true, artifact \\ artifact()),
    do: token |> as() |> json_post("/api/v2/harness/bundles", publish_body(acknowledged?, artifact))

  defp bundle(instance, query \\ ""),
    do: instance.token |> as() |> get("/api/v2/instances/#{instance.id}/harness/bundle" <> query) |> json_response(200)

  test "executable content needs acknowledgement; a published revision is immutable and current", %{member: member} do
    assert %{"error" => "executable_config_change_unacknowledged"} =
             member.session |> publish(false) |> json_response(409)

    assert %{"bundle" => %{"revision" => 1, "revision_id" => id} = published} =
             member.session |> publish() |> json_response(201)

    assert published["manifest_sha256"] == HarnessArtifacts.manifest_digest([artifact()])
    assert [%{"id" => "skill-review", "content_sha256" => digest}] = published["artifacts"]
    assert digest == artifact()["content_sha256"]

    assert %{"bundle" => %{"revision_id" => ^id, "revision" => 1}} =
             member.session |> publish() |> json_response(200)

    assert %{"bundle" => %{"revision_id" => ^id}} = bundle(member.instance)
  end

  test "an instance credential cannot publish", %{member: member, team_id: team_id} do
    assert member.instance.token |> publish() |> json_response(403)
    assert rows("harness_bundle_revisions", team_id: team_id) == []
  end

  test "a run is served the revision it bound on first fetch, whatever is published later", ctx do
    project_id = Fixtures.project(%{team_id: ctx.team_id})
    world = World.new(user: ctx.member.user, instance: ctx.member.instance, project_id: project_id)
    run = World.run!(world)
    query = "?run_id=#{run.run_id}"

    %{"bundle" => %{"revision_id" => first}} = ctx.member.session |> publish() |> json_response(201)
    assert %{"bundle" => %{"revision_id" => ^first}} = bundle(ctx.member.instance, query)

    %{"bundle" => %{"revision_id" => second}} =
      ctx.member.session |> publish(true, artifact("#!/bin/sh\necho 2\n")) |> json_response(201)

    assert second != first
    assert %{"bundle" => %{"revision_id" => ^first}} = bundle(ctx.member.instance, query)
    assert %{"bundle" => %{"revision_id" => ^second}} = bundle(ctx.member.instance)
  end

  describe "executable approval" do
    setup %{member: member} do
      member.session |> publish() |> json_response(201)

      %{
        approval: %{
          "schema_version" => "symmetry.v2.harness_approval",
          "artifact_id" => "skill-review",
          "content_sha256" => artifact()["content_sha256"],
          "executable_change_acknowledged" => true
        }
      }
    end

    defp approve(token, instance, body),
      do: token |> as() |> json_post("/api/v2/instances/#{instance.id}/harness/approvals", body)

    test "needs the exact artifact digest and an explicit acknowledgement", %{member: member} = ctx do
      for {override, error} <- [
            {%{"content_sha256" => String.duplicate("d", 64)}, "artifact_not_in_bundle"},
            {%{"artifact_id" => "other"}, "artifact_not_in_bundle"},
            {%{"executable_change_acknowledged" => false}, "executable_config_change_unacknowledged"}
          ] do
        response = approve(member.session, member.instance, Map.merge(ctx.approval, override))
        assert %{"error" => ^error} = json_response(response, 409)
      end

      approved = member.session |> approve(member.instance, ctx.approval) |> json_response(200)
      assert [%{"artifact_id" => "skill-review", "content_sha256" => digest}] = approved["approvals"]
      assert digest == ctx.approval["content_sha256"]

      listed =
        member.instance.token
        |> as()
        |> get("/api/v2/instances/#{member.instance.id}/harness/approvals")
        |> json_response(200)

      assert listed["approvals"] == approved["approvals"]
    end

    test "another team cannot approve this team's instance", %{member: member, team_id: team_id} = ctx do
      other_team = insert!("teams", %{name: Fixtures.unique("team"), slug: Fixtures.unique("team")})
      outsider = member(other_team)

      assert outsider.session |> approve(member.instance, ctx.approval) |> json_response(404)
      assert rows("harness_artifact_approvals", team_id: team_id) == []
      assert rows("harness_artifact_approvals", team_id: other_team) == []
      assert member.session |> approve(member.instance, ctx.approval) |> json_response(200)
    end
  end
end
