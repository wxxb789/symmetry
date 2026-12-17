defmodule SymmetryControlWeb.WorkroomChannelTest do
  use SymmetryControl.DataCase, async: false

  import Phoenix.ChannelTest
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Redaction
  alias SymmetryControl.Worktrees.WriterLock

  @endpoint SymmetryControlWeb.Endpoint

  setup do
    alice = user()
    bob = user()
    project = project()
    {instance_record, instance_token} = instance(alice)

    task =
      task(project, alice, %{
        host_instance_id: instance_record.id
      })

    room = workroom(project, %{task_id: task, max_agent_hops: 3})
    run = run(instance_record, alice, room, %{target_agent_profile: "codex", task_id: task})
    turn = start_turn(run)

    %{
      alice: alice,
      bob: bob,
      project: project,
      instance: instance_record,
      instance_token: instance_token,
      task: task,
      room: room,
      run: run,
      turn: turn
    }
  end

  test "cold join returns a snapshot with authoritative active turns", ctx do
    grant = ws_grant(ctx.alice)
    socket = connect_socket(grant)

    response = join_room(socket, ctx.room, %{"after_seq" => 0, "redaction_version" => 0})

    assert response["mode"] == "snapshot"
    assert :ok = SymmetryControl.Contracts.validate(:workroom_join, response, SymmetryControl.Settings.contracts_dir())
    assert response["cut_seq"] == 0
    assert response["active_turns"] == [%{"run_id" => ctx.run.run_id, "turn_id" => ctx.turn.turn_id}]
    assert response["snapshot"]["driver"]["user_id"] == ctx.alice.id
    assert is_list(response["snapshot"]["active_runs"])
    assert Enum.any?(response["snapshot"]["active_runs"], &(&1["run_id"] == ctx.run.run_id))
    assert is_list(response["snapshot"]["pending_approvals"])
  end

  test "join rejects a protocol_version this release does not implement", ctx do
    socket = connect_socket(ws_grant(ctx.alice))

    assert {:error, rejection} =
             Phoenix.ChannelTest.join(socket, "workroom:" <> ctx.room, %{"protocol_version" => "1.0.0"})

    assert rejection == %{
             error: "protocol_version_mismatch",
             retry: "never",
             context: %{expected: "2.0.0", received: "1.0.0"}
           }
  end

  test "join accepts the compiled protocol_version", ctx do
    socket = connect_socket(ws_grant(ctx.alice))

    assert {:ok, response, _channel} =
             Phoenix.ChannelTest.join(socket, "workroom:" <> ctx.room, %{"protocol_version" => "2.0.0"})

    assert response["mode"] == "snapshot"
  end

  test "P1-05, P2-02, P2-06: live room:state_updated broadcasts worktree_claim/active_runs and approval_state carries tool preview",
       ctx do
    wt_id = worktree(ctx.instance)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [worktree_id: Ecto.UUID.dump!(wt_id)]
    )

    _human_channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)
    {:ok, inst_cred} = Accounts.authenticate_instance(ctx.instance_token)

    # Acquiring physical worktree claim broadcasts live `room:state_updated` with owner_run_id!
    assert {:ok, _claim_receipt} =
             WriterLock.acquire!(wt_id, inst_cred, %{
               run_id: ctx.run.run_id,
               claim_id: ctx.run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: ctx.run.harness_session_id,
               launch_id: "launch-" <> ctx.run.run_id,
               receipt_id: "rcpt-" <> ctx.run.run_id
             })

    assert_push "room:state_updated", state_payload
    assert state_payload["workroom_id"] == ctx.room
    assert state_payload["worktree_claim"]["owner_run_id"] == ctx.run.run_id
    assert Enum.any?(state_payload["active_runs"], &(&1["run_id"] == ctx.run.run_id))

    # Live approval_state event carries bounded tool_name/command preview before human decides!
    # P2-06: Exercise daemon's REAL `{"tool": "bash", "summary": "..."}` envelope (without `tool_name`).
    {:ok, run_cred} = Accounts.authenticate_run(ctx.run.run_id, ctx.run.run_token)

    assert {:ok, _appr} =
             Approvals.request(ctx.room, ctx.run.run_id, run_cred, %{
               turn_id: ctx.turn.turn_id,
               claim_id: ctx.run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               payload: %{"tool" => "bash", "command" => "git status --short", "summary" => "Check dirty git paths"}
             })

    assert_push "room:event", %{
      "kind" => "approval_state",
      "payload" => %{
        "status" => "pending",
        "tool" => "bash",
        "tool_name" => "bash",
        "command" => "git status --short",
        "summary" => "Check dirty git paths"
      }
    }
  end

  test "warm replay returns contiguous deltas and always includes active turns", ctx do
    {:ok, first} = Messages.post_message(ctx.room, user_credential(ctx.alice), %{body: "one", client_msg_id: "w1"})
    {:ok, second} = Messages.post_message(ctx.room, user_credential(ctx.alice), %{body: "two", client_msg_id: "w2"})

    grant = ws_grant(ctx.alice)
    socket = connect_socket(grant)

    delta = join_room(socket, ctx.room, %{"after_seq" => first.seq, "redaction_version" => 0})

    assert delta["mode"] == "delta"
    assert :ok = SymmetryControl.Contracts.validate(:workroom_join, delta, SymmetryControl.Settings.contracts_dir())
    assert Enum.map(delta["events"], & &1["seq"]) == [second.seq]
    assert delta["active_turns"] == [%{"run_id" => ctx.run.run_id, "turn_id" => ctx.turn.turn_id}]

    socket2 = connect_socket(ws_grant(ctx.alice))

    caught_up = join_room(socket2, ctx.room, %{"after_seq" => second.seq, "redaction_version" => 0})

    assert caught_up["mode"] == "delta"
    assert caught_up["events"] == []
    assert caught_up["active_turns"] == [%{"run_id" => ctx.run.run_id, "turn_id" => ctx.turn.turn_id}]
    # P1-05 & P2-02: Even an empty warm delta includes the authoritative ordered room projection!
    assert is_map(caught_up["projection"])
    assert is_integer(caught_up["projection"]["projection_version"])
    assert caught_up["projection"]["projection_version"] > 0
    assert is_list(caught_up["projection"]["active_runs"])
  end

  test "P1-05 & P2-02: empty warm delta reconnect carries updated worktree_claim after claim change while disconnected",
       ctx do
    wt_id = worktree(ctx.instance)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [worktree_id: Ecto.UUID.dump!(wt_id)]
    )

    {:ok, first} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{body: "seed", client_msg_id: "w-claim-1"})

    {:ok, inst_cred} = Accounts.authenticate_instance(ctx.instance_token)

    assert {:ok, _claim} =
             WriterLock.acquire!(wt_id, inst_cred, %{
               run_id: ctx.run.run_id,
               claim_id: ctx.run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               owner_session_id: ctx.run.harness_session_id,
               launch_id: "launch-" <> ctx.run.run_id,
               receipt_id: "rcpt-" <> ctx.run.run_id
             })

    # Reconnect at the exact same room_seq (empty delta) -> projection MUST reflect the new worktree_claim!
    delta =
      join_room(connect_socket(ws_grant(ctx.alice)), ctx.room, %{"after_seq" => first.seq, "redaction_version" => 0})

    assert delta["mode"] == "delta"
    assert delta["events"] == []
    assert :ok = SymmetryControl.Contracts.validate(:workroom_join, delta, SymmetryControl.Settings.contracts_dir())
    assert delta["projection"]["worktree_claim"]["owner_run_id"] == ctx.run.run_id
  end

  test "P2-03: clean silent NO_REPLY completion broadcasts run:turn_ended and room:state_updated with empty active_turns",
       ctx do
    _channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)
    {:ok, run_cred} = Accounts.authenticate_run(ctx.run.run_id, ctx.run.run_token)
    head = String.duplicate("a", 40)
    digest = String.duplicate("b", 64)

    assert {:ok, receipt} =
             Messages.publish_reply(ctx.room, ctx.run.run_id, run_cred, %{
               turn_id: ctx.turn.turn_id,
               body: "NO_REPLY",
               claim_id: ctx.run.claim_id,
               generation: 1,
               runtime_epoch: 0,
               silence_intent: true,
               before_head: head,
               after_head: head,
               before_status_sha256: digest,
               after_status_sha256: digest,
               before_content_sha256: digest,
               after_content_sha256: digest,
               mutating_tools: [],
               mutation_evidence_status: "observed"
             })

    assert receipt.silent == true
    assert receipt.event == nil

    assert_push "run:turn_ended", %{
      "run_id" => run_id,
      "turn_id" => turn_id,
      "outcome" => "no_reply"
    }

    assert run_id == ctx.run.run_id
    assert turn_id == ctx.turn.turn_id

    assert_push "room:state_updated", state_payload
    assert state_payload["workroom_id"] == ctx.room
    assert state_payload["active_turns"] == []
    assert is_integer(state_payload["projection_version"])
  end

  test "quarantined rows replay as contiguous tombstones with a redaction epoch", ctx do
    {:ok, first} = Messages.post_message(ctx.room, user_credential(ctx.alice), %{body: "public", client_msg_id: "r1"})
    {:ok, second} = Messages.post_message(ctx.room, user_credential(ctx.alice), %{body: "secret", client_msg_id: "r2"})

    {:ok, redacted} = Redaction.redact(ctx.room, user_credential(ctx.alice), second.seq, "contains a token")

    assert redacted.redaction_version == 1

    socket = connect_socket(ws_grant(ctx.alice))

    delta =
      join_room(socket, ctx.room, %{
        "after_seq" => first.seq,
        "redaction_version" => 1
      })

    assert delta["mode"] == "delta"
    assert Enum.map(delta["events"], & &1["seq"]) == [second.seq, second.seq + 1]

    tombstone = Enum.find(delta["events"], &(&1["kind"] == "quarantined_tombstone"))
    assert tombstone["seq"] == second.seq
    assert tombstone["redacted_event_id"] == second.event_id
    refute Map.has_key?(tombstone, "payload")

    applied = Enum.find(delta["events"], &(&1["kind"] == "redaction_applied"))
    assert applied["payload"]["target_event_id"] == second.event_id
    assert applied["payload"]["redaction_version"] == 1

    socket2 = connect_socket(ws_grant(ctx.alice))

    snapshot = join_room(socket2, ctx.room, %{"after_seq" => first.seq, "redaction_version" => 0})

    assert snapshot["mode"] == "snapshot"
    assert Enum.any?(snapshot["snapshot"]["recent_events"], &(&1["kind"] == "quarantined_tombstone"))
  end

  test "post_message is idempotent over the channel and broadcasts one sequenced event", ctx do
    channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    ref =
      push(channel, "post_message", %{
        "body" => "@claude_code please review",
        "client_msg_id" => "channel-1"
      })

    assert_reply ref, :ok, ack
    assert ack.replayed == false
    assert ack.dispositions == %{"claude_code" => "wake"}
    assert_push "room:event", %{"seq" => seq, "author_kind" => "user"}
    assert seq == ack.seq

    retry_ref =
      push(channel, "post_message", %{
        "body" => "@claude_code please review",
        "client_msg_id" => "channel-1"
      })

    assert_reply retry_ref, :ok, retried
    assert retried.replayed == true
    assert retried.seq == ack.seq
  end

  test "stale take_driver is rejected with 409 semantics and a fresh revision wins", ctx do
    channel = join_channel(connect_socket(ws_grant(ctx.bob)), ctx.room)

    ref =
      push(channel, "take_driver", %{
        "task_id" => ctx.task,
        "expected_driver_user_id" => ctx.alice.id,
        "expected_driver_revision" => 99,
        "client_command_id" => "take-driver-stale"
      })

    assert_reply ref, :error, %{error: "driver_revision_mismatch"}

    ref =
      push(channel, "take_driver", %{
        "task_id" => ctx.task,
        "expected_driver_user_id" => ctx.alice.id,
        "expected_driver_revision" => 1,
        "client_command_id" => "take-driver-fresh"
      })

    assert_reply ref, :ok, receipt
    assert receipt.driver_revision == 2

    assert_push "room:event", %{"kind" => "driver_changed"}
  end

  test "token chunks are admitted only for the live turn with monotonic chunk_seq", ctx do
    socket = connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id})
    channel = join_channel(socket, ctx.room)

    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "hello "
      })

    assert_reply ref, :ok
    assert_push "run:token_delta", %{chunk_seq: 1, text: "hello "}

    gap =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 3,
        "text" => "skip"
      })

    assert_reply gap, :error, %{error: "chunk_seq_gap", context: %{expected_chunk_seq: 2}}

    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "world"
      })

    assert_reply ref, :ok
    assert_push "run:token_delta", %{chunk_seq: 2}
  end

  test "steer commands are pushed only to the owning instance and acknowledge idempotently", ctx do
    instance_channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    human_channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    ref =
      push(human_channel, "post_message", %{
        "body" => "@codex steer this turn",
        "client_msg_id" => "command-1"
      })

    assert_reply ref, :ok, %{dispositions: %{"codex" => "steer"}}
    assert_push "run:command", command
    assert command["run_id"] == ctx.run.run_id
    assert command["kind"] == "steer"
    assert command["payload"]["body"] == "@codex steer this turn"

    ack_ref =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => command["id"],
        "command_seq" => command["command_seq"]
      })

    assert_reply ack_ref, :ok

    retry =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => command["id"],
        "command_seq" => command["command_seq"]
      })

    assert_reply retry, :ok

    assert Repo.one(
             from(c in "run_commands",
               where: c.id == type(^command["id"], :binary_id),
               select: c.state
             )
           ) == "dispatched"
  end

  test "rejoining instance receives unapplied commands without a live broadcast", ctx do
    {:ok, receipt} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{
        body: "@codex apply before reconnect",
        client_msg_id: "reconnect-command"
      })

    assert receipt.dispositions == %{"codex" => "steer"}

    channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    assert_push "run:command", command
    assert command["kind"] == "steer"
    assert command["id"] == receipt.commands |> hd() |> Map.fetch!(:id)
    assert channel.channel_pid
  end

  test "run:command_ack settles the daemon's rejected and unknown steer outcomes", ctx do
    assert {:ok, rejected_receipt} =
             Messages.post_message(ctx.room, user_credential(ctx.alice), %{
               body: "@codex steer then fail",
               client_msg_id: "ack-rejected-1"
             })

    assert {:ok, unknown_receipt} =
             Messages.post_message(ctx.room, user_credential(ctx.alice), %{
               body: "@codex steer then vanish",
               client_msg_id: "ack-unknown-1"
             })

    assert rejected_receipt.dispositions == %{"codex" => "steer"}
    assert unknown_receipt.dispositions == %{"codex" => "steer"}
    assert [rejected] = rejected_receipt.commands
    assert [unknown] = unknown_receipt.commands
    assert command_state(rejected.id) == "pending"
    assert command_state(unknown.id) == "pending"
    rejected_tracker = steer_tracker_id(rejected)
    unknown_tracker = steer_tracker_id(unknown)
    assert is_binary(rejected_tracker)
    assert is_binary(unknown_tracker)

    instance_channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    rejected_ref =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => rejected.id,
        "command_seq" => rejected.command_seq,
        "outcome" => "rejected"
      })

    assert_reply rejected_ref, :ok
    assert command_state(rejected.id) == "rejected"
    assert tracker_disposition(rejected_tracker) == "wake"

    unknown_ref =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => unknown.id,
        "command_seq" => unknown.command_seq,
        "outcome" => "unknown"
      })

    assert_reply unknown_ref, :ok
    assert command_state(unknown.id) == "unknown"
    assert tracker_disposition(unknown_tracker) == "steer_unknown"
  end

  test "credential revocation closes the joined workroom channel", ctx do
    {session, raw_token} = session_token(ctx.alice)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    socket = connect_socket(grant.token)
    channel = join_channel(socket, ctx.room)
    monitor = Process.monitor(channel.channel_pid)

    assert :ok = Accounts.revoke_session(session.id, ctx.alice.id)

    assert_receive {:DOWN, ^monitor, :process, _pid, _reason}, 1_000
  end

  test "P0-2: redact_event from an instance credential is rejected without crashing the channel", ctx do
    socket = connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id})
    channel = join_channel(socket, ctx.room)
    monitor = Process.monitor(channel.channel_pid)

    ref = push(channel, "redact_event", %{"seq" => 1, "reason" => "not allowed"})

    assert_reply ref, :error, %{error: "unauthorized_credential_class"}
    refute_receive {:DOWN, ^monitor, :process, _pid, _reason}, 100
  end

  test "S-2: channel frame dispatch does not repeat transport credential queries", ctx do
    channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    ref = push(channel, "s2-noop", %{})
    assert_reply ref, :error, %{error: "unknown_event"}

    parent = self()
    handler = "workroom-frames-#{System.unique_integer([:positive])}"

    :ok =
      :telemetry.attach(
        handler,
        [:symmetry_control, :repo, :query],
        fn _event, _measurements, _metadata, _config -> send(parent, :repo_query) end,
        nil
      )

    on_exit(fn -> :telemetry.detach(handler) end)

    ref = push(channel, "s2-noop-2", %{})
    assert_reply ref, :error, %{error: "unknown_event"}
    refute_receive :repo_query, 100
  end

  test "approve_tool replies satisfy the closed WorkroomApprovalReply shape", ctx do
    assert {:ok, approval} =
             Approvals.request(ctx.room, ctx.run.run_id, instance_credential(ctx.instance), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               payload: %{"tool" => "bash"}
             })

    channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    payload = %{
      "approval_request_id" => approval.approval_id,
      "decision" => "approved",
      "client_command_id" => "approve-tool-channel-1"
    }

    ref = push(channel, "approve_tool", payload)
    assert_reply ref, :ok, receipt
    assert receipt.replayed == false
    assert receipt.approval_id == approval.approval_id
    assert receipt.status == "approved"
    assert receipt.command.kind == "approve_tool"
    assert receipt.event["kind"] == "approval_state"
    assert_push "room:event", %{"kind" => "approval_state"}

    replay_ref = push(channel, "approve_tool", payload)
    assert_reply replay_ref, :ok, replayed
    assert replayed.replayed == true
    assert replayed.approval_id == approval.approval_id
    assert replayed.status == "approved"
    assert replayed.event == nil
    assert replayed.command == nil
  end

  test "approve_tool accepts the UI's rejected decision", ctx do
    assert {:ok, approval} =
             Approvals.request(ctx.room, ctx.run.run_id, instance_credential(ctx.instance), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               payload: %{"tool" => "bash"}
             })

    channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    ref =
      push(channel, "approve_tool", %{
        "approval_request_id" => approval.approval_id,
        "decision" => "rejected",
        "client_command_id" => "reject-tool-channel-1"
      })

    assert_reply ref, :ok, receipt
    assert receipt.replayed == false
    assert receipt.approval_id == approval.approval_id
    assert receipt.status == "rejected"
    assert receipt.command.kind == "approve_tool"
    assert receipt.event["kind"] == "approval_state"
    assert_push "room:event", %{"kind" => "approval_state"}
  end

  test "update_plan_item replies satisfy the closed WorkroomPlanReply shape", ctx do
    Repo.insert_all("task_plan_items", [
      %{
        task_id: Ecto.UUID.dump!(ctx.task),
        item_key: "item-1",
        title: "Ship the channel contract",
        state: "pending",
        ordinal: 0
      }
    ])

    channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    payload = %{
      "item_key" => "item-1",
      "state" => "in_progress",
      "client_command_id" => "plan-item-channel-1"
    }

    ref = push(channel, "update_plan_item", payload)
    assert_reply ref, :ok, receipt
    assert receipt.replayed == false
    assert receipt.event["kind"] == "plan_updated"
    assert is_integer(receipt.event_seq)
    assert [%{"item_key" => "item-1", "state" => "in_progress"} = item] = receipt.plan
    assert item["title"] == "Ship the channel contract"
    assert item["ordinal"] == 0
    assert_push "room:event", %{"kind" => "plan_updated"}

    replay_ref = push(channel, "update_plan_item", payload)
    assert_reply replay_ref, :ok, replayed
    assert replayed.replayed == true
    assert replayed.event == nil
    assert replayed.event_seq == receipt.event_seq
    assert replayed.plan == receipt.plan
  end

  test "run:chunk rejects a revoked lease token under FOR KEY SHARE verification", ctx do
    run_socket = connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id})
    channel = join_channel(run_socket, ctx.room)

    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "before-revoke"
      })

    assert_reply ref, :ok

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [lease_token_sha256: Token.hash("sym_run_rotated")]
    )

    revoked_ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "after-revoke"
      })

    assert_reply revoked_ref, :error, %{error: "unauthorized"}
  end

  test "run:command_ack fails closed once the owning lease has expired", ctx do
    {:ok, receipt} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{
        body: "@codex ack me before expiry",
        client_msg_id: "ack-expired-lease-1"
      })

    assert [command] = receipt.commands
    channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    ref =
      push(channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => command.id,
        "command_seq" => command.command_seq
      })

    assert_reply ref, :error, %{error: "lease_expired"}
    assert command_state(command.id) == "pending"
  end

  test "run:command_ack rejects a run token whose lease token was revoked", ctx do
    {:ok, receipt} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{
        body: "@codex ack me before revoke",
        client_msg_id: "ack-revoked-lease-1"
      })

    assert [command] = receipt.commands
    channel = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [lease_token_sha256: Token.hash("sym_run_rotated")]
    )

    ref =
      push(channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => command.id,
        "command_seq" => command.command_seq
      })

    assert_reply ref, :error, %{error: "unauthorized"}
    assert command_state(command.id) == "pending"
  end

  test "P2-03 join gap: a frame published while the join snapshot is in flight is delivered", ctx do
    parent = self()
    handler = "workroom-join-gap-#{System.unique_integer([:positive])}"
    gate = :ets.new(:workroom_join_gap, [:public, :set])

    frame = %{"run_id" => ctx.run.run_id, "turn_id" => ctx.turn.turn_id, "projection_version" => 1}

    :ok =
      :telemetry.attach(
        handler,
        [:symmetry_control, :repo, :query],
        fn _event, _measurements, _metadata, _config ->
          # This runs inside the channel process on the join's own projection query, i.e. after
          # the room subscription exists but before the join snapshot is returned to `join/3`.
          if parent in List.wrap(Process.get(:"$callers")) and :ets.insert_new(gate, {:fired, true}) do
            send(parent, :join_in_flight)
            Notify.turn_started(ctx.room, frame)
          end
        end,
        nil
      )

    on_exit(fn -> :telemetry.detach(handler) end)

    {:ok, reply, _channel} =
      Phoenix.ChannelTest.join(connect_socket(ws_grant(ctx.alice)), "workroom:" <> ctx.room, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    assert reply["mode"] == "snapshot"
    assert_received :join_in_flight
    assert_push "run:turn_started", ^frame
  end

  test "P2-03 no duplicate frames: one room broadcast is relayed exactly once", ctx do
    _channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    frame = %{"run_id" => ctx.run.run_id, "turn_id" => ctx.turn.turn_id, "projection_version" => 7}
    :ok = Notify.turn_started(ctx.room, frame)

    assert_push "run:turn_started", ^frame
    refute_push "run:turn_started", ^frame, 300
  end

  test "F5: out-of-order room:event broadcast delivers seq 11 then seq 10 without dropping seq 10", ctx do
    _channel = join_channel(connect_socket(ws_grant(ctx.alice)), ctx.room)

    ev11 = %{
      "schema_version" => "symmetry.v2.room_event",
      "workroom_id" => ctx.room,
      "seq" => 11,
      "id" => Ecto.UUID.generate(),
      "kind" => "message",
      "author_kind" => "user",
      "payload" => %{"body" => "eleventh"},
      "occurred_at" => "2026-12-18T00:00:01Z"
    }

    ev10 = %{
      "schema_version" => "symmetry.v2.room_event",
      "workroom_id" => ctx.room,
      "seq" => 10,
      "id" => Ecto.UUID.generate(),
      "kind" => "message",
      "author_kind" => "user",
      "payload" => %{"body" => "tenth"},
      "occurred_at" => "2026-12-18T00:00:00Z"
    }

    :ok = Notify.event(ev11)
    :ok = Notify.event(ev10)
    # Exact duplicate of seq 10 is still suppressed
    :ok = Notify.event(ev10)

    assert_push "room:event", ^ev11
    assert_push "room:event", ^ev10
    refute_push "room:event", ^ev10, 200
  end

  test "F1: stale-epoch and stale-generation daemon holding same instance token is rejected on run:chunk, run:command_ack, and run:diff_update",
       ctx do
    {:ok, receipt} =
      Messages.post_message(ctx.room, user_credential(ctx.alice), %{
        body: "@codex steer fenced",
        client_msg_id: "f1-fence-test-1"
      })

    assert [command] = receipt.commands
    wt = worktree(ctx.instance)

    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [worktree_id: Ecto.UUID.dump!(wt)]
    )

    claim(ctx.instance, wt, ctx.run)
    local_wt = Repo.one!(from(w in "worktrees", where: w.id == type(^wt, :binary_id), select: w.local_worktree_id))
    channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    # Stale generation on run:chunk
    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation + 1,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "stale-gen"
      })

    assert_reply ref, :error, %{error: "ownership_lost"}

    # Stale runtime_epoch on run:chunk
    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 99,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "stale-epoch"
      })

    assert_reply ref, :error, %{error: "ownership_lost"}

    # Stale generation on run:command_ack
    ack_stale_gen =
      push(channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation + 1,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => command.id,
        "command_seq" => command.command_seq
      })

    assert_reply ack_stale_gen, :error, %{error: "ownership_lost"}

    # Stale runtime_epoch on run:command_ack
    ack_stale_epoch =
      push(channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 99,
        "run_id" => ctx.run.run_id,
        "command_id" => command.id,
        "command_seq" => command.command_seq
      })

    assert_reply ack_stale_epoch, :error, %{error: "ownership_lost"}

    # Stale runtime_epoch on run:diff_update
    diff_stale =
      push(channel, "run:diff_update", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 99,
        "run_id" => ctx.run.run_id,
        "worktree_id" => wt,
        "local_worktree_id" => local_wt,
        "launch_id" => "launch-" <> ctx.run.run_id,
        "receipt_id" => "rcpt-" <> ctx.run.run_id
      })

    assert_reply diff_stale, :error, %{error: "ownership_lost"}
  end

  test "pull_commands and pull_events accept their minimal payloads without protocol_version", ctx do
    channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    cmd_ref = push(channel, "pull_commands", %{})
    assert_reply cmd_ref, :ok, %{commands: commands}
    assert is_list(commands)

    ev_ref = push(channel, "pull_events", %{"after_seq" => 0, "redaction_version" => 0})
    assert_reply ev_ref, :ok, %{"mode" => "snapshot"}
  end

  defp ws_grant(user) do
    {_session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)
    grant.token
  end

  defp command_state(command_id) do
    Repo.one(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id),
        select: c.state
      )
    )
  end

  defp steer_tracker_id(command) do
    from(e in "execution_requests",
      where:
        e.cause_event_seq == ^command.covered_room_seq and
          e.target_agent_profile == "codex" and
          e.disposition == "steer",
      select: e.id
    )
    |> Repo.one()
    |> case do
      nil -> nil
      id -> Ecto.UUID.load!(id)
    end
  end

  defp tracker_disposition(tracker_id) do
    Repo.one(
      from(e in "execution_requests",
        where: e.id == type(^tracker_id, :binary_id),
        select: e.disposition
      )
    )
  end

  defp connect_socket(token, params \\ %{}) do
    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, params, connect_info: %{auth_token: token})

    socket
  end

  defp join_room(socket, room, payload) do
    payload = Map.put_new(payload, "protocol_version", "2.0.0")
    {:ok, reply, _channel} = Phoenix.ChannelTest.join(socket, "workroom:" <> room, payload)
    reply
  end

  defp join_channel(socket, room) do
    {:ok, _reply, channel} =
      Phoenix.ChannelTest.join(socket, "workroom:" <> room, %{
        "protocol_version" => "2.0.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    channel
  end
end
