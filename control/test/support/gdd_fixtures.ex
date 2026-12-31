defmodule SymmetryControl.Fixtures.Gdd do
  @moduledoc """
  GDD state on top of an `ExecutionWorld`.

      world = Gdd.world()                       # resumed, mode "gdd", bundle frozen
      run = Gdd.stage_run!(world, "review")     # admitted run for one stage
      attrs = Gdd.intent_attrs(world, "review", run.subject)

  `world.first_request_id` is the `implement` request queued by `resume_gdd`.
  """

  alias SymmetryControl.Db
  alias SymmetryControl.ExecutionWorld
  alias SymmetryControl.Fixtures
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Advance
  alias SymmetryControl.Workrooms.Query

  def world(opts \\ []) do
    bundle_id = Fixtures.bundle_revision()
    world = ExecutionWorld.new(opts)
    task = Db.row!("tasks", id: world.task_id)

    {:ok, resumed} =
      Gdd.resume_gdd(world.task_id, world.session, %{
        expected_driver_revision: task.driver_revision,
        expected_mode_generation: task.mode_generation
      })

    Map.merge(world, %{bundle_id: bundle_id, first_request_id: resumed.execution_request_id})
  end

  @doc "Queues and admits a request for `stage`. Adds `:subject` to the run handle."
  def stage_run!(world, stage, opts \\ []) do
    subject = Keyword.get_lazy(opts, :subject, &Fixtures.oid/0)
    task = Db.row!("tasks", id: world.task_id)
    room = Query.fetch_room!(world.room_id)

    # Retire whatever is still queued so admission picks this stage.
    for request <- Db.rows("execution_requests", workroom_id: world.room_id, state: "pending") do
      Db.update!("execution_requests", [id: request.id], state: "superseded")
    end

    request_id =
      Advance.enqueue_stage_request!(task, room, stage, System.unique_integer([:positive]), %{
        "stage" => stage,
        "mode_generation" => task.mode_generation,
        "subject_commit_oid" => subject,
        "bundle_revision_id" => task.active_bundle_revision_id
      })

    world |> ExecutionWorld.admit!(%{request_id: request_id}) |> Map.put(:subject, subject)
  end

  @doc "Attributes for `Gdd.Intents.create/2` matching the Task's current tuple."
  def intent_attrs(world, stage, subject \\ Fixtures.oid(), overrides \\ %{}) do
    task = Db.row!("tasks", id: world.task_id)

    %{
      task_id: task.id,
      mode_generation: task.mode_generation,
      stage: stage,
      subject_commit_oid: subject,
      contract_rev: task.current_contract_rev,
      check_policy_sha256: task.check_policy_sha256,
      bundle_revision_id: task.active_bundle_revision_id
    }
    |> Map.merge(if stage == "publish", do: %{destination: destination()}, else: %{})
    |> Map.merge(Map.new(overrides))
  end

  def destination(overrides \\ %{}) do
    Map.merge(
      %{
        "provider" => "github",
        "repository" => "acme/widgets",
        "source_branch" => "symmetry/change",
        "target_branch" => "main",
        "expected_author" => "symmetry-bot"
      },
      overrides
    )
  end
end
