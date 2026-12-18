defmodule SymmetryControl.Workrooms.SteeringTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering

  setup do
    user = user()
    project = project()
    {instance_record, _token} = instance(user)
    room = workroom(project, %{max_agent_hops: 3})
    run = run(instance_record, user, room, %{target_agent_profile: "codex"})
    turn = start_turn(run)
    credential = user_credential(user)

    %{
      user: user,
      credential: credential,
      instance: instance_record,
      room: room,
      run: run,
      turn: turn
    }
  end

  test "turn-bound application receipt advances the contiguous watermark", ctx do
    {:ok, message} =
      Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "steer-applied"})

    assert message.dispositions == %{"codex" => "steer"}

    command = command_for(ctx.run.run_id)
    assert command.kind == "steer"

    assert {:error, :ownership_lost} =
             Steering.ack_applied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               turn_id: ctx.turn.turn_id,
               covered_room_seq: command.covered_room_seq,
               runtime_epoch: 99
             })

    assert {:ok, receipt} =
             Steering.ack_applied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               covered_room_seq: command.covered_room_seq
             })

    assert receipt.advanced
    assert receipt.seq == command.covered_room_seq

    run_state =
      Repo.one(
        from(r in "runs",
          where: r.id == type(^ctx.run.run_id, :binary_id),
          select: %{observed_room_seq: r.observed_room_seq, active_turn_id: r.active_turn_id}
        )
      )

    assert run_state.observed_room_seq == command.covered_room_seq
    assert run_state.active_turn_id == ctx.turn.turn_id

    assert Repo.one(
             from(c in "run_commands",
               where: c.id == type(^command.id, :binary_id),
               select: c.state
             )
           ) == "applied"

    assert {:ok, replay} =
             Steering.ack_applied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               covered_room_seq: command.covered_room_seq
             })

    assert replay.replayed
  end

  test "late application replay settles without reopening or waking a finished turn", ctx do
    {:ok, _message} =
      Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "late-ack"})

    command = command_for(ctx.run.run_id)

    # Turn finished via held_draft (room_seq advanced to message.seq while run observed 0).
    assert {:ok, _held} =
             Messages.hold_stale_reply(ctx.room, ctx.run.run_id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               body: "done before steer arrived"
             })

    assert {:ok, receipt} =
             Steering.ack_applied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               covered_room_seq: command.covered_room_seq
             })

    refute receipt.advanced
    assert receipt.outcome == "applied"

    run_state =
      Repo.one(
        from(r in "runs",
          where: r.id == type(^ctx.run.run_id, :binary_id),
          select: %{observed_room_seq: r.observed_room_seq, active_turn_id: r.active_turn_id, state: r.state}
        )
      )

    assert run_state.active_turn_id == nil
    assert run_state.observed_room_seq == 0

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.cause_event_seq == ^command.covered_room_seq and
                   e.disposition == "wake"
             )
           )
  end

  test "proven non-application converts steer to wake exactly once", ctx do
    {:ok, _message} =
      Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "unapplied"})

    command = command_for(ctx.run.run_id)

    assert {:ok, receipt} =
             Steering.resolve_unapplied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               status: "not_applied_proven"
             })

    assert receipt.disposition == "wake"
    assert receipt.command_state == "rejected"

    tracker =
      Repo.one(
        from(e in "execution_requests",
          where:
            e.workroom_id == type(^ctx.room, :binary_id) and e.cause_event_seq == ^command.covered_room_seq and
              e.target_agent_profile == "codex",
          select: %{id: e.id, disposition: e.disposition, state: e.state}
        )
      )

    assert tracker.disposition == "wake"
    assert tracker.state == "pending"

    assert {:ok, replay} =
             Steering.resolve_unapplied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               status: "not_applied_proven"
             })

    assert replay.replayed
  end

  test "missing ACK holds steer_unknown and never creates a duplicate wake", ctx do
    {:ok, _message} =
      Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "unknown"})

    command = command_for(ctx.run.run_id)

    assert {:ok, receipt} =
             Steering.resolve_unapplied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               status: "unknown"
             })

    assert receipt.disposition == "steer_unknown"
    assert receipt.outcome == "unknown"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and e.cause_event_seq == ^command.covered_room_seq and
                   e.disposition == "wake"
             )
           )

    assert {:error, :held_steer_unknown} =
             Steering.resolve_unapplied(ctx.run.run_id, command.id, run_credential(ctx.run), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               status: "not_applied_proven"
             })
  end

  defp command_for(run_id) do
    from(c in "run_commands",
      where: c.run_id == type(^run_id, :binary_id),
      order_by: [asc: c.command_seq],
      limit: 1,
      select: %{id: c.id, kind: c.kind, covered_room_seq: c.covered_room_seq}
    )
    |> Repo.one!()
    |> Map.update!(:id, &Ecto.UUID.load!/1)
  end
end
