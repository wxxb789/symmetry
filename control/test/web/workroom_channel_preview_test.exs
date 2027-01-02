defmodule SymmetryControlWeb.WorkroomChannelPreviewTest do
  use SymmetryControlWeb.ChannelCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControlWeb.UserSocket
  alias SymmetryControlWeb.WorkroomChannel

  setup do
    world = World.new()
    run = World.run!(world)
    turn = World.start_turn!(world, run)
    %{world: world, run: run, turn_id: turn.turn_id}
  end

  defp producer(ctx, run \\ nil) do
    run = run || ctx.run
    socket = connect_socket!(run.token, %{"run_id" => run.run_id})
    {:ok, _reply, channel} = join_workroom(socket, ctx.world.room_id)
    channel
  end

  defp chunk(ctx, seq, text \\ "text") do
    %{
      "claim_id" => ctx.run.claim_id,
      "run_id" => ctx.run.run_id,
      "turn_id" => ctx.turn_id,
      "chunk_seq" => seq,
      "text" => text
    }
  end

  # The clock is set inside the channel, so only the channel's time moves.
  defp set_channel_clock(channel, run, boundary) do
    :sys.replace_state(channel.channel_pid, fn socket ->
      World.travel!(run, boundary)
      socket
    end)
  end

  # Runs the handler in the test process, where queries can be captured. Returns the reply and the socket carrying the updated preview cache.
  defp deliver(socket, payload) do
    {:reply, reply, socket} = WorkroomChannel.handle_in("run:chunk", payload, socket)
    {reply, socket}
  end

  defp published do
    receive do
      %Broadcast{event: "run:token_delta", payload: frame} -> [{frame.chunk_seq, frame.text} | published()]
    after
      0 -> []
    end
  end

  test "each producer socket publishes its chunks in order, acking repeats and refusing gaps", ctx do
    Notify.subscribe(ctx.world.room_id)
    a = :sys.get_state(producer(ctx).channel_pid)
    b = :sys.get_state(producer(ctx).channel_pid)

    assert {{:ok, %{accepted: true}}, a} = deliver(a, chunk(ctx, 1, "a1"))
    assert {{:ok, _}, b} = deliver(b, chunk(ctx, 1, "b1"))
    assert {{:ok, %{chunk_seq: 1}}, b} = deliver(b, chunk(ctx, 1, "duplicate"))
    assert {{:ok, _}, b} = deliver(b, chunk(ctx, 2, "b2"))
    assert {{:ok, %{chunk_seq: 1}}, _b} = deliver(b, chunk(ctx, 1, "late"))

    assert {{:error, %{error: "chunk_seq_gap", context: %{expected_chunk_seq: 2}}}, a} = deliver(a, chunk(ctx, 3, "gap"))
    assert {{:ok, _}, _a} = deliver(a, chunk(ctx, 2, "a2"))

    assert published() == [{1, "a1"}, {1, "b1"}, {2, "b2"}, {2, "a2"}]

    # A reconnected producer starts with an empty cache.
    assert {{:ok, _}, _} = deliver(:sys.get_state(producer(ctx).channel_pid), chunk(ctx, 1, "again"))
    assert published() == [{1, "again"}]
  end

  test "an oversized chunk or an unsafe sequence number is never published", ctx do
    Notify.subscribe(ctx.world.room_id)
    channel = producer(ctx)

    # The schema bounds characters and integers; the byte bound is the channel's own.
    for {payload, expected} <- [
          {chunk(ctx, 1, String.duplicate("a", 65_537)), "invalid_request"},
          {chunk(ctx, 9_007_199_254_740_992), "invalid_request"},
          {chunk(ctx, 1, String.duplicate("é", 32_769)), "invalid_chunk"}
        ] do
      assert_reply push(channel, "run:chunk", payload), :error, %{error: ^expected}
    end

    assert published() == []
  end

  test "cached chunks touch no database and frame revalidation only reads", ctx do
    socket = :sys.get_state(producer(ctx).channel_pid)
    {{:ok, _}, socket} = deliver(socket, chunk(ctx, 1))

    {_, queries} = capture_queries(fn -> Enum.reduce(2..5, socket, &elem(deliver(&2, chunk(ctx, &1)), 1)) end)
    assert queries == []

    transport = connect_socket!(ctx.run.token, %{"run_id" => ctx.run.run_id})
    {:ok, reads} = capture_queries(fn -> UserSocket.revalidate_transport(transport) end)

    assert reads != []

    for sql <- reads do
      assert sql =~ ~r/^\s*SELECT/i
      refute sql =~ ~r/FOR (UPDATE|SHARE|KEY SHARE|NO KEY UPDATE)/i
    end
  end

  test "a cached stream is refused once its lease passes, without any notification", ctx do
    Notify.subscribe(ctx.world.room_id)
    channel = producer(ctx)
    set_channel_clock(channel, ctx.run, :expiry)
    assert_reply push(channel, "run:chunk", chunk(ctx, 1, "first")), :ok

    set_channel_clock(channel, ctx.run, :expired)

    assert_reply push(channel, "run:chunk", chunk(ctx, 2, "expired")), :error, %{error: "lease_expired"}
    assert published() == [{1, "first"}]
  end

  test "re-authorizing after a lease renewal keeps the stream's sequence state", ctx do
    Notify.subscribe(ctx.world.room_id)
    channel = producer(ctx)
    set_channel_clock(channel, ctx.run, :expiry)
    assert_reply push(channel, "run:chunk", chunk(ctx, 1, "first")), :ok

    # Past the cached expiry, but renewed before the producer sends again.
    set_channel_clock(channel, ctx.run, :expired)
    update!("leases", [run_id: ctx.run.run_id], expires_at: DateTime.shift(World.lease_expires_at(ctx.run), minute: 10))

    assert_reply push(channel, "run:chunk", chunk(ctx, 3, "gap")), :error, %{
      error: "chunk_seq_gap",
      context: %{expected_chunk_seq: 2}
    }

    assert_reply push(channel, "run:chunk", chunk(ctx, 1, "duplicate")), :ok
    assert_reply push(channel, "run:chunk", chunk(ctx, 2, "resumed")), :ok
    assert published() == [{1, "first"}, {2, "resumed"}]
  end

  test "turn settlement, lease rotation and Agent Switch drop the cached authorization", ctx do
    invalidations = [
      {"turn_not_active", fn ctx -> {:ok, _} = World.publish(ctx.world, ctx.run, ctx.turn_id, "done") end},
      {"unauthorized",
       fn ctx ->
         update!("leases", [run_id: ctx.run.run_id], lease_token_sha256: :crypto.hash(:sha256, "rotated"))
         Notify.invalidate_previews(ctx.world.room_id, %{run_id: ctx.run.run_id})
       end},
      {"ownership_lost",
       fn ctx ->
         World.initiate_switch!(ctx.world, ctx.run)
       end}
    ]

    for {{error, invalidate}, index} <- Enum.with_index(invalidations) do
      # Each case needs its own world; the first reuses the one from setup.
      ctx = if index == 0, do: ctx, else: fresh_stream(ctx)
      channel = producer(ctx)
      assert_reply push(channel, "run:chunk", chunk(ctx, 1)), :ok

      invalidate.(ctx)

      assert_reply push(channel, "run:chunk", chunk(ctx, 2)), :error, %{error: ^error}
    end
  end

  test "authorization re-reads the room's task, so a room promoted without a claim is refused", ctx do
    room = Fixtures.room(ctx.world.project_id)
    world = %{ctx.world | room_id: room.id}
    run = World.run!(world, access: :readonly)
    update!("execution_requests", [id: run.request_id], access_mode: "writer")
    update!("runs", [id: run.run_id], access_mode: "writer", admission_worktree_id: world.worktree.id)
    turn = World.start_turn!(world, run)
    channel = producer(%{ctx | world: world}, run)

    unclaimed = World.new(user: ctx.world.user, instance: ctx.world.instance, project_id: ctx.world.project_id)
    update!("workrooms", [id: unclaimed.room_id], task_id: nil)
    update!("workrooms", [id: room.id], task_id: unclaimed.task_id)

    payload = chunk(%{ctx | run: run, turn_id: turn.turn_id}, 1)
    assert_reply push(channel, "run:chunk", payload), :error, %{error: "ownership_lost"}
  end

  defp fresh_stream(ctx) do
    world = World.new()
    run = World.run!(world)
    %{ctx | world: world, run: run, turn_id: World.start_turn!(world, run).turn_id}
  end
end
