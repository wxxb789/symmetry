defmodule SymmetryControl.Gdd.StageReceiptTest do
  use SymmetryControlWeb.ConnCase

  import SymmetryControl.Gdd.Steps

  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd.Intents

  setup do: %{world: GddFixtures.world()}

  defp put_receipt(instance, intent, state \\ "succeeded") do
    body = receipt_body(intent, state, proof(intent.stage, intent.subject_commit_oid))
    instance.token |> as() |> json_put("/api/v2/receipts/effects/#{intent.action_key}", body)
  end

  test "only the admitting instance settles an admitted intent, and replays are acknowledged", %{world: world} do
    run = run!(world, "review")
    intent = create!(world, "review", run.subject)

    assert %{"error" => "ownership_lost"} = json_response(put_receipt(world.instance, intent), 409)

    {:ok, _, :admitted} = admit(world, intent, run)
    peer = Fixtures.enroll(world.user)

    assert %{"error" => "unauthorized_credential_class"} = json_response(put_receipt(peer, intent), 403)

    key = intent.action_key
    ack = %{"kind" => "external_effect", "id" => key, "replayed" => false, "outcome" => "accepted"}

    assert json_response(put_receipt(world.instance, intent), 200) == ack

    assert json_response(put_receipt(world.instance, intent), 200) == %{
             ack
             | "replayed" => true,
               "outcome" => "replayed"
           }

    assert %{"error" => "idempotency_conflict"} = json_response(put_receipt(world.instance, intent, "failed"), 409)
  end

  test "the admitted run must still match the intent's task, stage, kind and subject", %{world: world} do
    {intent, run} = admitted!(world, "review")
    chat = World.run!(world, access: :readonly)
    wrong_stage = run!(world, "gates", subject: run.subject)
    elsewhere = GddFixtures.world(user: world.user, instance: world.instance)
    other_task = run!(elsewhere, "review", subject: run.subject)

    for {label, table, filters, changes} <- [
          {"chat run", "gdd_stage_intents", [id: intent.id], [admitted_run_id: chat.run_id]},
          {"wrong-stage run", "gdd_stage_intents", [id: intent.id], [admitted_run_id: wrong_stage.run_id]},
          {"other task's run", "gdd_stage_intents", [id: intent.id], [admitted_run_id: other_task.run_id]},
          {"wrong request kind", "execution_requests", [id: run.request_id], [kind: "gate_check"]},
          {"wrong subject", "runs", [id: run.run_id], [subject_commit_oid: Fixtures.oid()]},
          {"no subject", "runs", [id: run.run_id], [subject_commit_oid: nil]},
          {"superseded generation", "tasks", [id: world.task_id], [mode_generation: intent.mode_generation + 1]}
        ] do
      original = row!(table, filters)
      update!(table, filters, changes)

      assert %{"error" => "ownership_lost"} = json_response(put_receipt(world.instance, intent), 409), label
      update!(table, filters, Enum.map(changes, fn {key, _} -> {key, original[key]} end))
    end

    assert json_response(put_receipt(world.instance, intent), 200)
  end

  test "the schema refuses an admitted intent without a run", %{world: world} do
    {intent, _} = admitted!(world, "review")

    assert_raise Postgrex.Error, ~r/gdd_stage_intents_admitted_run_check/, fn ->
      update!("gdd_stage_intents", [id: intent.id], admitted_run_id: nil)
    end
  end

  test "a receipt must name the intent it settles", %{world: world} do
    {intent, _} = admitted!(world, "review")
    body = receipt_body(intent, "succeeded", proof("review", intent.subject_commit_oid))
    credential = world.instance.credential

    for {overrides, reason} <- [
          {%{"action_key" => "other"}, :invalid_receipt},
          {%{"state" => "pending"}, :invalid_receipt},
          {%{"task_id" => Ecto.UUID.generate()}, :receipt_not_found},
          {%{"stage" => "gates"}, :idempotency_conflict},
          {%{"subject_commit_oid" => Fixtures.oid()}, :idempotency_conflict}
        ] do
      assert {:error, ^reason} = Intents.record_receipt(intent.action_key, Map.merge(body, overrides), credential),
             inspect(overrides)
    end
  end

  # Publish has no terminal-run tolerance: after its Run ends it settles through reconcile.
  for stage <- ~w(implement simplify review gates), {state, positive?} <- [{"succeeded", true}, {"failed", false}] do
    test "#{stage}: a first #{state} receipt is accepted after its run ended #{state}", %{world: world} do
      {intent, run} = admitted!(world, unquote(stage))
      {:ok, {:accepted, _}} = World.settle(run, unquote(state))
      receipt = if unquote(positive?), do: nil, else: %{}

      assert {:ok, {:accepted, _}} = record(world, intent, unquote(state), receipt)
      assert {:ok, {:replayed, _}} = record(world, intent, unquote(state), receipt)
      assert intent_row(intent).state == unquote(state)
    end

    test "#{stage}: a parked intent takes the #{state} receipt that readback confirms", %{world: world} do
      {intent, run} = admitted!(world, unquote(stage))
      parked = if unquote(positive?), do: "unknown_needs_readback", else: "potentially_issued"
      {:ok, {:accepted, _}} = record(world, intent, parked, %{"note" => "awaiting readback"})
      {:ok, {:accepted, _}} = World.settle(run, unquote(state))
      receipt = if unquote(positive?), do: nil, else: %{}

      assert {:ok, {:accepted, _}} = record(world, intent, unquote(state), receipt)
      assert intent_row(intent).state == unquote(state)
    end
  end

  test "publish: a parked intent takes the receipt that readback confirms", %{world: world} do
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    {intent, _} = admitted!(world, "publish")
    {:ok, {:accepted, _}} = record(world, intent, "potentially_issued", %{"note" => "awaiting readback"})

    assert {:ok, {:accepted, _}} = record(world, intent, "succeeded")
  end

  test "a receipt contradicting how the run ended is refused", %{world: world} do
    {intent, run} = admitted!(world, "review")
    {:ok, {:accepted, _}} = World.settle(run, "failed")

    assert {:error, :ownership_lost} = record(world, intent, "succeeded")
  end

  test "publish has no tolerance for an ended run", %{world: world} do
    update!("tasks", [id: world.task_id], execution_mode: "trigger")
    {intent, run} = admitted!(world, "publish")
    {:ok, {:accepted, _}} = World.settle(run)

    assert {:error, :ownership_lost} = record(world, intent, "succeeded")
  end

  test "a publish ACK and its readback replay as one effect in either arrival order", %{world: world} do
    update!("tasks", [id: world.task_id], execution_mode: "trigger")

    for {first, second} <- [{"succeeded", "already_issued"}, {"already_issued", "succeeded"}] do
      {intent, _} = admitted!(world, "publish")
      receipt = &Map.put(proof("publish", intent.subject_commit_oid), "outcome", &1)
      outcome = %{"succeeded" => "created", "already_issued" => "found"}

      assert {:ok, {:accepted, _}} = record(world, intent, first, receipt.(outcome[first]))
      assert {:ok, {:replayed, _}} = record(world, intent, second, receipt.(outcome[second]))

      other = Map.put(receipt.(outcome[second]), "pr_number", 8)
      assert {:error, :idempotency_conflict} = record(world, intent, second, other)

      # The next round needs a new subject under a new generation.
      update!("tasks", [id: world.task_id], mode_generation: intent.mode_generation + 1)
    end
  end
end
