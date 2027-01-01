defmodule SymmetryControl.Workrooms.LockOrderConcurrencyTest do
  @moduledoc """
  Room, worktree and claim operations racing on one domain neither deadlock nor admit
  two writers. A deadlock surfaces as a `Postgrex.Error` that crashes the racing task.

  Real connections: row-lock order needs independent PostgreSQL backends.
  """
  use SymmetryControl.ConcurrencyCase

  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.SnapshotRelay

  @rounds 4

  test "admission, release and its replay, diff report, driver take and approval resolve" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    teammate = Fixtures.sign_in()

    for _ <- 1..@rounds do
      world = World.new(user: user, instance: instance)
      run = World.run!(world)
      turn = World.start_turn!(world, run)

      {:ok, approval} =
        Approvals.request(world.room_id, run.run_id, run.credential, %{
          turn_id: turn.turn_id,
          claim_id: run.claim_id,
          payload: %{"tool" => "shell"}
        })

      [first, second] = Enum.map(["omp", "pi"], &World.request!(world, agent: &1))

      diff = %{
        run_id: run.run_id,
        claim_id: run.claim_id,
        local_worktree_id: world.worktree.local_id,
        head: Fixtures.oid()
      }

      [released, replayed, admitted_first, admitted_second | _] =
        concurrently([
          fn -> World.release(world, run) end,
          fn -> World.release(world, run) end,
          fn -> World.admit(world, request_id: first) end,
          fn -> World.admit(world, request_id: second) end,
          fn -> SnapshotRelay.report_diff_projection(world.task_id, instance.credential, diff) end,
          fn ->
            Driver.take_driver(world.task_id, teammate, %{expected_driver_user_id: user.id, expected_driver_revision: 1})
          end,
          fn -> Approvals.resolve(world.room_id, approval.approval_id, world.session, "approved") end
        ])

      assert {:ok, ack} = released
      assert replayed == {:ok, ack}

      successors = Enum.count([admitted_first, admitted_second], &match?({:ok, _}, &1))
      assert successors <= 1
      # A successor that lost the race to the release still gets the freed worktree, once.
      if successors == 0, do: assert({:ok, _} = World.admit(world, request_id: first))
      refute World.claim(world).owner_run_id in [nil, run.run_id]
    end
  end

  defp consented!(world, target) do
    candidate = %{
      candidate_oid: Fixtures.oid(),
      file_manifest_sha256: Fixtures.sha256("manifest"),
      target_instance_id: target.instance.id,
      manifest: %{"entries" => [], "total_bytes" => 0}
    }

    {:ok, staged} = SnapshotRelay.stage_candidate(world.task_id, world.instance.credential, candidate)
    {:ok, _} = SnapshotRelay.consent(staged["transfer_id"], world.session, candidate)
    Map.put(candidate, :transfer_id, staged["transfer_id"])
  end

  defp transfer(consented, target) do
    with {:ok, _} <-
           SnapshotRelay.reserve_transfer(consented.transfer_id, target.instance.credential, %{
             target_worktree_id: target.worktree.id
           }) do
      SnapshotRelay.complete_transfer(consented.transfer_id, target.instance.credential, %{
        verified_candidate_oid: consented.candidate_oid,
        verified_manifest_sha256: consented.file_manifest_sha256,
        target_worktree_id: target.worktree.id
      })
    end
  end

  test "opposite-direction transfers, and a first writer racing a transfer" do
    user = Fixtures.user()
    [here, there] = Enum.map(1..2, fn _ -> Fixtures.enroll(user) end)

    for _ <- 1..@rounds do
      left = World.new(user: user, instance: here)
      right = World.new(user: user, instance: there)
      there_copy = %{instance: there, worktree: right.worktree}
      here_copy = %{instance: here, worktree: left.worktree}
      outbound = consented!(left, there_copy)
      inbound = consented!(right, here_copy)

      results =
        concurrently([fn -> transfer(outbound, there_copy) end, fn -> transfer(inbound, here_copy) end])

      assert Enum.any?(results, &match?({:ok, %{state: "transferred"}}, &1))
      assert Enum.all?(results, &(match?({:ok, _}, &1) or &1 == {:error, :worktree_claimed}))

      # No claim row exists yet, so only the worktree row can serialize these two.
      source = World.new(user: user, instance: here)
      destination = %{instance: there, worktree: Fixtures.worktree(there)}
      pending = consented!(source, destination)
      request_id = World.request!(source)

      [admitted, moved] =
        concurrently([
          fn -> World.admit(source, request_id: request_id) end,
          fn -> transfer(pending, destination) end
        ])

      assert Enum.count([admitted, moved], &match?({:ok, _}, &1)) == 1
    end
  end
end
