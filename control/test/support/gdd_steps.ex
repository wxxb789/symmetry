defmodule SymmetryControl.Gdd.Steps do
  @moduledoc """
  Stage Intent verbs shared by the GDD tests, built on `Fixtures.Gdd` and `ExecutionWorld`.
  """

  alias SymmetryControl.Db
  alias SymmetryControl.ExecutionWorld, as: World
  alias SymmetryControl.Fixtures
  alias SymmetryControl.Gdd
  alias SymmetryControl.Gdd.Intents
  alias SymmetryControl.Workrooms.Driver

  @writer_stages ~w(implement simplify)

  def task(world), do: Db.row!("tasks", id: world.task_id)
  def intent_row(intent), do: Db.row!("gdd_stage_intents", id: intent.id)

  @doc "An admitted Run for `stage` whose subject is bound, writer stages included."
  def run!(world, stage, opts \\ []) do
    run = Fixtures.Gdd.stage_run!(world, stage, opts)
    if stage in @writer_stages and Keyword.get(opts, :freeze, true), do: freeze_subject!(world, run, run.subject)
    run
  end

  def freeze_subject(world, run, oid, fence \\ nil),
    do: Gdd.freeze_run_subject(run.run_id, world.instance.id, oid, fence || %{claim_id: run.claim_id})

  def freeze_subject!(world, run, oid) do
    {:ok, _} = freeze_subject(world, run, oid)
    run
  end

  def create(world, stage, subject, overrides \\ %{}),
    do: Gdd.create_intent(Fixtures.Gdd.intent_attrs(world, stage, subject, overrides), world.instance.credential)

  def create!(world, stage, subject \\ Fixtures.oid(), overrides \\ %{}) do
    {:ok, intent, :created} = create(world, stage, subject, overrides)
    intent
  end

  def admit(world, intent, run, opts \\ []) do
    opts = Keyword.merge([fence: %{claim_id: run.claim_id}], opts)
    Gdd.admit_intent(intent.id, world.instance.id, run.run_id, opts)
  end

  @doc "Run, intent and admission for `stage`: `{intent, run}`."
  def admitted!(world, stage, opts \\ []) do
    run = run!(world, stage, opts)
    intent = create!(world, stage, run.subject)
    {:ok, intent, :admitted} = admit(world, intent, run)
    {intent, run}
  end

  @doc "The smallest receipt that proves a positive outcome for `stage`."
  def proof("publish", oid) do
    %{
      "provider" => "github",
      "outcome" => "created",
      "pr_number" => 7,
      "head_oid" => oid,
      "verified_head_oid" => true
    }
  end

  def proof("review", oid), do: %{"verdict" => "approved", "verified_head_oid" => oid}
  def proof(_stage, oid), do: %{"passed" => true, "outcome" => "passed", "verified_head_oid" => oid}

  def receipt_body(intent, state, receipt) do
    %{
      "schema_version" => "symmetry.v2.gdd_stage_receipt",
      "action_key" => intent.action_key,
      "task_id" => intent.task_id,
      "stage" => intent.stage,
      "subject_commit_oid" => intent.subject_commit_oid,
      "state" => state,
      "remote_receipt" => receipt
    }
  end

  def record(world, intent, state, receipt \\ nil) do
    receipt = receipt || proof(intent.stage, intent.subject_commit_oid)
    Intents.record_receipt(intent.action_key, receipt_body(intent, state, receipt), world.instance.credential)
  end

  def reconcile(world, intent, state, receipt \\ nil) do
    receipt = receipt || proof(intent.stage, intent.subject_commit_oid)
    Gdd.reconcile_intent(intent.id, world.instance.id, state, receipt)
  end

  @doc "Takes a stage all the way to an accepted positive receipt."
  def pass!(world, stage, subject) do
    {intent, run} = admitted!(world, stage, subject: subject)
    {:ok, {:accepted, _}} = record(world, intent, "succeeded")
    {intent, run}
  end

  def pause(world, attrs \\ %{}) do
    task = task(world)

    Driver.pause_take_over(
      world.task_id,
      world.session,
      Map.merge(
        %{expected_driver_revision: task.driver_revision, expected_mode_generation: task.mode_generation},
        attrs
      )
    )
  end

  def pause!(world) do
    {:ok, receipt} = pause(world)
    receipt
  end

  def resume(world, attrs \\ %{}) do
    task = task(world)

    Gdd.resume_gdd(
      world.task_id,
      world.session,
      Map.merge(
        %{expected_driver_revision: task.driver_revision, expected_mode_generation: task.mode_generation},
        attrs
      )
    )
  end

  @doc "Stops and releases a writer Run: Stop Fact first, then the terminal settlement."
  def finish_writer!(world, run) do
    {:ok, _} = World.release(world, run)
    {:ok, {:accepted, _}} = World.settle(run)
    :ok
  end
end
