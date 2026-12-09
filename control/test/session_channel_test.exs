defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControl.AuthCase, async: false

  import Phoenix.ChannelTest, except: [connect: 3]

  alias SymmetryControl.Accounts

  @endpoint SymmetryControlWeb.Endpoint

  test "revocation rejects the next websocket message" do
    user = user()
    {session, raw_token} = session_token(user)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: raw_token})

    {:ok, _reply, channel} = subscribe_and_join(socket, "session:test", %{})

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :ok

    assert :ok = Accounts.revoke_session(session.id, user.id)

    ref = Phoenix.ChannelTest.push(channel, "checkin", %{})
    assert_reply ref, :error, %{error: "credential_revoked"}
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

  test "a disabled user cannot open a websocket" do
    user = user()
    {_session, raw_token} = session_token(user)

    Repo.update_all(from(u in SymmetryControl.Accounts.User, where: u.id == ^user.id),
      set: [disabled_at: DateTime.utc_now()]
    )

    assert Accounts.authenticate_session(raw_token) == {:error, :user_disabled}
  end
end
