defmodule SymmetryControlWeb.WorkroomChannelCommandsTest do
  use SymmetryControlWeb.ChannelCase

  alias SymmetryControl.Workrooms.Approvals

  setup do
    world = World.new()
    {:ok, _reply, channel} = join_workroom(connect_socket!(ws_grant(world.session)), world.room_id)
    %{world: world, channel: channel}
  end

  defp room_seq(world), do: row!("workrooms", id: world.room_id).room_seq

  test "undeclared events, including HTTP-only commands, get unknown_event and change nothing", ctx do
    before = room_seq(ctx.world)

    for event <- ["take_driver", "redact", "no_such_event"] do
      assert_reply push(ctx.channel, event, %{"seq" => 1}), :error, %{error: "unknown_event"}
    end

    # The channel survived and still serves.
    assert_reply push(ctx.channel, "pull_commands", %{}), :ok, %{commands: []}
    assert room_seq(ctx.world) == before
  end

  test "pull_events and pull_commands accept minimal payloads", ctx do
    assert_reply push(ctx.channel, "pull_events", %{}), :ok, %{"room_seq" => _}
    assert_reply push(ctx.channel, "pull_commands", %{}), :ok, %{commands: []}
  end

  test "post_message replies, broadcasts one event, replays, and is for user sessions only", ctx do
    payload = %{"body" => "@codex go", "client_msg_id" => "msg-1"}

    assert_reply push(ctx.channel, "post_message", payload), :ok, %{seq: seq, replayed: false, dispositions: dispositions}
    assert Map.has_key?(dispositions, "codex")
    assert_push "room:event", %{"kind" => "message", "seq" => ^seq}

    assert_reply push(ctx.channel, "post_message", payload), :ok, %{seq: ^seq, replayed: true}
    _ = :sys.get_state(ctx.channel.channel_pid)
    refute_received %Phoenix.Socket.Message{event: "room:event", payload: %{"seq" => ^seq}}

    {:ok, _reply, daemon} = join_workroom(connect_socket!(ctx.world.instance.token), ctx.world.room_id)
    assert_reply push(daemon, "post_message", payload), :error, %{error: "unauthorized_credential_class"}
  end

  test "approve_tool replies with either decision, broadcasts once, and replays", ctx do
    run = World.run!(ctx.world)
    turn = World.start_turn!(ctx.world, run)

    for decision <- ["approved", "rejected"] do
      {:ok, approval} =
        Approvals.request(ctx.world.room_id, run.run_id, run.credential, %{
          claim_id: run.claim_id,
          turn_id: turn.turn_id,
          payload: %{"tool" => decision}
        })

      payload = %{
        "approval_request_id" => approval.approval_id,
        "decision" => decision,
        "client_command_id" => "command-" <> decision
      }

      assert_reply push(ctx.channel, "approve_tool", payload), :ok, first
      assert %{replayed: false, status: ^decision, command: %{kind: "approve_tool"}, event: %{"seq" => seq}} = first
      assert_push "room:event", %{"kind" => "approval_state", "seq" => ^seq}

      assert_reply push(ctx.channel, "approve_tool", payload), :ok, replay
      assert %{replayed: true, status: ^decision, event: nil, command: nil} = replay
    end
  end

  test "update_plan_item replies with the plan, broadcasts once, and replays", ctx do
    insert!("task_plan_items", %{task_id: ctx.world.task_id, item_key: "item-1", title: "Ship", ordinal: 0})
    payload = %{"item_key" => "item-1", "state" => "in_progress", "client_command_id" => "plan-1"}

    assert_reply push(ctx.channel, "update_plan_item", payload), :ok, first
    assert %{replayed: false, event_seq: seq, plan: [%{"item_key" => "item-1", "state" => "in_progress"}] = plan} = first
    assert_push "room:event", %{"kind" => "plan_updated", "seq" => ^seq}

    assert_reply push(ctx.channel, "update_plan_item", payload), :ok, replay
    assert %{replayed: true, event: nil, event_seq: ^seq, plan: ^plan} = replay
  end
end
