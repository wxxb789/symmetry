defmodule SymmetryControl.Workrooms.SteerSettlementTest do
  @moduledoc """
  Goal 0034a: executable steer settlement, causal freshness, held drafts, and command
  idempotency.

  Every case drives the production `Workrooms.Command`, `Workrooms.Steering`,
  `Workrooms.Messages`, and `Workrooms.Admission` seams against a real PostgreSQL
  transaction boundary. Assertions name durable outcomes and unchanged persisted rows.
  """

  use SymmetryControl.DataCase, async: false
  use ExUnitProperties

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Worktrees.WriterLock

  @max_reconcile_attempts 2
  @targets ~w(codex claude_code pi)
  @local_worktree_id String.duplicate("a", 64)

  setup do
    user = user()
    project = project()
    {instance, _token} = instance(user)

    %{
      user: user,
      other_user: user(),
      project: project,
      instance: instance,
      credential: user_credential(user),
      room: workroom(project, %{max_agent_hops: 3})
    }
  end

  test "a post yields exactly one steer or runnable wake per target", ctx do
    ctx = bound_room(ctx)
    run = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task_id, target_agent_profile: "codex"})
    claim(ctx.instance, ctx.worktree_id, run)
    turn = start_turn(run)

    assert {:ok, receipt} =
             Messages.post_message(ctx.room, ctx.credential, %{
               body: "@codex @claude_code @pi continue",
               client_msg_id: "one-disposition"
             })

    assert receipt.dispositions == %{"claude_code" => "wake", "codex" => "steer", "pi" => "wake"}

    rows = requests(ctx.room, receipt.seq)
    assert length(rows) == 3
    assert Enum.all?(rows, &(&1.kind == "chat_turn" and &1.reconcile_attempt == 0))

    assert rows |> Enum.map(&{&1.target, &1.disposition}) |> Enum.sort() ==
             [{"claude_code", "wake"}, {"codex", "steer"}, {"pi", "wake"}]

    steer_rows = Enum.filter(rows, &(&1.disposition == "steer"))
    wake_rows = Enum.filter(rows, &(&1.disposition == "wake"))

    assert [_steer_row] = steer_rows
    assert Enum.all?(wake_rows, &(&1.state == "pending" and &1.access_mode == "writer"))

    assert [command] = commands(run.run_id)
    assert command.kind == "steer"
    assert command.state == "pending"
    assert command.covered_room_seq == receipt.seq
    assert command.target_turn_id == turn.turn_id

    assert [pending] = Command.pending(ctx.room, run_credential(run))
    assert pending.id == command.id
    assert pending.kind == "steer"
    assert pending.covered_room_seq == receipt.seq

    # Once the current writer stops, Admit can select a wake but not the steer tracker.
    release_writer!(ctx, run)
    assert {:ok, admitted} = admit(ctx)
    assert admitted["target_agent_profile"] in ["claude_code", "pi"]
    assert admitted["target_agent_profile"] != "codex"
    assert admitted["seed_room_seq"] == receipt.seq
  end

  test "applied settles once and advances only by the verified in-turn receipt", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "applied"})

    [command] = commands(run.run_id)
    assert run_row(run.run_id).observed_room_seq == 0

    assert {:ok, receipt} = ack(run, command.id, turn)
    assert receipt.advanced
    assert receipt.outcome == "applied"
    assert receipt.seq == message.seq
    assert run_row(run.run_id).observed_room_seq == message.seq
    assert run_row(run.run_id).active_turn_id == turn.turn_id

    assert command_row(command.id).state == "applied"
    assert tracker(ctx.room, message.seq, "codex").state == "applied"
    assert length(requests(ctx.room, message.seq)) == 1

    assert {:ok, replay} = ack(run, command.id, turn)
    assert replay.replayed
    assert run_row(run.run_id).observed_room_seq == message.seq
    assert length(requests(ctx.room, message.seq)) == 1
  end

  test "proven non-application converts the tracker to exactly one runnable wake", ctx do
    ctx = bound_room(ctx)
    run = run(ctx.instance, ctx.user, ctx.room, %{task_id: ctx.task_id, target_agent_profile: "codex"})
    claim(ctx.instance, ctx.worktree_id, run)
    _turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "unapplied"})

    [command] = commands(run.run_id)

    assert {:ok, receipt} = resolve(run, command.id, "not_applied_proven")
    assert receipt.outcome == "not_applied_proven"
    assert receipt.disposition == "wake"
    assert receipt.command_state == "rejected"

    assert [tracker] = requests(ctx.room, message.seq)
    assert tracker.disposition == "wake"
    assert tracker.state == "pending"
    assert tracker.access_mode == "writer"
    assert command_row(command.id).state == "rejected"
    assert run_row(run.run_id).observed_room_seq == 0

    assert {:ok, replay} = resolve(run, command.id, "not_applied_proven")
    assert replay.replayed
    assert length(requests(ctx.room, message.seq)) == 1

    release_writer!(ctx, run)
    assert {:ok, admitted} = admit(ctx)
    assert admitted["execution_request_id"] == tracker.id
    assert admitted["target_agent_profile"] == "codex"

    assert {:error, :no_runnable_request} = admit(ctx)
  end

  test "unknown holds the tracker and is never reissued as a wake", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "unknown"})

    [command] = commands(run.run_id)

    assert {:ok, receipt} = resolve(run, command.id, "unknown")
    assert receipt.outcome == "unknown"
    assert receipt.disposition == "steer_unknown"

    assert [tracker] = requests(ctx.room, message.seq)
    assert tracker.disposition == "steer_unknown"
    assert tracker.state == "pending"
    assert command_row(command.id).state == "unknown"

    # The tracker stays held until a real receipt lands.
    assert {:error, :no_runnable_request} = admit(ctx)

    assert {:error, :held_steer_unknown} = resolve(run, command.id, "not_applied_proven")

    assert tracker(ctx.room, message.seq, "codex").disposition == "steer_unknown"
    assert tracker(ctx.room, message.seq, "codex").state == "pending"
    assert length(requests(ctx.room, message.seq)) == 1

    # A later application receipt is the only settlement, and it never creates a wake.
    assert {:ok, applied} = ack(run, command.id, turn)
    assert applied.outcome == "applied"
    assert applied.advanced
    assert command_row(command.id).state == "applied"
    assert length(requests(ctx.room, message.seq)) == 1
    assert run_row(run.run_id).observed_room_seq == message.seq
  end

  test "late applied replay settles without reopening or waking the settled turn", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex apply", client_msg_id: "late"})

    assert {:ok, held} = hold(run, turn, "draft computed before the steer arrived")
    assert held.state == "reconciling"
    assert held.event["seq"] == message.seq + 1

    before = run_row(run.run_id)
    [command] = commands(run.run_id)

    assert {:ok, receipt} = ack(run, command.id, turn)
    refute receipt.advanced
    assert receipt.outcome == "applied"

    after_replay = run_row(run.run_id)
    assert after_replay.active_turn_id == nil
    assert after_replay.state == before.state
    assert after_replay.last_turn_id == turn.turn_id
    assert after_replay.observed_room_seq == before.observed_room_seq
    assert command_row(command.id).state == "applied"

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.cause_event_seq == ^command.covered_room_seq and e.disposition == "wake"
             )
           )

    # The held turn stays settled: the same turn can never be reopened for a second draft.
    assert {:ok, replayed} = hold(run, turn, "draft computed before the steer arrived")
    assert replayed.replayed
    assert replayed.seq == held.seq
  end

  test "the watermark advances only on the seed or a contiguous in-turn receipt", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)
    assert run_row(run.run_id).observed_room_seq == 0

    assert {:ok, first} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex first", client_msg_id: "advance-1"})

    assert {:ok, second} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex second", client_msg_id: "advance-2"})

    assert room_row(ctx.room).room_seq == 2
    assert run_row(run.run_id).observed_room_seq == 0

    [command1, command2] = commands(run.run_id)
    assert {command1.covered_room_seq, command2.covered_room_seq} == {first.seq, second.seq}

    assert {:error, :non_contiguous_covered_seq} = ack(run, command2.id, turn)
    assert run_row(run.run_id).observed_room_seq == 0
    assert command_row(command2.id).state == "pending"

    assert {:ok, applied1} = ack(run, command1.id, turn)
    assert applied1.seq == first.seq
    assert run_row(run.run_id).observed_room_seq == first.seq

    assert {:ok, applied2} = ack(run, command2.id, turn)
    assert applied2.seq == second.seq
    assert run_row(run.run_id).observed_room_seq == second.seq

    assert {:ok, reply} = publish(run, turn, "reply after two receipts")
    assert reply.event["seq"] == 3
    # A published reply at sequence S leaves the durable watermark at S - 1.
    assert run_row(run.run_id).observed_room_seq == reply.event["seq"] - 1

    next_turn = start_turn(run)
    assert run_row(run.run_id).observed_room_seq == reply.event["seq"] - 1
    assert run_row(run.run_id).active_turn_id == next_turn.turn_id

    assert {:ok, held} = hold(run, next_turn, "reply computed against the older cut")
    assert held.state == "reconciling"
    assert run_row(run.run_id).observed_room_seq == reply.event["seq"] - 1
  end

  test "the turn seed advances the watermark to the admitted cut and later turns hold it", ctx do
    ctx = bound_room(ctx)

    assert {:ok, posted} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@claude_code seeded", client_msg_id: "seed-cut"})

    [request] = requests(ctx.room, posted.seq)
    assert {:ok, admitted} = admit(ctx, request.id)

    admitted_run = admitted_run(admitted, ctx)

    assert run_row(admitted["run_id"]).observed_room_seq == 0
    assert admitted["seed_room_seq"] == posted.seq

    seeded = start_turn(admitted_run, %{seed_room_seq: admitted["seed_room_seq"]})
    assert run_row(admitted["run_id"]).observed_room_seq == admitted["seed_room_seq"]

    assert {:ok, reply} = publish(admitted_run, seeded, "reply from the seeded turn")
    assert reply.event["seq"] == posted.seq + 1
    assert run_row(admitted["run_id"]).observed_room_seq == reply.event["seq"] - 1

    # The consumed seed is now the floor: a later turn cannot move past S - 1 without a new receipt.
    next_turn = start_turn(admitted_run, %{turn_id: "seed-cut-later"})
    assert run_row(admitted["run_id"]).observed_room_seq == reply.event["seq"] - 1
    assert run_row(admitted["run_id"]).active_turn_id == next_turn.turn_id
    assert run_row(admitted["run_id"]).observed_room_seq == room_row(ctx.room).room_seq - 1
  end

  test "dispatch marks the command delivered without advancing the watermark", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex deliver", client_msg_id: "dispatch"})

    [command] = commands(run.run_id)
    before = run_row(run.run_id)
    assert before.observed_room_seq == 0

    assert {:ok, delivered_id} =
             Command.acknowledge(ctx.room, run_credential(run), %{
               run_id: run.run_id,
               command_id: command.id,
               command_seq: command.command_seq,
               claim_id: run.claim_id
             })

    assert delivered_id == command.id
    assert command_row(command.id).state == "dispatched"
    assert run_row(run.run_id) == before
    assert run_row(run.run_id).observed_room_seq == 0
    assert room_row(ctx.room).room_seq == message.seq

    assert {:ok, receipt} = ack(run, command.id, turn)
    assert receipt.advanced
    assert receipt.seq == message.seq
    assert run_row(run.run_id).observed_room_seq == message.seq
  end

  test "a stale reply becomes a sequenced draft with at most two readonly reconciliations", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})

    states =
      Enum.map(1..3, fn attempt ->
        turn = start_turn(run, %{turn_id: "draft-turn-#{attempt}"})

        assert {:ok, message} =
                 Messages.post_message(ctx.room, ctx.credential, %{
                   body: "new work #{attempt}",
                   client_msg_id: "draft-#{attempt}"
                 })

        assert {:ok, receipt} = hold(run, turn, "stale draft #{attempt}")
        assert receipt.event["kind"] == "held_draft"
        assert receipt.event["seq"] > message.seq
        assert receipt.event["source_turn_id"] == turn.turn_id
        assert receipt.event["payload"]["observed_room_seq"] == run_row(run.run_id).observed_room_seq

        receipt
      end)

    assert Enum.map(states, & &1.state) == ["reconciling", "reconciling", "held_for_human"]
    assert Enum.at(states, 2).reconcile_request_id == nil

    reconciles =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^ctx.room, :binary_id) and e.kind == "reconcile_draft",
          order_by: [asc: e.reconcile_attempt],
          select: %{id: e.id, access_mode: e.access_mode, attempt: e.reconcile_attempt}
        )
      )

    assert length(reconciles) == @max_reconcile_attempts
    assert Enum.map(reconciles, & &1.attempt) == [1, 2]
    assert Enum.all?(reconciles, &(&1.access_mode == "readonly"))

    drafts =
      Repo.all(
        from(h in "held_drafts",
          where: h.workroom_id == type(^ctx.room, :binary_id),
          order_by: [asc: h.event_seq],
          select: %{event_seq: h.event_seq, state: h.state, reconcile_attempt: h.reconcile_attempt}
        )
      )

    assert Enum.map(drafts, & &1.state) == ["reconciling", "reconciling", "held_for_human"]

    for draft <- drafts do
      assert is_integer(draft.event_seq)
    end
  end

  test "exact scoped client command replay changes nothing and a different digest conflicts", ctx do
    attrs = %{actor_user_id: ctx.user.id, client_command_id: "probe-1", digest: %{"probe" => "value"}}
    authorize = fn _ctx -> :ok end
    body = fn _ctx -> {%{"stored" => "value"}, []} end

    assert {:ok, first} = Command.run({:workroom, ctx.room}, ctx.credential, "probe_kind", attrs, authorize, body)
    assert first["stored"] == "value"
    refute first["replayed"]
    assert receipt_rows(ctx.room, "probe_kind") == 1

    assert {:ok, replay} = Command.run({:workroom, ctx.room}, ctx.credential, "probe_kind", attrs, authorize, body)
    assert replay["replayed"] == true
    assert replay["stored"] == "value"
    assert receipt_rows(ctx.room, "probe_kind") == 1

    conflicting = %{attrs | digest: %{"probe" => "different"}}

    assert {:error, :idempotency_conflict} =
             Command.run({:workroom, ctx.room}, ctx.credential, "probe_kind", conflicting, authorize, body)

    assert receipt_rows(ctx.room, "probe_kind") == 1

    # A different command kind is a different scope: it executes and stores its own receipt.
    assert {:ok, other_kind} = Command.run({:workroom, ctx.room}, ctx.credential, "other_probe", attrs, authorize, body)
    refute other_kind["replayed"]
    assert receipt_rows(ctx.room, "other_probe") == 1

    # A different actor is a different scope: the same client_command_id executes again.
    other_attrs = %{
      actor_user_id: ctx.other_user.id,
      client_command_id: "probe-1",
      digest: %{"probe" => "value"}
    }

    assert {:ok, other_actor} =
             Command.run(
               {:workroom, ctx.room},
               user_credential(ctx.other_user),
               "probe_kind",
               other_attrs,
               authorize,
               body
             )

    refute other_actor["replayed"]
    assert receipt_rows(ctx.room, "probe_kind") == 2

    # A post replays through the same pipeline without minting a second event or target.
    assert {:ok, posted} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex once", client_msg_id: "post-1"})

    room_before = room_row(ctx.room)
    requests_before = length(requests(ctx.room, posted.seq))
    events_before = event_seqs(ctx.room)

    assert {:ok, replayed} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex once", client_msg_id: "post-1"})

    assert replayed.replayed
    assert replayed.seq == posted.seq
    assert replayed.epoch_id == posted.epoch_id
    assert room_row(ctx.room) == room_before
    assert event_seqs(ctx.room) == events_before
    assert length(requests(ctx.room, posted.seq)) == requests_before

    assert {:error, :idempotency_conflict} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex twice", client_msg_id: "post-1"})

    assert room_row(ctx.room) == room_before
    assert event_seqs(ctx.room) == events_before
  end

  test "must-fail: a stale reply cannot publish", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, message} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex move on", client_msg_id: "stale-1"})

    before_room = room_row(ctx.room)

    assert {:error, {:stale_room_seq, room_seq}} =
             publish(run, turn, "reply computed against the pre-post room")

    assert room_seq == before_room.room_seq
    assert room_row(ctx.room) == before_room
    assert run_row(run.run_id).active_turn_id == turn.turn_id
    assert run_row(run.run_id).observed_room_seq == 0

    refute (before_room.room_seq + 1) in event_seqs(ctx.room)
    assert tracker(ctx.room, message.seq, "codex").disposition == "steer"
    assert length(requests(ctx.room, message.seq)) == 1
  end

  test "must-fail: a receipt that skips a sequence cannot advance the watermark", ctx do
    run = run(ctx.instance, ctx.user, ctx.room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    assert {:ok, _first} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex one", client_msg_id: "skip-1"})

    assert {:ok, second} =
             Messages.post_message(ctx.room, ctx.credential, %{body: "@codex two", client_msg_id: "skip-2"})

    [_command1, command2] = commands(run.run_id)
    before = run_row(run.run_id)

    assert {:error, :non_contiguous_covered_seq} = ack(run, command2.id, turn)

    assert run_row(run.run_id) == before
    assert run_row(run.run_id).observed_room_seq == 0
    assert command_row(command2.id).state == "pending"
    assert tracker(ctx.room, second.seq, "codex").state == "pending"
  end

  @tag timeout: 180_000
  test "generated post and steer sequences keep one disposition per target and an I3 watermark", ctx do
    check all(
            max_hops <- integer(0..3),
            targets <- list_of(member_of([0, 1, 2]), min_length: 0, max_length: 2, uniq: true),
            choices <- list_of(integer(0..999), min_length: 3, max_length: 10),
            max_runs: 30
          ) do
      world = property_world(ctx, max_hops)
      mentioned = Enum.map(targets, &Enum.at(@targets, &1))

      model =
        Enum.reduce(choices, initial_model(world, mentioned), fn choice, model ->
          operation = choose(available(model), choice)
          apply_operation(operation, model, world)
        end)

      assert_consistent(model, world)
    end
  end

  defp property_world(ctx, max_hops) do
    room = workroom(ctx.project, %{max_agent_hops: max_hops})
    run = run(ctx.instance, ctx.user, room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    %{
      user: ctx.user,
      room: room,
      run: run,
      turn: turn,
      credential: ctx.credential,
      instance: ctx.instance,
      max_hops: max_hops
    }
  end

  defp initial_model(world, mentioned) do
    %{
      room_seq: 0,
      observed: 0,
      turn: world.turn.turn_id,
      turn_active: true,
      mentioned: mentioned,
      command: nil,
      command_covered: nil,
      command_status: :none,
      counter: 0
    }
  end

  defp available(model) do
    [:post]
    |> maybe(model.turn_active and model.observed < model.room_seq, :hold)
    |> maybe(model.turn_active and model.observed == model.room_seq, :publish)
    |> maybe(model.turn_active and model.command != nil and model.command_status == :none, :resolve_not_applied)
    |> maybe(model.turn_active and model.command != nil and model.command_status == :none, :resolve_unknown)
    |> maybe(
      model.turn_active and model.command != nil and model.command_status == :none and
        model.command_covered == model.observed + 1,
      :ack
    )
    |> maybe(not model.turn_active, :start_turn)
  end

  defp maybe(operations, true, operation), do: operations ++ [operation]
  defp maybe(operations, _false, _operation), do: operations

  defp choose(operations, choice), do: Enum.at(operations, rem(choice, length(operations)))

  defp apply_operation(:post, model, world) do
    mentions = Enum.map_join(model.mentioned, " ", &"@#{&1}")
    body = if mentions == "", do: "plain human post #{model.counter}", else: "please continue #{mentions}"

    {:ok, receipt} =
      Messages.post_message(world.room, world.credential, %{
        body: body,
        client_msg_id: "prop-#{model.counter}-#{System.unique_integer([:positive])}"
      })

    assert_dispositions!(world.room, receipt.seq)
    assert receipt.room_seq == receipt.seq

    latest = if model.turn_active, do: latest_steer_command(world.run.run_id, model.turn)

    bump(%{
      model
      | room_seq: receipt.seq,
        command: latest || model.command,
        command_covered: if(latest, do: covered_seq(world.run.run_id, latest), else: model.command_covered),
        command_status: if(latest, do: :none, else: model.command_status)
    })
  end

  defp apply_operation(:publish, model, world) do
    {:ok, receipt} =
      publish(world.run, %{turn_id: model.turn}, "reply #{model.counter} without extra mentions")

    assert receipt.event["seq"] == model.room_seq + 1
    # I3: the durable watermark at publication is exactly S - 1.
    assert run_row(world.run.run_id).observed_room_seq == receipt.event["seq"] - 1

    bump(%{
      model
      | room_seq: receipt.seq,
        turn_active: false,
        command: nil,
        command_covered: nil,
        command_status: :none
    })
  end

  defp apply_operation(:hold, model, world) do
    {:ok, receipt} = hold(world.run, %{turn_id: model.turn}, "stale draft #{model.counter}")

    assert receipt.event["kind"] == "held_draft"
    assert receipt.seq == model.room_seq + 1
    assert run_row(world.run.run_id).observed_room_seq == model.observed

    if receipt.state == "reconciling" do
      assert is_binary(receipt.reconcile_request_id)

      assert Repo.one!(
               from(e in "execution_requests",
                 where: e.id == type(^receipt.reconcile_request_id, :binary_id),
                 select: e.access_mode
               )
             ) == "readonly"
    end

    bump(%{
      model
      | room_seq: receipt.seq,
        turn_active: false,
        command: nil,
        command_covered: nil,
        command_status: :none
    })
  end

  defp apply_operation(:ack, model, world) do
    assert {:ok, receipt} = ack(world.run, model.command, %{turn_id: model.turn})
    assert receipt.advanced
    assert receipt.seq == model.command_covered
    assert run_row(world.run.run_id).observed_room_seq == model.command_covered
    assert command_row(model.command).state == "applied"

    bump(%{model | observed: model.command_covered, command_status: :applied})
  end

  defp apply_operation(:resolve_not_applied, model, world) do
    assert {:ok, receipt} = resolve(world.run, model.command, "not_applied_proven")
    assert receipt.disposition == "wake"
    assert command_row(model.command).state == "rejected"
    assert tracker(world.room, model.command_covered, "codex").disposition == "wake"

    bump(%{model | command_status: :rejected})
  end

  defp apply_operation(:resolve_unknown, model, world) do
    assert {:ok, receipt} = resolve(world.run, model.command, "unknown")
    assert receipt.disposition == "steer_unknown"
    assert command_row(model.command).state == "unknown"
    assert tracker(world.room, model.command_covered, "codex").disposition == "steer_unknown"

    bump(%{model | command_status: :unknown})
  end

  defp apply_operation(:start_turn, model, world) do
    turn = start_turn(world.run, %{turn_id: "prop-turn-#{model.counter}"})
    observed = run_row(world.run.run_id).observed_room_seq

    bump(%{model | turn: turn.turn_id, turn_active: true, observed: observed, command: nil, command_status: :none})
  end

  defp assert_consistent(model, world) do
    assert run_row(world.run.run_id).observed_room_seq == model.observed
    assert model.observed <= room_row(world.room).room_seq
    assert room_row(world.room).room_seq >= model.room_seq
    assert room_row(world.room).agent_hops_remaining >= 0

    assert_dispositions!(world.room)
    assert_settled_commands(world.room, world.run.run_id)
  end

  defp assert_settled_commands(room_id, run_id) do
    rows =
      Repo.all(
        from(c in "run_commands",
          where: c.run_id == type(^run_id, :binary_id),
          select: %{state: c.state, covered_room_seq: c.covered_room_seq, payload: c.payload}
        )
      )

    assert Enum.all?(rows, &(&1.state in ["pending", "dispatched", "applied", "rejected", "unknown"]))

    settled = Enum.reject(rows, &(&1.state in ["pending", "dispatched"]))

    # Each settled steer keeps one tracker per cause, and a cause is never settled twice.
    pairs = Enum.map(settled, &{&1.covered_room_seq, &1.payload["target_agent_profile"]})
    assert length(pairs) == length(Enum.uniq(pairs))

    # A settled steer always owns exactly one settled tracker: applied settles it,
    # proven non-application converts it to a wake, and unknown holds it as steer_unknown.
    for row <- settled do
      tracker =
        Repo.one!(
          from(e in "execution_requests",
            where:
              e.workroom_id == type(^room_id, :binary_id) and
                e.cause_event_seq == ^row.covered_room_seq and e.reconcile_attempt == 0 and
                e.target_agent_profile == ^row.payload["target_agent_profile"],
            select: %{disposition: e.disposition, state: e.state}
          )
        )

      case row.state do
        "applied" ->
          assert tracker.state == "applied"
          assert tracker.disposition == "steer"

        "rejected" ->
          assert tracker.disposition == "wake"

        "unknown" ->
          assert tracker.disposition == "steer_unknown"
      end
    end

    true
  end

  defp assert_dispositions!(room, cause_seq) do
    assert is_integer(cause_seq)
    assert cause_seq >= 1

    rows =
      Repo.all(
        from(e in "execution_requests",
          where:
            e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^cause_seq and
              e.reconcile_attempt == 0,
          select: %{target: e.target_agent_profile, disposition: e.disposition}
        )
      )

    assert_one_disposition_per_target!(rows)
  end

  defp assert_dispositions!(room) do
    rows =
      Repo.all(
        from(e in "execution_requests",
          where: e.workroom_id == type(^room, :binary_id) and e.reconcile_attempt == 0,
          select: %{seq: e.cause_event_seq, target: e.target_agent_profile, disposition: e.disposition}
        )
      )

    rows
    |> Enum.group_by(&{&1.seq, &1.target})
    |> Enum.each(fn {_key, entries} -> assert_one_disposition_per_target!(entries) end)
  end

  defp assert_one_disposition_per_target!(rows) do
    rows
    |> Enum.group_by(& &1.target)
    |> Enum.each(fn {_target, entries} ->
      assert length(entries) == 1
      dispositions = entries |> Enum.map(& &1.disposition) |> Enum.uniq()
      assert length(dispositions) == 1
      assert hd(dispositions) in ["wake", "steer", "steer_unknown"]
    end)

    true
  end

  defp bump(model), do: %{model | counter: model.counter + 1}

  # ---------------------------------------------------------------------------
  # Production calls
  # ---------------------------------------------------------------------------

  defp bound_room(ctx) do
    worktree_id = worktree(ctx.instance, %{local_worktree_id: @local_worktree_id})
    task_id = task(ctx.project, ctx.user, %{host_instance_id: ctx.instance.id, worktree_id: worktree_id})
    room = workroom(ctx.project, %{task_id: task_id, max_agent_hops: 3})

    Map.merge(ctx, %{room: room, task_id: task_id, worktree_id: worktree_id})
  end

  defp admit(ctx, request_id \\ nil) do
    Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{
      claim_id: Ecto.UUID.generate(),
      local_worktree_id: @local_worktree_id,
      request_id: request_id
    })
  end

  defp release_writer!(ctx, run) do
    assert {:ok, %{released: true}} =
             WriterLock.release!(
               ctx.worktree_id,
               instance_credential(ctx.instance),
               release_attrs(run, @local_worktree_id)
             )
  end

  defp admitted_run(admitted, ctx) do
    %{
      run_id: admitted["run_id"],
      run_token: admitted["run_token"],
      claim_id: admitted["claim_id"],
      instance: ctx.instance,
      user: ctx.user,
      workroom_id: ctx.room
    }
  end

  defp publish(run, turn, body) do
    Messages.publish_reply(run.workroom_id, run.run_id, run_credential(run), %{
      claim_id: run.claim_id,
      turn_id: turn.turn_id,
      body: body
    })
  end

  defp hold(run, turn, body) do
    Messages.hold_stale_reply(run.workroom_id, run.run_id, run_credential(run), %{
      claim_id: run.claim_id,
      turn_id: turn.turn_id,
      body: body
    })
  end

  defp ack(run, command_id, turn) do
    Steering.ack_applied(run.run_id, command_id, run_credential(run), %{
      claim_id: run.claim_id,
      turn_id: turn.turn_id,
      covered_room_seq: covered_seq(run.run_id, command_id)
    })
  end

  defp resolve(run, command_id, status) do
    Steering.resolve_unapplied(run.run_id, command_id, run_credential(run), %{
      claim_id: run.claim_id,
      status: status
    })
  end

  # ---------------------------------------------------------------------------
  # Durable reads
  # ---------------------------------------------------------------------------

  defp room_row(room_id) do
    Repo.one!(
      from(w in "workrooms",
        where: w.id == type(^room_id, :binary_id),
        select: %{
          room_seq: w.room_seq,
          epoch_id: w.epoch_id,
          agent_hops_remaining: w.agent_hops_remaining
        }
      )
    )
  end

  defp run_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          observed_room_seq: r.observed_room_seq,
          active_turn_id: r.active_turn_id,
          last_turn_id: r.last_turn_id,
          epoch_id: r.epoch_id
        }
      )
    )
  end

  defp command_row(command_id) do
    Repo.one!(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id),
        select: %{state: c.state, covered_room_seq: c.covered_room_seq}
      )
    )
  end

  defp commands(run_id) do
    from(c in "run_commands",
      where: c.run_id == type(^run_id, :binary_id),
      order_by: [asc: c.command_seq],
      select: %{
        id: c.id,
        command_seq: c.command_seq,
        kind: c.kind,
        covered_room_seq: c.covered_room_seq,
        state: c.state,
        target_turn_id: c.target_turn_id
      }
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | id: Ecto.UUID.load!(&1.id)})
  end

  defp latest_steer_command(run_id, turn_id) do
    from(c in "run_commands",
      where:
        c.run_id == type(^run_id, :binary_id) and c.kind == "steer" and
          c.state in ["pending", "dispatched"] and c.target_turn_id == ^turn_id,
      order_by: [desc: c.command_seq],
      limit: 1,
      select: c.id
    )
    |> Repo.one()
    |> case do
      nil -> nil
      id -> Ecto.UUID.load!(id)
    end
  end

  defp covered_seq(run_id, command_id) do
    Repo.one!(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id) and c.run_id == type(^run_id, :binary_id),
        select: c.covered_room_seq
      )
    )
  end

  defp requests(room_id, cause_seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^cause_seq,
      order_by: [asc: e.inserted_at],
      select: %{
        id: e.id,
        target: e.target_agent_profile,
        disposition: e.disposition,
        state: e.state,
        access_mode: e.access_mode,
        kind: e.kind,
        reconcile_attempt: e.reconcile_attempt
      }
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | id: Ecto.UUID.load!(&1.id)})
  end

  defp tracker(room_id, cause_seq, target) do
    from(e in "execution_requests",
      where:
        e.workroom_id == type(^room_id, :binary_id) and e.cause_event_seq == ^cause_seq and
          e.target_agent_profile == ^target and e.reconcile_attempt == 0,
      select: %{id: e.id, disposition: e.disposition, state: e.state}
    )
    |> Repo.one!()
    |> Map.update!(:id, &Ecto.UUID.load!/1)
  end

  defp event_seqs(room_id) do
    Repo.all(
      from(e in "room_events",
        where: e.workroom_id == type(^room_id, :binary_id),
        order_by: [asc: e.seq],
        select: e.seq
      )
    )
  end

  defp receipt_rows(room_id, kind) do
    Repo.aggregate(
      from(m in "workroom_mutation_receipts",
        where: m.workroom_id == type(^room_id, :binary_id) and m.command_kind == ^kind
      ),
      :count
    )
  end
end
