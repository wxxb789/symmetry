defmodule SymmetryControl.Tasks.CreateTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Tasks

  setup do
    %{user: Fixtures.user(), project: Fixtures.project()}
  end

  defp promote!(ctx, room_id, overrides \\ %{}) do
    Tasks.create!(
      :promotion,
      Map.merge(
        %{project_id: ctx.project, title: "Promoted", driver_user_id: ctx.user.id, workroom: {:attach, room_id}},
        overrides
      )
    )
  end

  test "portal creation numbers the Task, opens it interactively and gives it a contract and a room", ctx do
    %{task: first} = Fixtures.task(ctx.project, ctx.user)
    %{task: task, workroom: room} = Fixtures.task(ctx.project, ctx.user, contract: "review this")

    assert task.number == first.number + 1
    assert %{state: "open", execution_mode: "interactive", current_contract_rev: 1} = row!("tasks", id: task.id)
    assert %{body: "review this"} = row!("task_contract_revisions", task_id: task.id, revision: 1)
    assert %{task_id: task_id, project_id: project_id} = row!("workrooms", id: room.id)
    assert {task_id, project_id} == {task.id, ctx.project}
  end

  test "promotion attaches the existing room and appends the builder's notice", ctx do
    room_id = Fixtures.room(ctx.project).id

    %{task: task, workroom: room, event: event} =
      promote!(ctx, room_id, %{
        event: fn task, _room -> %{kind: "system_notice", payload: %{"task_id" => task.id}} end
      })

    assert {room.id, room.task_id} == {room_id, task.id}
    assert %{"kind" => "system_notice", "payload" => %{"task_id" => task_id}} = event
    assert task_id == task.id
  end

  test "promoting a bound room conflicts, leaving no orphan Task and the first binding", ctx do
    room_id = Fixtures.room(ctx.project).id
    %{task: first} = promote!(ctx, room_id)

    assert_raise ArgumentError, "task creation rolled back: :promotion_conflict", fn -> promote!(ctx, room_id) end

    # Inside a caller's transaction the same conflict aborts that transaction itself.
    assert {:error, :promotion_conflict} = Repo.transaction(fn -> promote!(ctx, room_id) end)

    assert [%{id: only}] = rows("tasks", project_id: ctx.project)
    assert only == first.id
    assert row!("workrooms", id: room_id).task_id == first.id
  end

  test "trigger origin defaults to trigger execution, keeps the given state and records the request", ctx do
    %{task: task, workroom: room, event: event} =
      Tasks.create!(:trigger, %{
        project_id: ctx.project,
        title: "External PR review",
        state: "waiting_for_human_runner",
        event: %{kind: "system_notice", payload: %{"body" => "review request", "untrusted" => true}}
      })

    assert {task.execution_mode, task.state} == {"trigger", "waiting_for_human_runner"}
    assert room.project_id == ctx.project
    assert event["payload"]["untrusted"]
  end
end
