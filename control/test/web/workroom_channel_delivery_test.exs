defmodule SymmetryControlWeb.WorkroomChannelDeliveryTest do
  use SymmetryControlWeb.ChannelCase

  alias Phoenix.Socket.Message
  alias SymmetryControl.Accounts
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Steering

  setup do
    %{world: World.new()}
  end

  # Flushes everything already in the channel's mailbox.
  defp settle(channel), do: :sys.get_state(channel.channel_pid)

  defp join!(token, world, params \\ %{}) do
    {:ok, _reply, channel} = join_workroom(connect_socket!(token, params), world.room_id)
    channel
  end

  test "run:command reaches only the owning run and instance, and is redelivered until applied", %{world: world} do
    other = World.run!(world, access: :readonly, agent: "claude_code")
    run = World.run!(world)
    turn = World.start_turn!(world, run)

    # A user session and a different run both see the message, never the command.
    user = join!(ws_grant(world.session), world)
    bystander = join!(other.token, world, %{"run_id" => other.run_id})
    %{commands: [command]} = World.post!(world, "@codex steer this")
    settle(user)
    settle(bystander)
    refute_received %Message{event: "run:command"}

    command_id = command.id

    for {token, params} <- [{run.token, %{"run_id" => run.run_id}}, {world.instance.token, %{}}] do
      channel = join!(token, world, params)
      assert_push "run:command", %{"id" => ^command_id, "kind" => "steer"}
      assert_reply push(channel, "pull_commands", %{}), :ok, %{commands: [%{"id" => ^command_id}]}
    end

    {:ok, _} =
      Steering.ack_applied(run.run_id, command_id, run.credential, %{
        turn_id: turn.turn_id,
        claim_id: run.claim_id,
        covered_room_seq: row!("run_commands", id: command_id).covered_room_seq
      })

    channel = join!(run.token, world, %{"run_id" => run.run_id})
    assert_reply push(channel, "pull_commands", %{}), :ok, %{commands: []}
    settle(channel)
    refute_received %Message{event: "run:command"}
  end

  test "a live command is pushed to the owning instance already joined", %{world: world} do
    run = World.run!(world)
    World.start_turn!(world, run)
    join!(world.instance.token, world)

    %{commands: [%{id: command_id}]} = World.post!(world, "@codex steer live")

    assert_push "run:command", %{"id" => ^command_id}
  end

  test "revoking the session closes its joined channel", %{world: world} do
    channel = join!(ws_grant(world.session), world)
    monitor = Process.monitor(channel.channel_pid)

    :ok = Accounts.revoke_session(world.session.id, world.user.id)

    assert_receive {:DOWN, ^monitor, :process, _pid, _reason}
  end

  test "a frame published while the join snapshot is being read is delivered exactly once", %{world: world} do
    test = self()
    handler = make_ref()
    gate = :atomics.new(1, [])
    frame = %{"run_id" => Ecto.UUID.generate(), "turn_id" => "turn-in-flight"}

    # Fires in the joining channel process on its first snapshot query.
    :telemetry.attach(
      handler,
      [:symmetry_control, :repo, :query],
      fn _, _, _, _ ->
        if test in Process.get(:"$callers", []) and :atomics.add_get(gate, 1, 1) == 1 do
          Notify.turn_started(world.room_id, frame)
        end
      end,
      nil
    )

    on_exit(fn -> :telemetry.detach(handler) end)

    channel = join!(ws_grant(world.session), world)

    assert_push "run:turn_started", ^frame
    settle(channel)
    refute_received %Message{event: "run:turn_started"}
  end

  test "each room event is relayed once, including a lower sequence arriving late", %{world: world} do
    channel = join!(ws_grant(world.session), world)
    floor = row!("workrooms", id: world.room_id).room_seq
    event = &%{"workroom_id" => world.room_id, "kind" => "system_notice", "seq" => floor + &1}

    Enum.each([2, 1, 2, 1], &Notify.event(event.(&1)))
    settle(channel)

    for offset <- [2, 1] do
      expected = floor + offset
      assert_received %Message{event: "room:event", payload: %{"seq" => ^expected}}
    end

    refute_received %Message{event: "room:event"}
  end
end
