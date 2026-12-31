defmodule SymmetryControl.Archive.Dreaming.DispatchTest do
  # async: false because of application env and global telemetry handlers.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Worker
  alias SymmetryControl.ArchiveWorld

  setup do
    world = ArchiveWorld.new()
    %{turn_ids: [turn_id]} = ArchiveWorld.session!(world, ["evidence"])
    test = self()

    stub = fn prompt ->
      send(test, :model_called)
      claim = %{turns: Enum.map(prompt["turns"], &Map.take(&1, ["turn_id", "content_text"]))}
      {:ok, ArchiveWorld.proposal(claim, "note", "evidence")}
    end

    ArchiveWorld.dream_env(stub: stub)
    {:ok, world: world, turn_id: turn_id}
  end

  @doc false
  def quarantine_on_event(_event, _measurements, _metadata, {world, turn_id}),
    do: {:ok, _} = ArchiveWorld.quarantine(world, [turn_id])

  # Quarantines the input from inside the worker process when it reaches `hook`.
  defp quarantine_at(ctx, hook) do
    handler = {__MODULE__, make_ref()}
    event = [:symmetry_control, :archive, :dreaming, hook]
    :ok = :telemetry.attach(handler, event, &__MODULE__.quarantine_on_event/4, {ctx.world, ctx.turn_id})
    on_exit(fn -> :telemetry.detach(handler) end)
  end

  defp work(ctx) do
    assert Worker.perform(%Oban.Job{id: 1, args: %{"project_id" => ctx.world.project_id}}) == :ok
    %{id: claim_id} = row!("dream_batch_claims", project_id: ctx.world.project_id)
    row!("dream_claim_attempts", dream_batch_id: claim_id)
  end

  test "quarantine before dispatch preparation aborts it", ctx do
    {:ok, claim} = Dreaming.claim(ctx.world.project_id, owner: "w")
    {:ok, _} = ArchiveWorld.quarantine(ctx.world, [ctx.turn_id])

    assert Dreaming.prepare_dispatch(claim) == {:error, :quarantined_input}
    assert row!("dream_claim_attempts", claim_attempt_id: claim.attempt_id).dispatch_state == "revoked"
  end

  test "quarantine between preparation and admission keeps the model uncalled", ctx do
    quarantine_at(ctx, :before_egress)

    assert %{admitted_at: nil, actual_spend_microusd: 0} = work(ctx)
    refute_received :model_called
  end

  test "quarantine of an admitted attempt marks it for abort rather than revoked", ctx do
    {:ok, claim} = Dreaming.claim(ctx.world.project_id, owner: "w")
    {:ok, _} = Dreaming.prepare_dispatch(claim)
    :ok = Dreaming.admit_dispatch_egress(claim.claim_id, claim.attempt_id, "w")
    {:ok, _} = ArchiveWorld.quarantine(ctx.world, [ctx.turn_id])

    assert row!("dream_claim_attempts", claim_attempt_id: claim.attempt_id).dispatch_state ==
             "quarantine_pending_abort"
  end

  test "quarantine after admission lets the call finish but publishes nothing", ctx do
    quarantine_at(ctx, :after_admission)

    assert %{admitted_at: %DateTime{}} = work(ctx)
    assert_received :model_called
    assert count("memory_revisions", project_id: ctx.world.project_id) == 0
  end
end
