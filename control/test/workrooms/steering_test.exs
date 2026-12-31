defmodule SymmetryControl.Workrooms.SteeringTest do
  @moduledoc "Settlement of a steer command: applied receipts, proven or unknown non-application."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering

  setup do
    world = World.new()
    run = World.run!(world)
    %{observed_room_seq: seed} = World.start_turn!(world, run, turn_id: "t1")
    %{world: world, run: run, seed: seed}
  end

  # Posts a steer and returns its command.
  defp steer!(world) do
    %{seq: seq, dispositions: %{"codex" => "steer"}} = World.post!(world, "@codex also this")
    row!("run_commands", covered_room_seq: seq, kind: "steer", run_id: run_id(world))
  end

  defp run_id(world), do: World.claim(world).owner_run_id

  defp applied(run, command_id, attrs \\ %{}) do
    Steering.ack_applied(run.run_id, command_id, run.credential, ack(run, attrs))
  end

  defp unapplied(run, command_id, status) do
    Steering.resolve_unapplied(run.run_id, command_id, run.credential, ack(run, status: status))
  end

  defp ack(run, attrs), do: Map.merge(%{turn_id: "t1", claim_id: run.claim_id}, Map.new(attrs))

  defp watermark(run), do: row!("runs", id: run.run_id).observed_room_seq

  defp tracker(command) do
    request = row!("execution_requests", cause_event_seq: command.covered_room_seq, target_agent_profile: "codex")
    {request.disposition, request.state}
  end

  defp command_state(command), do: row!("run_commands", id: command.id).state

  defp close_turn!(world, run) do
    {:ok, _} =
      Messages.hold_stale_reply(world.room_id, run.run_id, run.credential, %{
        turn_id: "t1",
        body: "stale",
        claim_id: run.claim_id
      })
  end

  test "an applied receipt advances the contiguous watermark exactly once", %{world: world, run: run, seed: seed} do
    first = steer!(world)
    second = steer!(world)
    assert watermark(run) == seed

    assert {:error, :non_contiguous_covered_seq} = applied(run, second.id)
    assert {:error, :ownership_lost} = applied(run, first.id, claim_id: Ecto.UUID.generate())
    assert {:error, :turn_mismatch} = applied(run, first.id, turn_id: "t2")
    assert {:error, :covered_seq_mismatch} = applied(run, first.id, covered_room_seq: seed + 5)
    assert watermark(run) == seed

    assert {:ok, %{replayed: false, advanced: true, seq: seq}} = applied(run, first.id)
    assert seq == seed + 1
    assert {:ok, %{replayed: true, seq: ^seq}} = applied(run, first.id)
    assert watermark(run) == seed + 1
    assert tracker(first) == {"steer", "applied"}
    assert {:error, :already_applied} = unapplied(run, first.id, "not_applied_proven")

    assert {:ok, %{seq: next}} = applied(run, second.id)
    assert next == seed + 2
  end

  test "an applied receipt after the turn closed settles without advancing, reopening or waking", context do
    %{world: world, run: run, seed: seed} = context
    command = steer!(world)
    close_turn!(world, run)

    assert {:ok, %{advanced: false, seq: ^seed}} = applied(run, command.id)

    assert %{active_turn_id: nil, observed_room_seq: ^seed} = row!("runs", id: run.run_id)
    assert command_state(command) == "applied"
    assert tracker(command) == {"steer", "applied"}
  end

  test "proven non-application turns the steer into exactly one runnable wake", %{world: world, run: run} do
    command = steer!(world)
    requests = count("execution_requests", workroom_id: world.room_id)

    assert {:ok, %{replayed: false, disposition: "wake"}} = unapplied(run, command.id, "not_applied_proven")
    assert {:ok, %{replayed: true, disposition: "wake"}} = unapplied(run, command.id, "not_applied_proven")
    assert {:error, :conflicting_disposition} = unapplied(run, command.id, "unknown")
    assert {:error, :not_steer_tracker} = applied(run, command.id)

    assert tracker(command) == {"wake", "pending"}
    assert command_state(command) == "rejected"
    assert count("execution_requests", workroom_id: world.room_id) == requests
  end

  test "unknown delivery is held, never reissued or downgraded, but may still be applied", context do
    %{world: world, run: run, seed: seed} = context
    command = steer!(world)

    assert {:ok, %{replayed: false, disposition: "steer_unknown"}} = unapplied(run, command.id, "unknown")
    assert {:ok, %{replayed: true, disposition: "steer_unknown"}} = unapplied(run, command.id, "unknown")
    assert {:error, :held_steer_unknown} = unapplied(run, command.id, "not_applied_proven")
    assert tracker(command) == {"steer_unknown", "pending"}
    assert command_state(command) == "unknown"
    assert Command.pending(world.room_id, run.credential) == []

    assert {:ok, %{advanced: true}} = applied(run, command.id)
    assert watermark(run) == seed + 1
  end

  test "only steer commands take steer receipts", %{world: world, run: run} do
    abort = Command.insert_run_command!(run.run_id, "abort", [])

    assert {:error, :not_steer_command} = applied(run, abort.id)
    assert {:error, :not_steer_command} = unapplied(run, abort.id, "not_applied_proven")
    assert {:error, :command_not_found} = applied(run, Ecto.UUID.generate())
    assert {:error, :invalid_status} = unapplied(run, abort.id, "applied")
    assert row!("run_commands", id: abort.id).state == "pending"
    assert count("execution_requests", workroom_id: world.room_id) == 1
  end
end
