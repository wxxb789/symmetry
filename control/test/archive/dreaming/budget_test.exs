defmodule SymmetryControl.Archive.Dreaming.BudgetTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.ArchiveWorld

  @daily 10_000_000

  setup do
    ArchiveWorld.dream_env()
    world = ArchiveWorld.new()
    ArchiveWorld.session!(world, ["x"])
    {:ok, claim} = Dreaming.claim(world.project_id, owner: "w")
    {:ok, world: world, claim: claim, reserved: claim.reserved_budget_microusd}
  end

  defp remaining(ctx), do: Dreaming.budget_remaining(ctx.world.project_id)

  defp attempt!(ctx, changes) do
    update!("dream_claim_attempts", [claim_attempt_id: ctx.claim.attempt_id], changes)
  end

  test "unsettled reservations carry over midnight; settled spend counts on its finish day", ctx do
    yesterday = DateTime.shift(DateTime.utc_now(), day: -1)
    assert remaining(ctx) == @daily - ctx.reserved

    attempt!(ctx, started_at: yesterday)
    assert remaining(ctx) == @daily - ctx.reserved

    Dreaming.settle_spend(ctx.claim.attempt_id, 70)
    assert remaining(ctx) == @daily - 70

    attempt!(ctx, finished_at: yesterday)
    assert remaining(ctx) == @daily
  end

  test "overspend is charged in full", ctx do
    Dreaming.settle_spend(ctx.claim.attempt_id, ctx.reserved + 5_000)

    assert row!("dream_claim_attempts", claim_attempt_id: ctx.claim.attempt_id).finished_at
    assert remaining(ctx) == @daily - ctx.reserved - 5_000
  end

  test "a failure with zero spend releases the reservation", ctx do
    :ok = Dreaming.fail(ctx.claim.claim_id, ctx.claim.attempt_id, "w", :aborted, actual_spend_microusd: 0)
    assert remaining(ctx) == @daily
  end

  test "a reservation that does not fit the daily budget is refused", ctx do
    :ok = Dreaming.fail(ctx.claim.claim_id, ctx.claim.attempt_id, "w", :aborted, actual_spend_microusd: 0)
    ArchiveWorld.dream_env(daily_budget_microusd: ctx.reserved - 1)

    assert Dreaming.claim(ctx.world.project_id, owner: "w") == {:error, :budget_exhausted}
  end
end
