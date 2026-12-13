defmodule SymmetryControl.TasksTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.Tasks.Task
  alias SymmetryControl.Workrooms.Workroom

  setup do
    user = user(%{"email" => "tasks-#{System.unique_integer([:positive])}@example.com"})
    project = project()
    %{user: user, project: project}
  end

  test "portal origin assigns the next number, contract revision, and a fresh room", ctx do
    %{task: task, workroom: room} =
      Tasks.create!(:portal, %{
        project_id: ctx.project,
        title: "Portal task",
        contract: "review this",
        driver_user_id: ctx.user.id,
        author_user_id: ctx.user.id,
        default_agent_profile: "codex"
      })

    assert %Task{id: task_id, state: "open", execution_mode: "interactive"} = Repo.get!(Task, task.id)
    assert task_id == task.id
    assert task.number >= 1
    assert %Workroom{task_id: ^task_id, project_id: project_id} = Repo.get!(Workroom, room.id)
    assert project_id == ctx.project

    assert Repo.exists?(
             from(r in "task_contract_revisions",
               where: r.task_id == type(^task.id, :binary_id) and r.revision == 1 and r.body == "review this"
             )
           )
  end

  test "promotion attaches the existing room and emits the promotion notice", ctx do
    room_id = workroom(ctx.project)

    %{task: task, workroom: room, event: event} =
      Tasks.create!(:promotion, %{
        project_id: ctx.project,
        title: "Promoted",
        driver_user_id: ctx.user.id,
        workroom: {:attach, room_id},
        event: fn task, _room ->
          %{kind: "system_notice", payload: %{"notice" => "promoted_to_task", "task_id" => task.id}}
        end
      })

    assert room.id == room_id
    assert room.task_id == task.id
    assert event["kind"] == "system_notice"
    assert event["payload"]["task_id"] == task.id
  end

  test "a duplicate promotion rolls back its task insert when create!/2 owns the transaction", ctx do
    room_id = workroom(ctx.project)

    %{task: first_task} =
      Tasks.create!(:promotion, %{
        project_id: ctx.project,
        title: "First promotion",
        driver_user_id: ctx.user.id,
        workroom: {:attach, room_id}
      })

    assert_raise ArgumentError, ~r/promotion_conflict/, fn ->
      Tasks.create!(:promotion, %{
        project_id: ctx.project,
        title: "Second promotion",
        driver_user_id: ctx.user.id,
        workroom: {:attach, room_id}
      })
    end

    # The rejected promotion left no orphan task and never rebound the room to another task.
    assert Repo.aggregate(from(t in Task, where: t.title == "Second promotion"), :count) == 0

    assert Repo.one!(from(w in Workroom, where: w.id == type(^room_id, :binary_id))).task_id == first_task.id
  end

  test "trigger origin defaults to trigger execution and records its request event", ctx do
    %{task: task, workroom: room, event: event} =
      Tasks.create!(:trigger, %{
        project_id: ctx.project,
        title: "External PR review",
        state: "waiting_for_human_runner",
        event: %{
          kind: "system_notice",
          payload: %{"body" => "External PR review request", "untrusted" => true}
        }
      })

    assert task.execution_mode == "trigger"
    assert task.state == "waiting_for_human_runner"
    assert room.project_id == ctx.project
    assert event["payload"]["untrusted"] == true
  end
end
