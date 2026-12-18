defmodule SymmetryControlWeb.WorkroomChannelSinglePathTest do
  use SymmetryControl.DataCase, async: false

  import Phoenix.ChannelTest
  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Approvals
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Steering
  alias SymmetryControl.Workrooms.Switches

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

    duplicate =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "duplicate"
      })

    assert_reply duplicate, :ok, %{accepted: true, chunk_seq: 2}
    refute_push "run:token_delta", %{chunk_seq: 2, text: "duplicate"}, 100

    out_of_order =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "late"
      })

    assert_reply out_of_order, :ok, %{accepted: true, chunk_seq: 1}
    refute_push "run:token_delta", %{chunk_seq: 1, text: "late"}, 100
  end

  test "admission through StartTurn emits exactly one run:turn_started and replay is stored-only", ctx do
    wt = worktree(ctx.instance)
    task = task(ctx.project, ctx.alice, %{host_instance_id: ctx.instance.id, worktree_id: wt})
    room = workroom(ctx.project, %{task_id: task, max_agent_hops: 3})

    {:ok, msg} =
      Messages.post_message(room, user_credential(ctx.alice), %{body: "@codex start once", client_msg_id: "single-start-1"})

    {:ok, admitted} = Admission.admit_next(room, instance_credential(ctx.instance))

    {:ok, discussion} =
      Messages.post_message(room, user_credential(ctx.alice), %{
        body: "[discuss] a newer epoch before activation",
        client_msg_id: "single-start-discussion"
      })

    assert admitted["epoch_id"] == msg.epoch_id
    assert discussion.epoch_id > admitted["epoch_id"]

    channel = join_channel(connect_socket(ws_grant(ctx.alice)), room)
    refute_push "run:turn_started", _, 50

    cred = %SymmetryControl.Accounts.Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: ctx.instance.id,
      user_id: ctx.alice.id,
      raw_token: admitted["run_token"]
    }

    attrs = %{
      runtime_epoch: 0,
      turn_id: "turn-single-start",
      steer_mode: "native_mid_turn",
      seed_room_seq: admitted["seed_room_seq"],
      redaction_version: admitted["redaction_version"],
      claim_id: admitted["claim_id"],
      generation: admitted["generation"]
    }

    {:ok, started} = Steering.start_turn(admitted["run_id"], cred, attrs)
    assert started.replayed == false
    assert started.observed_room_seq == msg.seq
    assert started.room_seq == discussion.seq

    assert Repo.one!(from(r in "runs", where: r.id == type(^admitted["run_id"], :binary_id), select: r.epoch_id)) ==
             admitted["epoch_id"]

    assert_push "run:turn_started", %{
      "run_id" => run_id,
      "turn_id" => "turn-single-start",
      "room_seq" => room_seq,
      "state_version" => state_version,
      "redaction_version" => 0
    }

    assert run_id == admitted["run_id"]
    assert room_seq == discussion.seq
    assert state_version == started.state_version

    assert_push "room:state_updated", %{"state_version" => ^state_version, "active_turns" => active_turns}
    assert Enum.any?(active_turns, &(&1["run_id"] == admitted["run_id"] and &1["turn_id"] == "turn-single-start"))

    {:ok, replay} = Steering.start_turn(admitted["run_id"], cred, attrs)
    assert replay.replayed == true
    assert replay.state_version == started.state_version
    assert replay.canonical_seed_json == started.canonical_seed_json
    assert replay.seed_sha256 == started.seed_sha256

    refute_push "run:turn_started", _, 200
    refute_push "room:state_updated", _, 100
    assert channel.channel_pid != nil
  end

  test "abort and approve_tool delivery and settlement use run:command_ack and survive pull_commands replay", ctx do
    assert {:ok, approval} =
             Approvals.request(ctx.room, ctx.run.run_id, instance_credential(ctx.instance), %{
               claim_id: ctx.run.claim_id,
               generation: ctx.run.generation,
               runtime_epoch: 0,
               turn_id: ctx.turn.turn_id,
               payload: %{"tool" => "bash", "command" => "ls", "summary" => "List files"}
             })

    instance_channel = join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    abort = Command.insert_run_command!(ctx.run.run_id, "abort", payload: %{"reason" => "pause_take_over"})
    Notify.run_command(ctx.room, abort)
    assert_push "run:command", %{"id" => abort_id, "kind" => "abort"}
    assert abort_id == abort.id

    applied_ref =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => abort.id,
        "command_seq" => abort.command_seq,
        "outcome" => "applied"
      })

    assert_reply applied_ref, :ok, %{accepted: true, command_id: command_id}
    assert command_id == abort.id
    assert command_state(abort.id) == "applied"

    assert {:ok, resolved} =
             Approvals.resolve(ctx.room, approval.approval_id, user_credential(ctx.alice), "approved", "resolve-ack-1")

    approve = resolved.command
    assert_push "run:command", %{"id" => approve_id, "kind" => "approve_tool"}
    assert approve_id == approve.id

    reject_ref =
      push(instance_channel, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => approve.id,
        "command_seq" => approve.command_seq,
        "outcome" => "rejected"
      })

    assert_reply reject_ref, :ok
    assert command_state(approve.id) == "rejected"

    second_abort = Command.insert_run_command!(ctx.run.run_id, "abort", payload: %{"reason" => "pause_take_over"})

    reconnected =
      join_channel(connect_socket(ctx.instance_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    assert_push "run:command", %{"id" => second_id, "kind" => "abort"}
    assert second_id == second_abort.id

    pull_ref = push(reconnected, "pull_commands", %{})
    assert_reply pull_ref, :ok, %{commands: commands}
    assert Enum.any?(commands, &(&1["id"] == second_abort.id))

    unknown_ref =
      push(reconnected, "run:command_ack", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "command_id" => second_abort.id,
        "command_seq" => second_abort.command_seq,
        "outcome" => "unknown"
      })

    assert_reply unknown_ref, :ok
    assert command_state(second_abort.id) == "unknown"

    pull_after = push(reconnected, "pull_commands", %{})
    assert_reply pull_after, :ok, %{commands: []}
  end

  test "two producer sockets keep isolated preview caches with per-socket duplicate, order, and gap handling", ctx do
    channel_a = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    channel_b = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    assert channel_a.channel_pid != channel_b.channel_pid

    chunk = fn channel, seq, text ->
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => seq,
        "text" => text
      })
    end

    assert_reply chunk.(channel_a, 1, "a1"), :ok, %{accepted: true, chunk_seq: 1}
    assert_reply chunk.(channel_b, 1, "b1"), :ok, %{accepted: true, chunk_seq: 1}

    dup_ref = chunk.(channel_b, 1, "b-duplicate")
    assert_reply dup_ref, :ok, %{accepted: true, chunk_seq: 1}

    assert_reply chunk.(channel_b, 2, "b2"), :ok, %{accepted: true, chunk_seq: 2}
    late_ref = chunk.(channel_b, 1, "b-late")
    assert_reply late_ref, :ok, %{accepted: true, chunk_seq: 1}

    gap_ref = chunk.(channel_a, 3, "a-gap")
    assert_reply gap_ref, :error, %{error: "chunk_seq_gap", context: %{expected_chunk_seq: 2}}
    assert_reply chunk.(channel_a, 2, "a2"), :ok, %{accepted: true, chunk_seq: 2}

    refute_push "run:token_delta", %{text: "b-duplicate"}, 150
    refute_push "run:token_delta", %{text: "b-late"}, 100
    refute_push "run:token_delta", %{text: "a-gap"}, 100
  end

  test "cache-hit preview chunks issue zero queries and transport credential revalidation takes no lock or transaction",
       ctx do
    socket = connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id})
    channel = join_channel(socket, ctx.room)

    first =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "first"
      })

    assert_reply first, :ok

    parent = self()
    channel_pid = channel.channel_pid
    handler = "preview-telemetry-#{System.unique_integer([:positive])}"

    :ok =
      :telemetry.attach(
        handler,
        [:symmetry_control, :repo, :query],
        fn _event, _measurements, metadata, _config ->
          sql = Map.get(metadata, :query) || ""

          cond do
            self() == channel_pid -> send(parent, {:channel_query, sql})
            self() == parent -> send(parent, {:revalidate_query, sql})
            true -> :ok
          end
        end,
        nil
      )

    on_exit(fn -> :telemetry.detach(handler) end)

    for seq <- 2..6 do
      ref =
        push(channel, "run:chunk", %{
          "claim_id" => ctx.run.claim_id,
          "generation" => ctx.run.generation,
          "runtime_epoch" => 0,
          "run_id" => ctx.run.run_id,
          "turn_id" => ctx.turn.turn_id,
          "chunk_seq" => seq,
          "text" => "chunk-#{seq}"
        })

      assert_reply ref, :ok
    end

    # Exercise the same real UserSocket credential revalidation the socket transport runs per frame.
    assert :ok = SymmetryControlWeb.UserSocket.revalidate_transport(socket)

    {channel_queries, revalidate_queries} = collect_queries([], [])

    assert channel_queries == []
    assert revalidate_queries != []

    assert Enum.all?(revalidate_queries, fn sql ->
             String.starts_with?(String.upcase(String.trim_leading(sql)), "SELECT") and
               not locking_or_transaction_sql?(sql)
           end)
  end

  test "cached preview authorization rejects after lease expiry in time with no invalidation notification", ctx do
    channel = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    expires_at = DateTime.add(Clock.now(), 1, :second)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [expires_at: expires_at]
    )

    first =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "cached"
      })

    assert_reply first, :ok
    assert_push "run:token_delta", %{chunk_seq: 1}

    wait_ms = max(DateTime.diff(expires_at, Clock.now(), :millisecond), 0) + 50
    Process.sleep(wait_ms)

    expired =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "after-lease-expiry"
      })

    assert_reply expired, :error, %{error: "lease_expired"}
    refute_push "run:token_delta", %{chunk_seq: 2}, 100
  end

  test "re-authorization after cached lease expiry still enforces chunk_seq dedup and gap checks", ctx do
    channel = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)
    short_expiry = DateTime.shift(Clock.now(), second: 1)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [expires_at: short_expiry]
    )

    first =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "cached"
      })

    assert_reply first, :ok
    assert_push "run:token_delta", %{chunk_seq: 1, text: "cached"}

    wait_ms = max(DateTime.diff(short_expiry, Clock.now(), :millisecond), 0) + 50
    Process.sleep(wait_ms)

    renewed_expiry = DateTime.shift(Clock.now(), minute: 10)

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^ctx.run.run_id, :binary_id)),
      set: [expires_at: renewed_expiry]
    )

    gap =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 3,
        "text" => "gap-after-renewal"
      })

    assert_reply gap, :error, %{error: "chunk_seq_gap", context: %{expected_chunk_seq: 2}}
    refute_push "run:token_delta", %{chunk_seq: 3, text: "gap-after-renewal"}, 100

    duplicate =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "duplicate-after-renewal"
      })

    assert_reply duplicate, :ok, %{accepted: true, chunk_seq: 1}
    refute_push "run:token_delta", %{chunk_seq: 1, text: "duplicate-after-renewal"}, 100

    contiguous =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "contiguous-after-renewal"
      })

    assert_reply contiguous, :ok, %{accepted: true, chunk_seq: 2}
    assert_push "run:token_delta", %{chunk_seq: 2, text: "contiguous-after-renewal"}
  end

  test "turn settlement publishes preview invalidation and rejects the next preview", ctx do
    channel = join_channel(connect_socket(ctx.run.run_token, %{"run_id" => ctx.run.run_id}), ctx.room)

    first =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 1,
        "text" => "before-settle"
      })

    assert_reply first, :ok

    {:ok, _settled} =
      Messages.publish_reply(ctx.room, ctx.run.run_id, run_credential(ctx.run), %{
        runtime_epoch: 0,
        turn_id: ctx.turn.turn_id,
        body: "turn complete",
        claim_id: ctx.run.claim_id,
        generation: ctx.run.generation
      })

    _ = :sys.get_state(channel.channel_pid)

    ref =
      push(channel, "run:chunk", %{
        "claim_id" => ctx.run.claim_id,
        "generation" => ctx.run.generation,
        "runtime_epoch" => 0,
        "run_id" => ctx.run.run_id,
        "turn_id" => ctx.turn.turn_id,
        "chunk_seq" => 2,
        "text" => "after-settle"
      })

    assert_reply ref, :error, %{error: "turn_not_active"}
  end

  test "an Agent Switch fence supersession drops the cached preview authorization", _ctx do
    user = user()
    project = project()
    {instance_record, _instance_token} = instance(user)
    worktree = worktree(instance_record)

    task =
      task(project, user, %{
        host_instance_id: instance_record.id,
        worktree_id: worktree
      })

    room = workroom(project, %{task_id: task, max_agent_hops: 3})
    run = run(instance_record, user, room, %{target_agent_profile: "codex", task_id: task})
    claim(instance_record, worktree, run)
    turn = start_turn(run)

    channel = join_channel(connect_socket(run.run_token, %{"run_id" => run.run_id}), room)

    first =
      push(channel, "run:chunk", %{
        "claim_id" => run.claim_id,
        "generation" => run.generation,
        "runtime_epoch" => 0,
        "run_id" => run.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 1,
        "text" => "before-switch"
      })

    assert_reply first, :ok
    assert_push "run:token_delta", %{chunk_seq: 1}

    assert {:ok, %{switch_id: switch_id}} =
             Switches.initiate(task, user_credential(user), %{
               from_run_id: run.run_id,
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    # The switch's state update is relayed after its preview invalidation.
    assert_push "room:state_updated", %{"latest_switch" => %{"switch_id" => ^switch_id}}

    next =
      push(channel, "run:chunk", %{
        "claim_id" => run.claim_id,
        "generation" => run.generation,
        "runtime_epoch" => 0,
        "run_id" => run.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 2,
        "text" => "after-switch"
      })

    assert_reply next, :error, %{error: "ownership_lost"}
  end

  test "preview authorization refreshes room task binding so promoted writer rooms enforce claim ownership", ctx do
    wt = worktree(ctx.instance)
    room = workroom(ctx.project, %{task_id: nil, max_agent_hops: 3})
    run = run(ctx.instance, ctx.alice, room, %{target_agent_profile: "codex"})
    turn = start_turn(run)

    channel = join_channel(connect_socket(run.run_token, %{"run_id" => run.run_id}), room)

    promoted_task = task(ctx.project, ctx.alice, %{host_instance_id: ctx.instance.id, worktree_id: wt})

    Repo.update_all(
      from(w in "workrooms", where: w.id == type(^room, :binary_id)),
      set: [task_id: Ecto.UUID.dump!(promoted_task)]
    )

    ref =
      push(channel, "run:chunk", %{
        "claim_id" => run.claim_id,
        "generation" => run.generation,
        "runtime_epoch" => 0,
        "run_id" => run.run_id,
        "turn_id" => turn.turn_id,
        "chunk_seq" => 1,
        "text" => "promoted"
      })

    assert_reply ref, :error, %{error: "ownership_lost"}
    refute_push "run:token_delta", %{chunk_seq: 1}, 100
  end

  defp collect_queries(channel_acc, revalidate_acc) do
    receive do
      {:channel_query, sql} -> collect_queries([sql | channel_acc], revalidate_acc)
      {:revalidate_query, sql} -> collect_queries(channel_acc, [sql | revalidate_acc])
    after
      100 -> {Enum.reverse(channel_acc), Enum.reverse(revalidate_acc)}
    end
  end

  defp locking_or_transaction_sql?(sql) do
    normalized = sql |> String.trim_leading() |> String.upcase()

    String.starts_with?(normalized, "BEGIN") or
      String.starts_with?(normalized, "SAVEPOINT") or
      String.starts_with?(normalized, "START TRANSACTION") or
      String.starts_with?(normalized, "SET TRANSACTION") or
      String.contains?(normalized, "FOR UPDATE") or
      String.contains?(normalized, "FOR KEY SHARE") or
      String.contains?(normalized, "FOR SHARE")
  end

  defp command_state(command_id) do
    Repo.one(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id),
        select: c.state
      )
    )
  end

  defp connect_socket(token, params \\ %{}) do
    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, params, connect_info: %{auth_token: token})

    socket
  end

  defp join_channel(socket, room) do
    {:ok, _reply, channel} =
      Phoenix.ChannelTest.join(socket, "workroom:" <> room, %{
        "protocol_version" => "2.1.0",
        "after_seq" => 0,
        "redaction_version" => 0
      })

    channel
  end

  defp ws_grant(user) do
    {_session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)
    grant.token
  end
end
