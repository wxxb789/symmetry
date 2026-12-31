defmodule SymmetryControlWeb.WorktreeEndpointsTest do
  @moduledoc "Wire behaviour of worktree registration, writer admission refusals and release."
  use SymmetryControlWeb.ConnCase

  setup do
    %{instance: Fixtures.enroll()}
  end

  defp register(instance, body, path_id \\ nil) do
    path = "/api/v2/instances/#{instance.id}/worktrees/#{path_id || body["worktree_id"]}"
    instance.token |> as() |> json_put(path, body)
  end

  defp stored(instance), do: Enum.sort_by(rows("worktrees", instance_id: instance.id), & &1.id)

  test "registration is keyed by physical filesystem identity", %{instance: instance} do
    first = Fixtures.worktree_registration(instance)
    second = Fixtures.worktree_registration(instance)

    created = json_response(register(instance, first), 201)
    assert %{"outcome" => "created", "state" => "unclaimed", "owner_run_id" => nil} = created

    replayed = json_response(register(instance, first), 200)
    assert replayed["outcome"] == "updated"
    assert replayed["worktree_id"] == created["worktree_id"]

    assert json_response(register(instance, second), 201)
    before = stored(instance)

    alias_of_first = %{first | "worktree_id" => Fixtures.sha256("alias")}
    spanning = %{first | "worktree_id" => Fixtures.sha256("span"), "toplevel_fs_id" => second["toplevel_fs_id"]}

    for body <- [alias_of_first, spanning] do
      assert %{"error" => "worktree_identity_conflict"} = json_response(register(instance, body), 409)
    end

    assert stored(instance) == before
  end

  test "a body naming another worktree than the URL is refused", %{instance: instance} do
    body = Fixtures.worktree_registration(instance)

    response = register(instance, body, Fixtures.sha256("other"))

    assert %{"error" => "worktree_payload_path_mismatch"} = json_response(response, 409)
    assert stored(instance) == []
  end

  test "release takes only the owner's closed proof, and conflicts never change the replay" do
    world = World.new()
    owner = World.run!(world)
    reader = World.run!(world, access: :readonly)
    attrs = World.release_attrs(world, owner)
    claim = World.claim(world)

    release = fn body ->
      world.instance.token |> as() |> json_post("/api/v2/instances/#{world.instance.id}/worktree-claims/release", body)
    end

    assert %{"error" => "worktree_claim_not_owned"} =
             json_response(release.(World.release_attrs(world, reader)), 403)

    for invalid <- [
          Map.put(attrs, "generation", 1),
          put_in(attrs, ["stop_proof", "receipt_id"], "extra"),
          put_in(attrs, ["stop_proof", "wait_stopped"], false),
          Map.delete(attrs, "local_worktree_id"),
          update_in(attrs, ["stop_proof"], &Map.delete(&1, "os_mechanism"))
        ] do
      assert json_response(release.(invalid), 400)["error"] == "malformed_wire_json"
    end

    assert World.claim(world) == claim

    accepted = json_response(release.(attrs), 200)
    assert %{"state" => "unclaimed", "outcome" => "released", "owner_run_id" => nil} = accepted

    for {path, value, error} <- [
          {["stop_proof", "claim_id"], Ecto.UUID.generate(), "stop_proof_mismatch"},
          {["stop_proof", "os_mechanism"], "windows_job_object", "idempotency_conflict"}
        ] do
      assert json_response(release.(put_in(attrs, path, value)), 409)["error"] == error
    end

    assert json_response(release.(attrs), 200) == accepted
  end

  test "writer admission refusals carry their wire status" do
    world = World.new(bind: false)
    other = Fixtures.worktree(world.instance)
    request = World.request!(world)
    body = %{"claim_id" => Ecto.UUID.generate(), "request_id" => request, "local_worktree_id" => world.worktree.local_id}

    admit = fn body ->
      world.instance.token |> as() |> json_post("/api/v2/workrooms/#{world.room_id}/admit", body)
    end

    assert %{"error" => "binding_required"} = json_response(admit.(body), 422)
    World.bind!(world)

    assert %{"error" => "binding_mismatch"} =
             json_response(admit.(%{body | "local_worktree_id" => other.local_id}), 409)

    assert admit.(Map.delete(body, "claim_id")).status == 400
    assert World.claim(world) == nil
    assert json_response(admit.(body), 200)["claim_id"] == body["claim_id"]
  end
end
