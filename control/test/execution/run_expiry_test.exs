defmodule SymmetryControl.Execution.RunExpiryTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Runs
  alias SymmetryControl.Runs.ExpiryWorker

  setup do
    World.freeze!()
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  test "the reaper ends a Run once, strictly after lease + 480s", %{world: world, run: run} do
    lease = World.lease_expires_at(run)

    World.travel!(run, :grace_end)
    assert {:ok, :not_expired} = Runs.expire_run(run.run_id)
    assert Runs.expire_overdue_runs() == 0

    World.travel!(run, :past_grace)
    assert {:ok, :expired} = Runs.expire_run(run.run_id)
    assert {:ok, :already_settled} = Runs.expire_run(run.run_id)

    assert row!("runs", id: run.run_id).state == "failed"
    assert row!("execution_requests", id: run.request_id).state == "held_for_human"
    assert World.claim(world).owner_run_id == run.run_id
    assert World.lease_expires_at(run) == lease

    assert {:error, :terminal_already_settled} = World.settle(run)

    assert {:error, :terminal_already_settled} =
             Runs.record_progress(run.run_id, %{claim_id: run.claim_id}, run.credential)
  end

  test "the Oban expiry worker ends overdue Runs only", %{world: world, run: run} do
    World.travel!(run, :past_grace)
    fresh = World.run!(world, access: :readonly, agent: "claude_code")

    assert :ok = ExpiryWorker.perform(%Oban.Job{})

    assert row!("runs", id: run.run_id).state == "failed"
    assert row!("runs", id: fresh.run_id).state == "claimed"
  end
end
