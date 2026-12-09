defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControl.AuthCase, async: false

  import Phoenix.ChannelTest, except: [connect: 3]

  alias Phoenix.Socket.Broadcast
  alias Phoenix.Socket.V2.JSONSerializer
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.User
  alias SymmetryControl.Settings

  @endpoint SymmetryControlWeb.Endpoint

  test "a short-lived session grant authenticates the socket and revocation rejects the next message" do
    user = user()
    {session, raw_token} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, channel} = subscribe_and_join(socket, "session:test", %{})

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_session(session.id, user.id)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :error, %{error: "credential_revoked"}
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

    {:ok, _reply, channel} = subscribe_and_join(socket, "session:instance", %{})
    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_instance(instance.id, user.id)
  end

  test "revoking an instance token rejects the next websocket message" do
    user = user()
    {instance, raw_token} = instance(user)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_token})

    {:ok, _reply, channel} = subscribe_and_join(socket, "session:instance", %{})

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_instance(instance.id, user.id)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :error, %{error: "credential_revoked"}
  end

  test "revocation broadcasts a disconnect to the credential socket topic" do
    user = user()
    {session, raw_token} = session_token(user)
    {_sibling_session, sibling_raw} = session_token(user)
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, _channel} = subscribe_and_join(socket, "session:test", %{})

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
end
