defmodule SymmetryControl.Gdd.IntentReconcileTest do
  use SymmetryControl.DataCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd

  setup do: %{world: GddFixtures.world()}

  test "a fenced intent moves only to a proven state, reported by its admitting instance", %{world: world} do
    {intent, _run} = admitted!(world, "gates")
    update!("gdd_stage_intents", [id: intent.id], state: "potentially_issued")

    assert {:error, :invalid_receipt} = reconcile(world, intent, "succeeded", %{})

    assert {:error, :unverified_readback} =
             reconcile(world, intent, "already_issued", %{"verified_head_oid" => true})

    assert {:error, :invalid_state} = reconcile(world, intent, "potentially_issued")

    peer = %{world | instance: Fixtures.enroll(world.user)}
    assert {:error, :unauthorized} = reconcile(peer, intent, "succeeded")

    forged = %{"task_id" => intent.task_id, "action_key" => intent.action_key, "stage" => "review"}

    assert {:error, :idempotency_conflict} =
             Gdd.reconcile_intent(intent.id, world.instance.id, "failed", %{}, envelope: forged)

    assert intent_row(intent).state == "potentially_issued"
    assert {:ok, %{state: "already_issued"}, :accepted} = reconcile(world, intent, "already_issued")
  end

  test "an admitted publish that never sent can be reconciled as aborted", %{world: world} do
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    {intent, _run} = admitted!(world, "publish")
    receipt = %{"aborted_phase" => "preflight", "outcome" => "transport_failed", "detail" => "offline"}

    assert {:ok, %{state: "aborted_before_send"}, :accepted} =
             reconcile(world, intent, "aborted_before_send", receipt)
  end

  test "an early readback does not fence a sender whose lease is still live", %{world: world} do
    {intent, run} = admitted!(world, "review")

    World.travel!(run, :expiry)
    assert {:ok, %{state: "dispatch_admitted"}, :replayed} = reconcile(world, intent, "unknown_needs_readback", %{})
    assert intent_row(intent).state == "dispatch_admitted"

    World.travel!(run, :expired)
    assert {:ok, %{state: "unknown_needs_readback"}, :accepted} = reconcile(world, intent, "unknown_needs_readback", %{})
  end
end
