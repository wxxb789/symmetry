defmodule SymmetryControl.Gdd.ResumeTest do
  use SymmetryControlWeb.ConnCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Advance
  alias SymmetryControl.Workrooms.Query

  test "resume freezes the task tuple and queues an admissible implement run" do
    bundle_id = Fixtures.bundle_revision()
    world = World.new()
    before = task(world)

    assert {:ok, receipt} = resume(world)
    task = task(world)

    assert receipt.mode_generation == before.mode_generation + 1
    assert receipt.base_branch == "main"
    assert receipt.first_stage == "implement"
    assert receipt.bundle_revision_id == bundle_id
    assert receipt.check_policy_sha256 == Base.encode16(Gdd.default_check_policy_sha256(), case: :lower)
    assert {task.execution_mode, task.mode_generation} == {"gdd", receipt.mode_generation}
    assert task.current_contract_rev == receipt.contract_rev
    assert task.check_policy_sha256 == Gdd.default_check_policy_sha256()
    assert task.active_bundle_revision_id == bundle_id

    run = World.admit!(world, request_id: receipt.execution_request_id)
    assert {run.receipt["kind"], run.receipt["stage"]} == {"gdd_stage", "implement"}
  end

  test "resume takes the team's latest bundle revision, and refuses without one" do
    world = World.new()
    assert {:error, :missing_bundle} = resume(world)

    Fixtures.bundle_revision(revision: 1)
    latest = Fixtures.bundle_revision(revision: 2)

    assert {:ok, %{bundle_revision_id: ^latest}} = resume(world)
  end

  test "an unbound task cannot resume, and only its read-only stages are offered" do
    Fixtures.bundle_revision()
    world = World.new(bind: false)
    room = Query.fetch_room!(world.room_id)
    queued = fn -> rows("execution_requests", task_id: world.task_id) end
    events = fn -> count("room_events", workroom_id: world.room_id) end
    seen = events.()

    assert {:error, :binding_required} = resume(world)
    assert {task(world).execution_mode, queued.(), events.()} == {"interactive", [], seen}

    update!("tasks", [id: world.task_id], execution_mode: "gdd")

    [_writer, review] =
      for stage <- ~w(implement review) do
        Advance.enqueue_stage_request!(task(world), room, stage, System.unique_integer([:positive]), %{})
      end

    assert [%{"execution_request_id" => ^review}] = Gdd.list_stage_requests_for_instance(world.instance.id)
  end

  test "a bound task's writer stage is offered with its worktree" do
    world = GddFixtures.world()

    assert [request] = Gdd.list_stage_requests_for_instance(world.instance.id)

    assert {request["execution_request_id"], request["local_worktree_id"]} ==
             {world.first_request_id, world.worktree.local_id}
  end

  test "an unsafe base branch is refused over HTTP" do
    world = World.new()

    body = %{
      "schema_version" => "symmetry.v2.gdd_control_action",
      "action" => "resume_gdd",
      "expected_driver_revision" => task(world).driver_revision,
      "expected_mode_generation" => task(world).mode_generation,
      "base_branch" => "../escape"
    }

    conn = world.session.raw_token |> as() |> json_post("/api/v2/tasks/#{world.task_id}/gdd", body)

    assert %{"error" => "invalid_branch"} = json_response(conn, 422)
  end
end
