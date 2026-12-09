defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControl.AuthCase, async: false

  import Phoenix.ChannelTest, except: [connect: 3]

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

  test "the daemon token transport is the socket query parameter Phoenix populates" do
    user = user()
    {instance, raw_token} = instance(user)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"token" => raw_token}, connect_info: %{})

    {:ok, _reply, channel} = subscribe_and_join(socket, "session:instance", %{})
    assert channel |> Phoenix.ChannelTest.push("checkin", %{}) |> assert_reply(:ok)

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
    {:ok, credential} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(credential)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, _channel} = subscribe_and_join(socket, "session:test", %{})

    topic = SymmetryControlWeb.UserSocket.id(socket)
    :ok = SymmetryControlWeb.Endpoint.subscribe(topic)

    assert :ok = Accounts.revoke_session(session.id, user.id)
    assert_receive %Phoenix.Socket.Broadcast{event: "disconnect", topic: ^topic}, 1_000
  end

  test "an expired run lease cannot open a run socket" do
    user = user()
    {instance, _token} = instance(user)
    run = run(instance, %{expires_at: DateTime.shift(DateTime.utc_now(), minute: -1)})

    assert {:ok, socket} =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => run.run_id},
               connect_info: %{auth_token: run.run_token}
             )

    assert {:error, %{error: "credential_expired"}} = subscribe_and_join(socket, "session:run", %{})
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

    assert {:ok, socket} =
             Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    assert {:error, %{error: "group_revalidation_required"}} =
             subscribe_and_join(socket, "session:stale", %{})
  end

  test "a disabled user cannot open a websocket" do
    user = user()
    {_session, raw_token} = session_token(user)

    Repo.update_all(from(u in User, where: u.id == ^user.id),
      set: [disabled_at: DateTime.utc_now()]
    )

    assert Accounts.authenticate_session(raw_token) == {:error, :user_disabled}
  end

  test "the settings helper exposes the WS grant lifetime" do
    assert Settings.ws_grant_seconds() == 300
  end
end
