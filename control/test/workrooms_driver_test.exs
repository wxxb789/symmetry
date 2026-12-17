defmodule SymmetryControl.Workrooms.DriverTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    project = project()
    {instance_record, _token} = instance(alice)
    task = task(project, alice, %{host_instance_id: instance_record.id, execution_mode: "gdd"})
    room = workroom(project, %{task_id: task, max_agent_hops: 3})

    %{alice: alice, bob: bob, project: project, instance: instance_record, task: task, room: room}
  end

  test "compare-and-set take driver rejects a stale revision and appends a receipt", ctx do
    room = ctx.room
    run = run(ctx.instance, ctx.alice, room)

    {:ok, message} = Messages.post_message(room, user_credential(ctx.alice), %{body: "hi", client_msg_id: "m1"})
    assert message.seq == 1

    assert {:ok, receipt} =
             Driver.take_driver(ctx.task, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1
             })

    assert receipt.driver_revision == 2
    assert receipt.event["kind"] == "driver_changed"
    assert receipt.event["payload"]["driver_user_id"] == ctx.bob.id

    assert {:error, :driver_revision_mismatch} =
             Driver.take_driver(ctx.task, user_credential(ctx.alice), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1
             })

    assert Repo.one(from(t in "tasks", where: t.id == type(^ctx.task, :binary_id), select: t.driver_revision)) == 2
    assert run.run_id
  end

  test "pause and take over increments mode generation atomically and aborts active writers", ctx do
    run = run(ctx.instance, ctx.alice, ctx.room)
    turn = start_turn(run)

    {:ok, approval} =
      Approvals.request(ctx.room, run.run_id, instance_credential(ctx.instance), %{
        claim_id: run.claim_id,
        generation: run.generation,
        runtime_epoch: 0,
        turn_id: turn.turn_id,
        payload: %{"tool" => "shell"}
      })

    Driver.take_driver(ctx.task, user_credential(ctx.bob), %{
      expected_driver_user_id: ctx.alice.id,
      expected_driver_revision: 1
    })

    assert {:ok, receipt} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 2,
               expected_mode_generation: 1
             })

    assert receipt.mode_generation == 2
    assert length(receipt.abort_commands) == 1

    task =
      Repo.one(
        from(t in "tasks",
          where: t.id == type(^ctx.task, :binary_id),
          select: %{
            execution_mode: t.execution_mode,
            mode_generation: t.mode_generation,
            driver_user_id: t.driver_user_id
          }
        )
      )

    assert task.execution_mode == "interactive"
    assert task.mode_generation == 2
    assert task.driver_user_id == Ecto.UUID.dump!(ctx.bob.id)

    assert [abort] =
             Repo.all(
               from(c in "run_commands",
                 where: c.run_id == type(^run.run_id, :binary_id),
                 select: c.kind
               )
             )

    assert abort == "abort"

    assert Repo.one(
             from(a in "approval_requests",
               where: a.id == type(^approval.approval_id, :binary_id),
               select: a.status
             )
           ) == "expired"

    assert {:error, :mode_generation_mismatch} =
             Driver.pause_take_over(ctx.task, user_credential(ctx.bob), %{
               expected_driver_revision: 3,
               expected_mode_generation: 1
             })
  end
end
