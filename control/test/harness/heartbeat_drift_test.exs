defmodule SymmetryControlWeb.HarnessHeartbeatDriftTest do
  use SymmetryControlWeb.ConnCase

  setup do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    %{instance: instance, worktree: Fixtures.worktree(instance)}
  end

  defp drift(instance), do: instance.token |> as() |> get("/api/v2/instances/#{instance.id}/harness/drift")

  defp heartbeat(instance, local_id, bundle_id) do
    body = %{
      "schema_version" => "symmetry.v2.worktree_heartbeat",
      "instance_id" => instance.id,
      "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
      "worktrees" => [
        %{
          "local_worktree_id" => local_id,
          "claim" => %{"state" => "unclaimed"},
          "read_only" => %{"branch" => "main", "head" => "", "dirty" => true, "changed_paths" => 2}
        }
      ],
      "harnesses" => [],
      "harness" => %{
        "bundle_revision_id" => bundle_id,
        "manifest_sha256" => String.duplicate("b", 64),
        "drift" => %{
          "missing" => [],
          "modified" => ["skill-a"],
          "untracked" => [],
          "pending_approval" => [],
          "merge_required" => []
        },
        "provenance" => [
          %{
            "artifact_id" => "skill-a",
            "kind" => "skill",
            "scope" => "team",
            "target_path" => "~/.agents/skills/team--a",
            "bundle_revision_id" => bundle_id,
            "content_sha256" => String.duplicate("c", 64),
            "received_at" => DateTime.to_iso8601(DateTime.utc_now()),
            "summary" => "installed"
          }
        ],
        "pending_merge_proposals" => 0
      }
    }

    instance.token |> as() |> json_post("/api/v2/instances/#{instance.id}/heartbeat", body)
  end

  test "heartbeat records drift and provenance and acks the current bundle", ctx do
    assert %{"error" => "harness_status_missing"} = ctx.instance |> drift() |> json_response(404)

    revision = System.unique_integer([:positive])
    bundle_id = Fixtures.bundle_revision(revision: revision)

    assert %{"error" => "worktree_not_registered"} =
             ctx.instance |> heartbeat(Fixtures.sha256("unknown"), bundle_id) |> json_response(404)

    assert %{"error" => "harness_status_missing"} = ctx.instance |> drift() |> json_response(404)

    ack = ctx.instance |> heartbeat(ctx.worktree.local_id, bundle_id) |> json_response(200)
    assert ack["registered_worktrees"] == 1
    assert ack["bundle"]["revision_id"] == bundle_id

    status = ctx.instance |> drift() |> json_response(200)
    assert status["clean"] == false
    assert status["drift"]["modified"] == ["skill-a"]
    assert [%{"artifact_id" => "skill-a"}] = status["provenance"]
  end
end
