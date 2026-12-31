defmodule SymmetryControl.Execution.LeaseRenewalTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Runs
  alias SymmetryControl.Worktrees

  setup do
    World.freeze!()
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp renew(run, seq),
    do: Runs.record_progress(run.run_id, %{claim_id: run.claim_id, observed_room_seq: seq}, run.credential)

  defp progress(run), do: {World.lease_expires_at(run), row!("runs", id: run.run_id).advisory_progress_seq}

  test "a live renew extends the lease to now + 600s and never lowers advisory progress", %{run: run} do
    now = World.advance!(120)
    assert {:ok, %{"observed_room_seq" => 7}} = renew(run, 7)
    assert progress(run) == {DateTime.shift(now, minute: 10), 7}

    now = World.advance!(60)
    assert {:ok, _} = renew(run, 3)
    assert progress(run) == {DateTime.shift(now, minute: 10), 7}
  end

  test "an expired lease is not renewed", %{run: run} do
    before = progress(run)
    World.travel!(run, :expired)

    assert {:error, :lease_expired} = renew(run, 9)
    assert progress(run) == before
  end

  test "renew never reopens an ended Run", %{run: run} do
    {:ok, _} = World.settle(run)
    before = progress(run)
    World.advance!(60)

    assert {:error, :terminal_already_settled} = renew(run, 9)
    assert progress(run) == before
  end

  test "an instance heartbeat does not renew a Run lease", %{world: world, run: run} do
    before = World.lease_expires_at(run)
    World.advance!(60)

    assert {:ok, _} =
             Worktrees.heartbeat(
               %{
                 "instance_id" => world.instance.id,
                 "generated_at" => DateTime.to_iso8601(DateTime.utc_now()),
                 "worktrees" => [],
                 "harness" => %{},
                 "harnesses" => []
               },
               world.instance.credential
             )

    assert World.lease_expires_at(run) == before
  end
end
