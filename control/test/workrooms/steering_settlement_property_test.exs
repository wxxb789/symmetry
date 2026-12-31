defmodule SymmetryControl.Workrooms.SteeringSettlementPropertyTest do
  use SymmetryControl.DataCase
  use ExUnitProperties

  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering

  # An op that does not apply to the current state is refused by the product; that is
  # part of the sequence, and the invariants must hold regardless.
  @ops [:post, :discuss, :start, :publish, :hold, :applied, :not_applied, :unknown]

  property "any post/start/publish/hold/ack sequence keeps dispositions, watermark, hops and commands consistent" do
    user = Fixtures.user()
    shared = [user: user, instance: Fixtures.enroll(user), project_id: Fixtures.project()]

    check all(
            ops <- list_of(tuple({member_of(@ops), integer(0..3)}), min_length: 4, max_length: 12),
            max_runs: 15
          ) do
      world = World.new(shared)
      run = World.run!(world)
      World.start_turn!(world, run, turn_id: "t0")

      Enum.reduce(ops, 0, fn {op, pick}, turn ->
        turn = apply_op(op, pick, world, run, turn)
        assert_consistent(world, run)
        turn
      end)
    end
  end

  defp apply_op(:post, _pick, world, _run, turn) do
    World.post!(world, "@codex @claude_code go")
    turn
  end

  defp apply_op(:discuss, _pick, world, _run, turn) do
    World.post!(world, "[discuss] note")
    turn
  end

  defp apply_op(:start, _pick, _world, run, turn) do
    case Steering.start_turn(run.run_id, run.credential, World.turn_attrs(run, turn_id: "t#{turn + 1}")) do
      {:ok, _} -> turn + 1
      {:error, :turn_already_active} -> turn
    end
  end

  defp apply_op(:publish, _pick, world, run, turn) do
    World.publish(world, run, "t#{turn}", "@claude_code reply")
    turn
  end

  defp apply_op(:hold, _pick, world, run, turn) do
    attrs = %{turn_id: "t#{turn}", body: "draft", claim_id: run.claim_id}
    Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, attrs)
    turn
  end

  defp apply_op(op, pick, _world, run, turn) do
    case "run_commands" |> rows(run_id: run.run_id, kind: "steer") |> Enum.sort_by(& &1.command_seq) do
      [] ->
        turn

      commands ->
        command = Enum.at(commands, rem(pick, length(commands)))
        attrs = %{turn_id: command.target_turn_id, claim_id: run.claim_id}

        case op do
          :applied ->
            Steering.ack_applied(run.run_id, command.id, run.credential, attrs)

          _ ->
            status = if op == :unknown, do: "unknown", else: "not_applied_proven"
            Steering.resolve_unapplied(run.run_id, command.id, run.credential, Map.put(attrs, :status, status))
        end

        turn
    end
  end

  defp assert_consistent(world, run) do
    room = row!("workrooms", id: world.room_id)
    requests = rows("execution_requests", workroom_id: world.room_id)
    initial = Enum.reject(requests, &(&1.kind == "reconcile_draft"))

    assert length(Enum.uniq_by(initial, &{&1.cause_event_seq, &1.target_agent_profile})) == length(initial)
    assert row!("runs", id: run.run_id).observed_room_seq <= room.room_seq
    assert room.agent_hops_remaining >= 0

    for command <- rows("run_commands", run_id: run.run_id, kind: "steer") do
      tracker =
        Enum.find(initial, &(&1.cause_event_seq == command.covered_room_seq and &1.target_agent_profile == "codex"))

      expected =
        case command.state do
          "pending" -> {"steer", "pending"}
          "applied" -> {tracker.disposition, "applied"}
          "rejected" -> {"wake", "pending"}
          "unknown" -> {"steer_unknown", "pending"}
        end

      assert {tracker.disposition, tracker.state} == expected
      assert tracker.disposition in ["steer", "steer_unknown"] or command.state == "rejected"
    end
  end
end
