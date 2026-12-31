defmodule SymmetryControl.Gdd.AdvanceTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  @stages ~w(implement simplify review gates publish)

  test "the stage order ends at publish" do
    assert Enum.map(@stages, &Gdd.next_stage/1) == tl(@stages) ++ [nil]
  end

  test "each positive receipt enqueues one successor request that carries the resume context" do
    project_id = Fixtures.project()

    repository_id =
      Fixtures.repository(project_id, provider: "azure_devops", full_name: "fallback/coords/widgets", external_id: "r-9")

    Fixtures.trigger(repository_id, %{provider: "azure_devops", organization: "acme", project_name: "core"})
    world = GddFixtures.world(project_id: project_id)
    pause!(world)

    {:ok, resumed} = resume(world, %{base_branch: "release/2026", consented_paths: ["src/a.ex"]})

    context = %{
      "mode_generation" => resumed.mode_generation,
      "base_branch" => "release/2026",
      "bundle_revision_id" => resumed.bundle_revision_id,
      "contract_rev" => resumed.contract_rev,
      "check_policy_sha256" => resumed.check_policy_sha256,
      "consented_paths" => ["src/a.ex"],
      "provider" => "azure_devops",
      "organization" => "acme",
      "project" => "core",
      "repository_id" => "r-9"
    }

    subject = Fixtures.oid()

    Enum.reduce(@stages, resumed.execution_request_id, fn stage, request_id ->
      request = row!("execution_requests", id: request_id)
      assert {request.stage, request.state} == {stage, "pending"}
      assert Map.take(request.seed_payload, Map.keys(context)) == context, stage

      seeded_subject =
        request.seed_payload[
          if(stage == "simplify", do: "input_subject_commit_oid", else: "subject_commit_oid")
        ]

      if stage != "implement", do: assert(seeded_subject == subject, stage)

      run = World.admit!(world, request_id: request_id)
      if stage in ~w(implement simplify), do: freeze_subject!(world, run, subject)
      intent = create!(world, stage, subject)
      {:ok, _, :admitted} = admit(world, intent, run)
      {:ok, {:accepted, _}} = record(world, intent, "succeeded")
      {:ok, {:replayed, _}} = record(world, intent, "succeeded")
      if stage in ~w(implement simplify), do: finish_writer!(world, run)

      pending = rows("execution_requests", task_id: world.task_id, state: "pending")

      case Gdd.next_stage(stage) do
        nil ->
          assert pending == []

        next ->
          assert [%{stage: ^next, id: id}] = pending
          id
      end
    end)
  end

  test "a negative receipt, or a task outside gdd mode, enqueues nothing" do
    world = GddFixtures.world()
    {failed, _} = admitted!(world, "review")
    {:ok, {:accepted, _}} = record(world, failed, "failed", %{})

    {triggered, _} = admitted!(world, "gates", subject: failed.subject_commit_oid)
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    {:ok, {:accepted, _}} = record(world, triggered, "succeeded")

    assert rows("execution_requests", task_id: world.task_id, state: "pending") == []
  end
end
