defmodule SymmetryControlWeb.UserSocketTransportTest do
  # async: false - sets the global revalidation interval and shares the sandbox with
  # the Bandit connection process.
  use SymmetryControlWeb.ChannelCase, async: false

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts
  alias SymmetryControlWeb.UserSocketTransport, as: Transport

  @tick :symmetry_transport_revalidate
  @heartbeat {Jason.encode!([nil, "1", "phoenix", "heartbeat", %{}]), opcode: :text}

  setup do
    put_env(:ws_revalidate_interval_ms, 0)
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp open_transport(token, params \\ %{}) do
    {:ok, state} =
      Transport.connect(%{
        endpoint: SymmetryControlWeb.Endpoint,
        transport: :websocket,
        options: [serializer: [{Phoenix.Socket.V2.JSONSerializer, "~> 2.0.0"}]],
        params: Map.put(params, "vsn", "2.0.0"),
        connect_info: %{auth_token: token}
      })

    {:ok, state} = Transport.init(state)
    state
  end

  defp expire_lease(run),
    do: update!("leases", [run_id: run.run_id], expires_at: DateTime.shift(DateTime.utc_now(), minute: -1))

  # A direct row write: no PubSub notification reaches the transport.
  defp revoke_silently(instance_id), do: update!("instances", [id: instance_id], revoked_at: DateTime.utc_now())

  test "an unjoined transport stops on the next heartbeat or tick after lease expiry or revocation", ctx do
    run_state = open_transport(ctx.run.token, %{"run_id" => ctx.run.run_id})
    instance_state = open_transport(ctx.world.instance.token)

    assert {:reply, :ok, _frame, run_state} = Transport.handle_in(@heartbeat, run_state)
    assert {:ok, instance_state} = Transport.handle_info(@tick, instance_state)

    expire_lease(ctx.run)
    assert {:stop, {:shutdown, :credential_expired}, _} = Transport.handle_in(@heartbeat, run_state)
    assert {:stop, {:shutdown, :credential_expired}, _} = Transport.handle_info(@tick, run_state)

    revoke_silently(ctx.world.instance.id)
    assert {:stop, {:shutdown, :credential_expired}, _} = Transport.handle_in(@heartbeat, instance_state)
    assert {:stop, {:shutdown, :credential_expired}, _} = Transport.handle_info(@tick, instance_state)
  end

  test "a disconnect broadcast stops an open transport", ctx do
    state = open_transport(ctx.world.instance.token)

    :ok = Accounts.revoke_instance(ctx.world.instance.id, ctx.world.user.id)
    assert_receive %Broadcast{event: "disconnect"} = disconnect

    assert {:stop, {:shutdown, :disconnected}, _} = Transport.handle_info(disconnect, state)
  end

  test "interval 0 schedules no revalidation timer", ctx do
    put_env(:ws_revalidate_interval_ms, 1)
    open_transport(ctx.world.instance.token)
    assert_receive @tick

    put_env(:ws_revalidate_interval_ms, 0)
    open_transport(ctx.world.instance.token)
    refute_receive @tick, 20
  end

  test "on a real socket the configured timer closes an idle revoked connection", ctx do
    put_env(:ws_revalidate_interval_ms, 20)

    server =
      start_supervised!({Bandit, plug: SymmetryControlWeb.Endpoint, port: 0, ip: {127, 0, 0, 1}, startup_log: false})

    {:ok, {_address, port}} = ThousandIsland.listener_info(server)
    {:ok, socket} = :gen_tcp.connect({127, 0, 0, 1}, port, [:binary, active: false], 2_000)
    token = Base.url_encode64(ctx.world.instance.token, padding: false)

    :ok =
      :gen_tcp.send(socket, [
        "GET /socket/websocket?vsn=2.0.0 HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\n",
        "Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\n",
        "Sec-WebSocket-Key: #{Base.encode64(:crypto.strong_rand_bytes(16))}\r\n",
        "Sec-WebSocket-Protocol: phoenix, base64url.bearer.phx.#{token}\r\n\r\n"
      ])

    assert {:ok, "HTTP/1.1 101" <> _} = :gen_tcp.recv(socket, 0, 2_000)

    revoke_silently(ctx.world.instance.id)
    assert drain_until_closed(socket) == :closed
  end

  defp drain_until_closed(socket) do
    case :gen_tcp.recv(socket, 0, 2_000) do
      {:ok, _frame} -> drain_until_closed(socket)
      {:error, reason} -> reason
    end
  end
end
