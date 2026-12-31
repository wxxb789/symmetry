defmodule SymmetryControl.Workrooms.DriverTest do
  @moduledoc "The driver seat: compare-and-set takeover and atomic Pause & Take Over."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Query

  setup do
    world = World.new()
    %{world: world, teammate: Fixtures.sign_in()}
  end

  defp task(world), do: row!("tasks", id: world.task_id)

  defp seat(world) do
    task = task(world)
    {task.driver_user_id, task.driver_revision, task.execution_mode, task.mode_generation}
  end

  defp take(world, credential, attrs \\ %{}) do
    Driver.take_driver(
      world.task_id,
      credential,
      Map.merge(%{expected_driver_user_id: world.user.id, expected_driver_revision: 1}, attrs)
    )
  end

  defp pause(world, credential, attrs \\ %{}) do
    Driver.pause_take_over(
      world.task_id,
      credential,
      Map.merge(%{expected_driver_revision: 1, expected_mode_generation: task(world).mode_generation}, attrs)
    )
  end

  defp driver_events(world), do: count("room_events", workroom_id: world.room_id, kind: "driver_changed")

  test "reading the room and posting never move the seat", %{world: world, teammate: teammate} do
    before = seat(world)

    {:ok, _} = Query.join(world.room_id, teammate, 0, 0)
    {:ok, _} = Query.room_state_projection(world.room_id)
    World.post!(%{world | session: teammate}, "@codex hello")

    assert seat(world) == before
    assert count("gdd_stage_intents", task_id: world.task_id) == 0
  end

  test "take requires the current holder and revision", %{world: world, teammate: teammate} do
    assert take(world, teammate, %{expected_driver_revision: 2}) == {:error, :driver_revision_mismatch}
    assert take(world, teammate, %{expected_driver_user_id: teammate.user_id}) == {:error, :driver_revision_mismatch}
    assert {driver_events(world), elem(seat(world), 1)} == {0, 1}

    bound = task(world)

    assert {:ok, %{driver_revision: 2, replayed: false, event: %{"kind" => "driver_changed"}}} = take(world, teammate)

    assert %{driver_user_id: holder, host_instance_id: host, worktree_id: worktree} = task(world)
    assert {holder, host, worktree} == {teammate.user_id, bound.host_instance_id, bound.worktree_id}

    assert {:ok, %{replayed: true, driver_revision: 2}} =
             take(world, teammate, %{expected_driver_user_id: teammate.user_id, expected_driver_revision: 2})

    assert driver_events(world) == 1
  end

  test "take and pause replay a client command and refuse a changed body", ctx do
    %{world: world, teammate: teammate} = ctx
    take_attrs = %{client_command_id: "take-1"}
    {:ok, first} = take(world, teammate, take_attrs)

    assert {:ok, %{replayed: true, event_seq: seq}} = take(world, teammate, take_attrs)
    assert seq == first.event_seq

    assert take(world, teammate, Map.put(take_attrs, :expected_driver_revision, 2)) ==
             {:error, :idempotency_conflict}

    pause_attrs = %{client_command_id: "pause-1", expected_driver_revision: 2, expected_mode_generation: 1}
    {:ok, _} = pause(world, world.session, pause_attrs)
    assert {:ok, %{replayed: true}} = pause(world, world.session, pause_attrs)

    assert pause(world, world.session, %{pause_attrs | expected_mode_generation: 2}) ==
             {:error, :idempotency_conflict}

    assert driver_events(world) == 2
  end

  test "pause takes the seat, returns to interactive mode, aborts writers and expires approvals", ctx do
    %{world: world, teammate: teammate} = ctx
    run = World.run!(world)
    turn = World.start_turn!(world, run)

    {:ok, approval} =
      Approvals.request(world.room_id, run.run_id, run.credential, %{
        turn_id: turn.turn_id,
        claim_id: run.claim_id,
        payload: %{"tool" => "shell"}
      })

    update!("tasks", [id: world.task_id], execution_mode: "gdd")
    before = seat(world)

    assert pause(world, teammate, %{expected_driver_revision: 7}) == {:error, :driver_revision_mismatch}
    assert pause(world, teammate, %{expected_mode_generation: 99}) == {:error, :mode_generation_mismatch}
    assert seat(world) == before
    assert rows("run_commands", run_id: run.run_id) == []

    generation = task(world).mode_generation

    assert {:ok, %{driver_revision: 2, mode_generation: next, pausing: true, abort_commands: [abort]}} =
             pause(world, teammate)

    assert next == generation + 1
    assert abort.kind == "abort"
    assert seat(world) == {teammate.user_id, 2, "interactive", next}
    assert [%{kind: "abort"}] = rows("run_commands", run_id: run.run_id)
    assert row!("approval_requests", id: approval.approval_id).status == "expired"
    assert row!("runs", id: run.run_id).state == "stopping"
  end
end
