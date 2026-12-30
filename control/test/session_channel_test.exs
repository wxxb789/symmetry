defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControl.AuthCase, async: false

  import Phoenix.ChannelTest, except: [connect: 3]

  alias Ecto.Adapters.SQL.Sandbox
  alias Phoenix.Socket.Broadcast
  alias Phoenix.Socket.V2.JSONSerializer
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings

  @endpoint SymmetryControlWeb.Endpoint

  test "a short-lived session grant authenticates the socket and revocation disconnects it" do
    user = user()
    {session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, channel} =
      subscribe_and_join(socket, "session:test", %{"protocol_version" => Contracts.protocol_version()})

    monitor = Process.monitor(channel.channel_pid)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_session(session.id, user.id)

    assert_push "session_disconnect", %{"reason" => "credential_revoked"}, 1_000
    assert_receive {:DOWN, ^monitor, :process, _pid, :normal}, 1_000
  end

  test "S-2: check-in frames do not repeat transport credential queries" do
    user = user()
    {_session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, channel} =
      subscribe_and_join(socket, "session:test", %{"protocol_version" => Contracts.protocol_version()})

    parent = self()
    handler = "session-checkin-#{System.unique_integer([:positive])}"

    :ok =
      :telemetry.attach(
        handler,
        [:symmetry_control, :repo, :query],
        fn _event, _measurements, _metadata, _config -> send(parent, :repo_query) end,
        nil
      )

    on_exit(fn -> :telemetry.detach(handler) end)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok
    refute_receive :repo_query, 100
  end

  test "a raw session cookie value is not accepted as a socket credential" do
    user = user()
    {_session, raw_token} = session_token(user)

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_token})
  end

  test "long-lived bearers are rejected in URL query parameters and must use auth_token transport" do
    user = user()
    {instance, raw_token} = instance(user)

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"token" => raw_token}, connect_info: %{})

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"access_token" => raw_token}, connect_info: %{})

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_token})

    {:ok, _reply, channel} =
      subscribe_and_join(socket, "session:instance", %{"protocol_version" => Contracts.protocol_version()})

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_instance(instance.id, user.id)
  end

  test "revoking an instance token disconnects its websocket channel" do
    user = user()
    {instance, raw_token} = instance(user)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_token})

    {:ok, _reply, channel} =
      subscribe_and_join(socket, "session:instance", %{"protocol_version" => Contracts.protocol_version()})

    monitor = Process.monitor(channel.channel_pid)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    assert_receive {:DOWN, ^monitor, :process, _pid, :normal}, 1_000
  end

  test "revocation broadcasts a disconnect to the credential socket topic" do
    user = user()
    {session, raw_token} = session_token(user)
    {_sibling_session, sibling_raw} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, _channel} =
      subscribe_and_join(socket, "session:test", %{"protocol_version" => Contracts.protocol_version()})

    {:ok, sibling_cred} = Accounts.authenticate_session(sibling_raw)
    {:ok, sibling_grant} = Accounts.create_ws_grant(sibling_cred)

    {:ok, sibling_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: sibling_grant.token})

    topic = SymmetryControlWeb.UserSocket.id(socket)
    sibling_topic = SymmetryControlWeb.UserSocket.id(sibling_socket)
    :ok = SymmetryControlWeb.Endpoint.subscribe(topic)
    :ok = SymmetryControlWeb.Endpoint.subscribe(sibling_topic)

    assert :ok = Accounts.revoke_session(session.id, user.id)
    assert_receive %Broadcast{event: "disconnect", topic: ^topic}, 1_000
    refute_receive %Broadcast{event: "disconnect", topic: ^sibling_topic}, 100
  end

  test "revoking an instance disconnects dependent recall and run sockets" do
    user = user()
    {instance_record, raw_instance} = instance(user)
    {_recall, raw_recall} = recall_token(user, instance_record)
    live_run = run(instance_record)

    {:ok, inst_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_instance})

    {:ok, recall_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_recall})

    {:ok, run_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => live_run.run_id},
        connect_info: %{auth_token: live_run.run_token}
      )

    inst_topic = SymmetryControlWeb.UserSocket.id(inst_socket)
    recall_topic = SymmetryControlWeb.UserSocket.id(recall_socket)
    run_topic = SymmetryControlWeb.UserSocket.id(run_socket)

    :ok = SymmetryControlWeb.Endpoint.subscribe(inst_topic)
    :ok = SymmetryControlWeb.Endpoint.subscribe(recall_topic)
    :ok = SymmetryControlWeb.Endpoint.subscribe(run_topic)

    assert :ok = Accounts.revoke_instance(instance_record.id, user.id)
    assert_receive %Broadcast{event: "disconnect", topic: ^inst_topic}, 1_000
    assert_receive %Broadcast{event: "disconnect", topic: ^recall_topic}, 1_000
    assert_receive %Broadcast{event: "disconnect", topic: ^run_topic}, 1_000
  end

  test "an expired run lease cannot open a run socket" do
    user = user()
    {instance, _token} = instance(user)
    run = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)})

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => run.run_id},
               connect_info: %{auth_token: run.run_token}
             )
  end

  test "a session past the group revalidation window cannot check in" do
    previous = Application.get_env(:symmetry_control, :entra)

    Application.put_env(
      :symmetry_control,
      :entra,
      previous
      |> Keyword.put(:required_group_id, "11111111-2222-3333-4444-555555555555")
      |> Keyword.put(:group_revalidation_seconds, 60)
    )

    on_exit(fn -> Application.put_env(:symmetry_control, :entra, previous) end)

    user = user()
    {_session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    Repo.update_all(from(u in User, where: u.id == ^user.id),
      set: [group_verified_at: DateTime.shift(DateTime.utc_now(), hour: -2)]
    )

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})
  end

  test "disabling a user broadcasts disconnect to all active sockets and blocks new upgrades" do
    user = user()
    {_session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)
    {instance_record, raw_instance} = instance(user)
    {_recall, raw_recall} = recall_token(user, instance_record)

    {:ok, sess_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, inst_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_instance})

    {:ok, recall_socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_recall})

    sess_topic = SymmetryControlWeb.UserSocket.id(sess_socket)
    inst_topic = SymmetryControlWeb.UserSocket.id(inst_socket)
    recall_topic = SymmetryControlWeb.UserSocket.id(recall_socket)

    :ok = SymmetryControlWeb.Endpoint.subscribe(sess_topic)
    :ok = SymmetryControlWeb.Endpoint.subscribe(inst_topic)
    :ok = SymmetryControlWeb.Endpoint.subscribe(recall_topic)

    assert :ok = Accounts.disable_user(user.id)

    assert_receive %Broadcast{event: "disconnect", topic: ^sess_topic}, 1_000
    assert_receive %Broadcast{event: "disconnect", topic: ^inst_topic}, 1_000
    assert_receive %Broadcast{event: "disconnect", topic: ^recall_topic}, 1_000

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    assert :error =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_instance})
  end

  test "the settings helper exposes the WS grant lifetime" do
    assert Settings.ws_grant_seconds() == 300
  end

  test "transport-level heartbeat and timer terminate an unjoined socket on lease expiry and user disable" do
    previous_interval = Application.get_env(:symmetry_control, :ws_revalidate_interval_ms)
    Application.put_env(:symmetry_control, :ws_revalidate_interval_ms, 50)
    on_exit(fn -> Application.put_env(:symmetry_control, :ws_revalidate_interval_ms, previous_interval) end)

    user = user()
    {instance_record, _raw_instance} = instance(user)
    live_run = run(instance_record)

    connect_map = %{
      endpoint: SymmetryControlWeb.Endpoint,
      transport: :websocket,
      options: [serializer: [{JSONSerializer, "~> 2.0.0"}]],
      params: %{"vsn" => "2.0.0", "run_id" => live_run.run_id},
      connect_info: %{auth_token: live_run.run_token}
    }

    {:ok, state_socket} = SymmetryControlWeb.UserSocketTransport.connect(connect_map)
    {:ok, state_socket} = SymmetryControlWeb.UserSocketTransport.init(state_socket)

    # Heartbeat succeeds while lease is live (without joining any channel).
    heartbeat_frame = Jason.encode!([nil, "1", "phoenix", "heartbeat", %{}])

    assert {:reply, :ok, {:text, _reply}, state_socket} =
             SymmetryControlWeb.UserSocketTransport.handle_in({heartbeat_frame, opcode: :text}, state_socket)

    # Expire the run lease in PostgreSQL; the very next transport heartbeat MUST stop the socket.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^live_run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    assert {:stop, {:shutdown, :credential_expired}, _state} =
             SymmetryControlWeb.UserSocketTransport.handle_in({heartbeat_frame, opcode: :text}, state_socket)

    # Also verify the transport timer closes an idle unjoined socket when the owning user is disabled.
    {instance2, raw_instance2} = instance(user)

    inst_connect = %{
      endpoint: SymmetryControlWeb.Endpoint,
      transport: :websocket,
      options: [serializer: [{JSONSerializer, "~> 2.0.0"}]],
      params: %{"vsn" => "2.0.0"},
      connect_info: %{auth_token: raw_instance2}
    }

    {:ok, inst_state} = SymmetryControlWeb.UserSocketTransport.connect(inst_connect)
    {:ok, inst_state} = SymmetryControlWeb.UserSocketTransport.init(inst_state)

    # First timer tick while active stays open.
    assert {:ok, inst_state} =
             SymmetryControlWeb.UserSocketTransport.handle_info(:symmetry_transport_revalidate, inst_state)

    assert :ok = Accounts.revoke_instance(instance2.id, user.id)

    # Next timer tick terminates the idle transport.
    assert {:stop, {:shutdown, :credential_expired}, _state} =
             SymmetryControlWeb.UserSocketTransport.handle_info(:symmetry_transport_revalidate, inst_state)

    # Revocation broadcast also stops an open transport immediately.
    {_instance3, raw_instance3} = instance(user)

    {:ok, inst3_state} =
      SymmetryControlWeb.UserSocketTransport.connect(%{inst_connect | connect_info: %{auth_token: raw_instance3}})

    {:ok, inst3_state} = SymmetryControlWeb.UserSocketTransport.init(inst3_state)
    assert :ok = Accounts.disable_user(user.id)
    assert_receive %Broadcast{event: "disconnect"} = disconnect_msg, 1_000

    assert {:stop, {:shutdown, :disconnected}, _state} =
             SymmetryControlWeb.UserSocketTransport.handle_info(disconnect_msg, inst3_state)
  end

  test "live Bandit WebSocket endpoint isolates heartbeat expiry closure and idle timer revocation closure" do
    # Use `:auto` sandbox mode for this real-TCP Bandit test so both the test process and
    # Bandit's connection handler share committed rows cleanly; clean up created rows on exit.
    Sandbox.mode(Repo, :auto)
    on_exit(fn -> Sandbox.mode(Repo, :manual) end)

    previous_interval = Application.get_env(:symmetry_control, :ws_revalidate_interval_ms)
    on_exit(fn -> Application.put_env(:symmetry_control, :ws_revalidate_interval_ms, previous_interval) end)

    server = start_supervised!({Bandit, plug: SymmetryControlWeb.Endpoint, port: 0, ip: {127, 0, 0, 1}})
    {:ok, {_addr, port}} = ThousandIsland.listener_info(server)

    user = user()
    {instance_record, _raw_instance} = instance(user)
    live_run = run(instance_record)
    {instance2, raw_instance2} = instance(user)

    on_exit(fn ->
      Repo.delete_all(from(l in "leases", where: l.run_id == type(^live_run.run_id, :binary_id)))
      Repo.delete_all(from(r in "runs", where: r.id == type(^live_run.run_id, :binary_id)))
      Repo.delete_all(from(i in Instance, where: i.id in [^instance_record.id, ^instance2.id]))
      Repo.delete_all(from(u in User, where: u.id == ^user.id))
    end)

    # 1. Disable transport timer so ONLY the heartbeat gate can close the unjoined socket after lease expiry.
    Application.put_env(:symmetry_control, :ws_revalidate_interval_ms, 0)

    sock = ws_connect!(port, "/socket/websocket?vsn=2.0.0&run_id=#{live_run.run_id}", live_run.run_token)
    on_exit(fn -> :gen_tcp.close(sock) end)

    # Live heartbeat gets a Phoenix reply while lease is active (still unjoined).
    ws_send_text!(sock, Jason.encode!([nil, "1", "phoenix", "heartbeat", %{}]))
    assert {:text, reply_payload} = ws_recv_frame!(sock, 2_000)
    assert [nil, "1", "phoenix", "phx_reply", %{"status" => "ok"}] = Jason.decode!(reply_payload)

    # Expire the run lease in PostgreSQL: with the timer disabled, the socket stays open until heartbeat.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^live_run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)]
    )

    assert {:error, :timeout} = :gen_tcp.recv(sock, 0, 120)

    # Sending a heartbeat on the expired lease closes the real socket via the heartbeat revalidation gate.
    ws_send_text!(sock, Jason.encode!([nil, "2", "phoenix", "heartbeat", %{}]))
    assert ws_wait_closed!(sock, 2_000) == :closed

    # 2. Enable a short transport timer and revoke the instance directly in PostgreSQL WITHOUT
    # broadcasting PubSub `disconnect`, proving the real transport timer alone closes an idle socket.
    Application.put_env(:symmetry_control, :ws_revalidate_interval_ms, 80)

    sock2 = ws_connect!(port, "/socket/websocket?vsn=2.0.0", raw_instance2)
    on_exit(fn -> :gen_tcp.close(sock2) end)

    ws_send_text!(sock2, Jason.encode!([nil, "1", "phoenix", "heartbeat", %{}]))
    assert {:text, reply2} = ws_recv_frame!(sock2, 2_000)
    assert [nil, "1", "phoenix", "phx_reply", %{"status" => "ok"}] = Jason.decode!(reply2)

    Repo.update_all(
      from(i in Instance, where: i.id == ^instance2.id),
      set: [status: "revoked", revoked_at: DateTime.truncate(DateTime.utc_now(), :microsecond)]
    )

    assert ws_wait_closed!(sock2, 2_000) == :closed
  end

  defp ws_connect!(port, path, auth_token) do
    {:ok, sock} = :gen_tcp.connect({127, 0, 0, 1}, port, [:binary, active: false, packet: :raw], 2_000)
    key = Base.encode64(:crypto.strong_rand_bytes(16))
    encoded_token = Base.encode64(auth_token, padding: false)

    request =
      "GET #{path} HTTP/1.1\r\n" <>
        "Host: 127.0.0.1:#{port}\r\n" <>
        "Upgrade: websocket\r\n" <>
        "Connection: Upgrade\r\n" <>
        "Sec-WebSocket-Key: #{key}\r\n" <>
        "Sec-WebSocket-Version: 13\r\n" <>
        "Sec-WebSocket-Protocol: phoenix, base64url.bearer.phx.#{encoded_token}\r\n\r\n"

    :ok = :gen_tcp.send(sock, request)
    response = read_http_headers!(sock, "")
    assert response =~ "101 Switching Protocols"
    sock
  end

  defp read_http_headers!(sock, acc) do
    if String.contains?(acc, "\r\n\r\n") do
      acc
    else
      {:ok, chunk} = :gen_tcp.recv(sock, 0, 2_000)
      read_http_headers!(sock, acc <> chunk)
    end
  end

  defp ws_send_text!(sock, payload) when is_binary(payload) do
    mask = :crypto.strong_rand_bytes(4)
    len = byte_size(payload)

    len_header =
      cond do
        len < 126 -> <<1::1, len::7>>
        len <= 65_535 -> <<1::1, 126::7, len::16>>
        true -> <<1::1, 127::7, len::64>>
      end

    masked = xor_mask(payload, mask)
    frame = <<1::1, 0::3, 1::4, len_header::binary, mask::binary, masked::binary>>
    :ok = :gen_tcp.send(sock, frame)
  end

  defp xor_mask(data, <<m0, m1, m2, m3>>) do
    masks = {m0, m1, m2, m3}

    data
    |> :binary.bin_to_list()
    |> Enum.with_index()
    |> Enum.map(fn {byte, idx} -> Bitwise.bxor(byte, elem(masks, rem(idx, 4))) end)
    |> :binary.list_to_bin()
  end

  defp ws_recv_frame!(sock, timeout) do
    case :gen_tcp.recv(sock, 2, timeout) do
      {:ok, <<_fin::1, _rsv::3, opcode::4, _masked::1, len7::7>>} ->
        payload_len =
          case len7 do
            126 ->
              {:ok, <<len::16>>} = :gen_tcp.recv(sock, 2, timeout)
              len

            127 ->
              {:ok, <<len::64>>} = :gen_tcp.recv(sock, 8, timeout)
              len

            n ->
              n
          end

        payload =
          if payload_len == 0 do
            ""
          else
            {:ok, body} = :gen_tcp.recv(sock, payload_len, timeout)
            body
          end

        case opcode do
          1 -> {:text, payload}
          8 -> :closed
          9 -> {:ping, payload}
          _other -> {:other, opcode, payload}
        end

      {:error, :closed} ->
        :closed
    end
  end

  defp ws_wait_closed!(sock, timeout) do
    deadline = System.monotonic_time(:millisecond) + timeout
    do_ws_wait_closed(sock, deadline)
  end

  defp do_ws_wait_closed(sock, deadline) do
    remaining = max(deadline - System.monotonic_time(:millisecond), 1)

    case ws_recv_frame!(sock, remaining) do
      :closed -> :closed
      {:ping, _} -> do_ws_wait_closed(sock, deadline)
      other -> other
    end
  end
end
