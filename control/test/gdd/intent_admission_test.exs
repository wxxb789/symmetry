defmodule SymmetryControl.Gdd.IntentAdmissionTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  setup do: %{world: GddFixtures.world()}

  test "admission binds the intent only to the matching, fenced run", %{world: world} do
    subject = Fixtures.oid()
    intent = create!(world, "review", subject)
    run = run!(world, "review", subject: subject)
    other_subject = run!(world, "review")
    other_stage = run!(world, "gates", subject: subject)
    elsewhere = GddFixtures.world(user: world.user, instance: world.instance)
    other_task = run!(elsewhere, "review", subject: subject)

    for {label, candidate, opts} <- [
          {"wrong subject", other_subject, []},
          {"wrong stage", other_stage, []},
          {"wrong task", other_task, []},
          {"wrong claim", run, [fence: %{claim_id: Ecto.UUID.generate()}]},
          {"no fence", run, [fence: nil]}
        ] do
      assert {:error, :ownership_lost} = admit(world, intent, candidate, opts), label
    end

    peer = %{world | instance: Fixtures.enroll(world.user)}
    assert {:error, :unauthorized} = admit(peer, intent, run)
    assert {:error, :run_required} = Gdd.admit_intent(intent.id, world.instance.id)

    for {table, filters, changes} <- [
          {"runs", [id: run.run_id], [bundle_revision_id: Fixtures.bundle_revision()]},
          {"execution_requests", [id: run.request_id], [kind: "gate_check"]},
          {"execution_requests", [id: run.request_id], [disposition: "wake"]}
        ] do
      original = row!(table, filters)
      update!(table, filters, changes)
      assert {:error, :ownership_lost} = admit(world, intent, run), inspect(changes)
      update!(table, filters, Enum.map(changes, fn {key, _} -> {key, original[key]} end))
    end

    assert intent_row(intent).state == "pending"

    assert {:ok, %{state: "dispatch_admitted"} = admitted, :admitted} = admit(world, intent, run)
    assert {admitted.admitted_instance_id, admitted.admitted_run_id} == {world.instance.id, run.run_id}
  end

  test "an admitted intent grants one external effect", %{world: world} do
    {intent, run} = admitted!(world, "review")
    other = run!(world, "review", subject: run.subject)

    assert {:ok, %{state: "dispatch_admitted"}, :replay_readback_only} = admit(world, intent, run)
    assert {:error, :ownership_lost} = admit(world, intent, other)
    assert {:error, :ownership_lost} = admit(world, intent, run, fence: nil)

    peer = %{world | instance: Fixtures.enroll(world.user)}
    assert {:error, :ownership_lost} = admit(peer, intent, run)

    update!("gdd_stage_intents", [id: intent.id], state: "potentially_issued")
    assert {:error, :not_pending} = admit(world, intent, run)

    assert {:ok, _, :accepted} = reconcile(world, intent, "succeeded")
    assert {:ok, _, :replayed} = reconcile(world, intent, "succeeded")
    assert {:error, :not_reconcilable} = reconcile(world, intent, "failed", %{})
    assert {:error, :not_pending} = admit(world, intent, run)
  end

  test "admission refuses a tuple that advanced after create", %{world: world} do
    run = run!(world, "review")
    intent = create!(world, "review", run.subject)
    task = task(world)

    for changes <- [
          [current_contract_rev: task.current_contract_rev + 1],
          [check_policy_sha256: :binary.copy(<<3>>, 32)],
          [active_bundle_revision_id: Fixtures.bundle_revision()]
        ] do
      update!("tasks", [id: world.task_id], changes)
      assert {:error, :tuple_mismatch} = admit(world, intent, run), inspect(changes)
      update!("tasks", [id: world.task_id], Enum.map(changes, fn {key, _} -> {key, task[key]} end))
    end
  end

  test "the publish destination is immutable", %{world: world} do
    subject = Fixtures.oid()
    intent = create!(world, "publish", subject)
    other = GddFixtures.destination(%{"target_branch" => "release"})

    assert {:error, :idempotency_conflict} = create(world, "publish", subject, %{destination: other})

    run = run!(world, "publish", subject: subject)
    assert {:error, :destination_immutable} = admit(world, intent, run, destination: other)
  end

  test "publish waits for positive review and gates receipts on the same tuple and subject", %{world: world} do
    subject = Fixtures.oid()
    intent = create!(world, "publish", subject)
    publish = run!(world, "publish", subject: subject)

    assert {:error, :fresh_stages_required} = admit(world, intent, publish)

    pass!(world, "review", subject)
    {gates, _} = admitted!(world, "gates", subject: subject)
    {:ok, {:accepted, _}} = record(world, gates, "failed", %{})
    assert {:error, :fresh_stages_required} = admit(world, intent, publish)

    update!("gdd_stage_intents", [id: gates.id], state: "already_issued")
    assert {:ok, _, :admitted} = admit(world, intent, publish)
  end

  test "a trigger task publishes without review or gates, but only from its own run", %{world: world} do
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    subject = Fixtures.oid()
    intent = create!(world, "publish", subject)

    elsewhere = GddFixtures.world(user: world.user, instance: world.instance)
    assert {:error, :ownership_lost} = admit(world, intent, run!(elsewhere, "publish", subject: subject))
    assert {:ok, _, :admitted} = admit(world, intent, run!(world, "publish", subject: subject))
  end
end
