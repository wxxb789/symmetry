defmodule SymmetryControl.Workrooms.EpochBudgetPropertyTest do
  @moduledoc """
  Termination bound per epoch: at most (initial targets + max hops) x 3 logical turns
  (each may be reconciled twice) and two physical runs per turn.
  """
  use SymmetryControl.DataCase
  use ExUnitProperties

  alias SymmetryControl.Workrooms.Messages

  # Every subset of the readonly reviewer pool, spelled out: a generator of unique lists
  # over three names runs out of fresh elements and fails the run.
  @subsets [
    [],
    ~w(consultant),
    ~w(reviewer),
    ~w(security-reviewer),
    ~w(consultant reviewer),
    ~w(consultant security-reviewer),
    ~w(reviewer security-reviewer),
    ~w(consultant reviewer security-reviewer)
  ]

  property "an agent chain ends within the epoch bound whatever the agents say" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    project = Fixtures.project()

    check all(
            max_hops <- integer(0..2),
            targets <- member_of(Enum.filter(@subsets, &(length(&1) in 1..2))),
            moves <- list_of({boolean(), member_of(@subsets)}, length: 12),
            max_runs: 6
          ) do
      world = World.new(user: user, instance: instance, project_id: project)
      update!("workrooms", [id: world.room_id], max_agent_hops: max_hops)
      World.post!(world, Enum.map_join(targets, " ", &"@#{&1}"))

      drain(world, moves)

      requests = rows("execution_requests", workroom_id: world.room_id)
      room = row!("workrooms", id: world.room_id)
      logical = (length(targets) + max_hops) * 3
      runs = Enum.sum(Enum.map(requests, &count("runs", execution_request_id: &1.id)))

      assert length(requests) <= logical
      assert runs <= logical * 2
      assert Enum.all?(requests, &(&1.reconcile_attempt <= 2))
      assert room.agent_hops_remaining in 0..max_hops
    end
  end

  # Admits every queued request in turn. Each agent either replies, mentioning others, or
  # is overtaken by a newer room event and holds its draft, which queues a reconciliation.
  # Exhausted moves keep holding, the move that multiplies turns the most.
  defp drain(world, moves, budget \\ 30) do
    case World.admit(world) do
      {:error, :no_runnable_request} ->
        :ok

      {:ok, _} when budget == 0 ->
        flunk("the agent chain did not terminate")

      {:ok, receipt} ->
        {stale?, mentions} = List.first(moves, {true, []})
        finish(world, receipt, stale?, mentions)
        drain(world, Enum.drop(moves, 1), budget - 1)
    end
  end

  defp finish(world, receipt, stale?, mentions) do
    {:ok, credential} = SymmetryControl.Accounts.authenticate_run(receipt["run_id"], receipt["run_token"])
    run = %{run_id: receipt["run_id"], claim_id: receipt["claim_id"], credential: credential, receipt: receipt}
    turn = World.start_turn!(world, run).turn_id
    room = row!("workrooms", id: world.room_id)

    if stale? do
      update!("runs", [id: run.run_id], observed_room_seq: room.room_seq - 1)

      {:ok, _} =
        Messages.hold_stale_reply(world.room_id, run.run_id, credential, %{
          turn_id: turn,
          claim_id: run.claim_id,
          body: "draft"
        })
    else
      update!("runs", [id: run.run_id], observed_room_seq: room.room_seq)
      {:ok, _} = World.publish(world, run, turn, "done " <> Enum.map_join(mentions, " ", &"@#{&1}"))
    end

    {:ok, _} = World.settle(run)
  end
end
