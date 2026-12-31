defmodule SymmetryControlWeb.WorkroomHttpTest do
  @moduledoc """
  The HTTP surface of driver, takeover, switch, admission, diff and relay commands:
  routing, credential class, CSRF, status codes and schema-checked receipts. The
  rules themselves are tested on the domain modules.
  """

  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Runs.Run

  setup do
    world = World.new()
    %{world: world, instance: as(world.instance.token), user: fn -> as(world.session.raw_token) end}
  end

  defp revision(world), do: row!("tasks", id: world.task_id).driver_revision

  defp switch_body(run, world),
    do: %{from_run_id: run.run_id, to_agent_profile: "claude_code", expected_driver_revision: revision(world)}

  test "session routes require CSRF and reject instance tokens; daemon routes reject sessions", ctx do
    path = "/api/v2/tasks/#{ctx.world.task_id}/driver"
    body = %{expected_driver_revision: revision(ctx.world)}

    no_csrf = api_conn() |> session_cookie(ctx.world.session.raw_token) |> json_post(path, body)
    assert json_response(no_csrf, 403)["error"] == "origin_or_csrf_rejected"

    assert json_response(json_post(ctx.instance, path, body), 403)["error"] == "unauthorized_credential_class"

    admit = "/api/v2/workrooms/#{ctx.world.room_id}/admit"
    assert json_response(json_post(ctx.user.(), admit, %{}), 403)["error"] == "unauthorized_credential_class"
  end

  test "a driver command applies once and a stale revision is a 409", ctx do
    teammate = as(Fixtures.sign_in().raw_token)
    path = "/api/v2/tasks/#{ctx.world.task_id}/driver"

    body = %{
      expected_driver_user_id: ctx.world.user.id,
      expected_driver_revision: revision(ctx.world),
      client_command_id: "take-1"
    }

    refute json_response(json_post(teammate, path, body), 200)["replayed"]
    assert json_response(json_post(teammate, path, body), 200)["replayed"]

    stale = %{body | expected_driver_revision: body.expected_driver_revision + 7, client_command_id: "take-2"}
    assert json_response(json_post(teammate, path, stale), 409)["error"] == "driver_revision_mismatch"
  end

  test "re-taking the driver you already hold returns a schema-valid receipt", ctx do
    body = %{expected_driver_user_id: ctx.world.user.id, expected_driver_revision: revision(ctx.world)}

    assert json_response(json_post(ctx.user.(), "/api/v2/tasks/#{ctx.world.task_id}/driver", body), 200)
  end

  test "pause-takeover bumps the mode generation and rejects a stale one", ctx do
    update!("tasks", [id: ctx.world.task_id], execution_mode: "gdd", mode_generation: 1)
    path = "/api/v2/tasks/#{ctx.world.task_id}/pause-takeover"
    body = %{expected_driver_revision: revision(ctx.world), expected_mode_generation: 1}

    assert json_response(json_post(ctx.user.(), path, body), 200)["mode_generation"] == 2
    stale = %{body | expected_driver_revision: revision(ctx.world)}
    assert json_response(json_post(ctx.user.(), path, stale), 409)["error"] == "mode_generation_mismatch"
  end

  test "register, bind, admit, switch, stop and completion leave nothing live and GDD can resume", ctx do
    world = World.new(instance: ctx.world.instance, user: ctx.world.user, bind: false)
    Fixtures.bundle_revision()
    registration = Fixtures.worktree_registration(world.instance)
    local_id = registration["worktree_id"]
    register_path = "/api/v2/instances/#{world.instance.id}/worktrees/#{local_id}"
    registered = json_response(json_put(ctx.instance, register_path, registration), 201)
    world = %{world | worktree: %{id: registered["worktree_id"], local_id: local_id}}

    bind = %{instance_id: world.instance.id, local_worktree_id: local_id, expected_driver_revision: revision(world)}
    assert json_response(json_post(ctx.user.(), "/api/v2/tasks/#{world.task_id}/bind", bind), 200)
    request_id = World.request!(world)

    admit = %{request_id: request_id, claim_id: Ecto.UUID.generate(), local_worktree_id: world.worktree.local_id}
    admitted = json_response(json_post(ctx.instance, "/api/v2/workrooms/#{world.room_id}/admit", admit), 200)
    run = %{run_id: admitted["run_id"], claim_id: admitted["claim_id"]}

    switch_path = "/api/v2/tasks/#{world.task_id}/switch"
    switch = json_response(json_post(ctx.user.(), switch_path, switch_body(run, world)), 202)
    switch_id = switch["switch_id"]

    proof = World.stop_proof(run)
    fidelity = %{converted: true, installed: true, loaded: true, resumed: nil, seeded_target_session_id: "target"}

    losses =
      Map.new(
        ~w(encrypted_thinking_stripped role_flattened aborted_partial_tool truncated_tool_output fallback_constructed_context),
        &{&1, 0}
      )

    completion = %{
      schema_version: "symmetry.v2.switch_completion",
      switch_id: switch_id,
      outcome: "completed",
      stop_proof: proof,
      fidelity: Map.put(fidelity, :losses, losses)
    }

    complete = fn -> json_put(ctx.instance, "/api/v2/receipts/switch-completion/#{switch_id}", completion) end
    assert json_response(complete.(), 409)["error"] == "stop_not_proven"

    stop = %{
      schema_version: "symmetry.v2.switch_receipt",
      switch_id: switch_id,
      stop_proof: proof,
      fidelity: %{converted: true, installed: false, loaded: false, losses: []}
    }

    stopped = json_response(json_put(ctx.instance, "/api/v2/receipts/stop-proof/#{switch_id}", stop), 200)
    assert stopped["outcome"] == "accepted"
    refute json_response(complete.(), 200)["replayed"]
    assert json_response(complete.(), 200)["replayed"]

    # The target's queued turn is admitted and ends; then nothing is left in flight.
    target = World.admit!(world, %{claim_id: Ecto.UUID.generate()})
    {:ok, _} = World.settle(target)
    {:ok, _} = World.release(world, target)

    assert [] == Enum.filter(rows("runs", instance_id: world.instance.id), &(&1.state in Run.active_states()))
    assert Enum.all?(rows("worktree_claims", instance_id: world.instance.id), &is_nil(&1.owner_run_id))
    assert [%{state: "completed"}] = rows("agent_switch_handoffs", task_id: world.task_id)

    resume = %{
      schema_version: "symmetry.v2.gdd_control_action",
      action: "resume_gdd",
      expected_driver_revision: revision(world),
      expected_mode_generation: row!("tasks", id: world.task_id).mode_generation
    }

    assert json_response(json_post(ctx.user.(), "/api/v2/tasks/#{world.task_id}/gdd", resume), 200)
  end

  test "diff projection needs the owning claim", ctx do
    run = World.run!(ctx.world)
    path = "/api/v2/tasks/#{ctx.world.task_id}/diff"
    head = Fixtures.oid()

    body = %{
      claim_id: run.claim_id,
      run_id: run.run_id,
      local_worktree_id: ctx.world.worktree.local_id,
      head: head,
      dirty: true,
      changed_paths: 1
    }

    assert json_response(json_put(ctx.instance, path, body), 200)["diff"]["head"] == head

    stale = json_put(ctx.instance, path, %{body | claim_id: Ecto.UUID.generate()})
    assert json_response(stale, 409)["error"] == "ownership_lost"

    assert json_response(json_put(ctx.instance, path, Map.delete(body, :run_id)), 400)["error"] == "malformed_wire_json"
  end

  test "a snapshot relay is staged, consented, reserved and completed once", ctx do
    target = Fixtures.enroll(ctx.world.user)
    target_worktree = Fixtures.worktree(target)
    daemon = as(target.token)
    oid = Fixtures.oid()
    digest = Fixtures.sha256("manifest")
    candidate = %{candidate_oid: oid, file_manifest_sha256: digest, target_instance_id: target.id}
    stage = Map.put(candidate, :manifest, %{entries: [], total_bytes: 0})

    stage_path = "/api/v2/tasks/#{ctx.world.task_id}/relay-transfers"
    %{"transfer_id" => id} = json_response(json_post(ctx.instance, stage_path, stage), 200)
    route = &"/api/v2/relay-transfers/#{id}#{&1}"

    reserve = %{target_worktree_id: target_worktree.id}
    assert json_response(json_post(daemon, route.("/reserve"), reserve), 409)["error"] == "relay_consent_required"

    mismatched = %{candidate | candidate_oid: Fixtures.oid()}

    assert json_response(json_post(ctx.user.(), route.("/consent"), mismatched), 409)["error"] ==
             "relay_candidate_mismatch"

    assert json_response(json_post(ctx.user.(), route.("/consent"), candidate), 200)
    assert %{"consented" => true, "candidate_oid" => ^oid} = json_response(get(daemon, route.("")), 200)
    assert json_response(json_post(daemon, route.("/reserve"), reserve), 200)

    complete = %{verified_candidate_oid: oid, verified_manifest_sha256: digest, target_worktree_id: target_worktree.id}
    first = json_response(json_post(daemon, route.("/complete"), complete), 200)
    replay = json_response(json_post(daemon, route.("/complete"), complete), 200)

    assert {first["state"], first["replayed"]} == {"transferred", false}
    assert {replay["state"], replay["replayed"], replay["candidate_oid"]} == {"transferred", true, oid}
  end
end
