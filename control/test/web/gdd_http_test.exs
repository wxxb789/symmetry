defmodule SymmetryControlWeb.GddHttpTest do
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Contracts

  setup do
    Fixtures.bundle_revision()
    world = World.new()
    %{world: world, daemon: as(world.instance.token)}
  end

  test "resume, admit, freeze, create and admit an intent return schema-valid views", ctx do
    %{world: world, daemon: daemon} = ctx
    task = row!("tasks", id: world.task_id)

    resume = %{
      schema_version: "symmetry.v2.gdd_control_action",
      action: "resume_gdd",
      expected_driver_revision: task.driver_revision,
      expected_mode_generation: task.mode_generation
    }

    resumed =
      world.session.raw_token |> as() |> json_post("/api/v2/tasks/#{world.task_id}/gdd", resume) |> json_response(200)

    admit = %{
      request_id: resumed["execution_request_id"],
      claim_id: Ecto.UUID.generate(),
      local_worktree_id: world.worktree.local_id
    }

    run = daemon |> json_post("/api/v2/workrooms/#{world.room_id}/admit", admit) |> json_response(200)
    assert run["kind"] == "gdd_stage"

    subject = Fixtures.oid()
    freeze = %{claim_id: run["claim_id"], subject_commit_oid: subject}
    assert daemon |> json_post("/api/v2/gdd/runs/#{run["run_id"]}/freeze-subject", freeze) |> json_response(200)

    create = %{
      schema_version: "symmetry.v2.gdd_intent_create",
      task_id: world.task_id,
      mode_generation: resumed["mode_generation"],
      stage: "implement",
      subject_commit_oid: subject,
      contract_rev: 1,
      check_policy_sha256: resumed["check_policy_sha256"],
      bundle_revision_id: resumed["bundle_revision_id"]
    }

    without_version = json_post(daemon, "/api/v2/gdd/intents", Map.delete(create, :schema_version))
    assert json_response(without_version, 400)["error"] == "malformed_wire_json"

    created = daemon |> json_post("/api/v2/gdd/intents", create) |> json_response(201)
    replayed = daemon |> json_post("/api/v2/gdd/intents", create) |> json_response(200)
    assert {created["outcome"], replayed["outcome"]} == {"created", "replayed"}
    assert :ok = Contracts.validate("gdd-created-intent-view", created)

    path = "/api/v2/gdd/intents/#{created["id"]}/admit"

    body = %{schema_version: "symmetry.v2.gdd_intent_admit", claim_id: run["claim_id"], run_id: run["run_id"]}

    assert json_response(json_post(daemon, path, Map.delete(body, :schema_version)), 400)

    admitted = daemon |> json_post(path, body) |> json_response(200)
    again = daemon |> json_post(path, body) |> json_response(200)
    assert {admitted["admission_disposition"], again["admission_disposition"]} == {"fresh", "replay_readback_only"}
    assert :ok = Contracts.validate("gdd-admitted-intent-view", admitted)

    # A replay of a settled intent carries the stored receipt.
    update!("gdd_stage_intents", [id: created["id"]], state: "succeeded", remote_receipt: %{"outcome" => "passed"})
    settled = daemon |> json_post("/api/v2/gdd/intents", create) |> json_response(200)
    assert %{"state" => "succeeded", "remote_receipt" => %{"outcome" => "passed"}} = settled
    assert :ok = Contracts.validate("gdd-created-intent-view", settled)
  end

  test "an instance that neither hosts the Task nor runs it cannot create an intent", %{world: world} do
    idle = Fixtures.enroll(world.user)

    create = %{
      schema_version: "symmetry.v2.gdd_intent_create",
      task_id: world.task_id,
      mode_generation: 1,
      stage: "implement",
      subject_commit_oid: Fixtures.oid(),
      contract_rev: 1,
      check_policy_sha256: Fixtures.sha256("policy"),
      bundle_revision_id: Ecto.UUID.generate()
    }

    conn = json_post(as(idle.token), "/api/v2/gdd/intents", create)
    assert json_response(conn, 403)["error"] == "unauthorized"
    assert count("gdd_stage_intents", task_id: world.task_id) == 0
  end

  test "the driver can record a human confirmation grant over HTTP" do
    world = SymmetryControl.Fixtures.Gdd.world()

    body = %{
      action_key: Fixtures.unique("publish-action"),
      provider: "github",
      destination_repo: "acme/widgets",
      target_branch: "main"
    }

    path = "/api/v2/tasks/#{world.task_id}/gdd/human-grants"
    assert world.session.raw_token |> as() |> json_post(path, body) |> json_response(201)
  end
end
