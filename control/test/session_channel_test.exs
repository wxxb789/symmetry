defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControl.AuthCase, async: false

  import Phoenix.ChannelTest, except: [connect: 3]

  alias Phoenix.Socket.Broadcast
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
end
