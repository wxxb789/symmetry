defmodule SymmetryControlWeb.RevocationDisconnectTest do
  @moduledoc "Revocation closes the live sockets of the credential and everything derived from it, and no others."
  use SymmetryControlWeb.ChannelCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Accounts

  defp watch(kind, id) do
    topic = Accounts.socket_topic(kind, id)
    :ok = SymmetryControlWeb.Endpoint.subscribe(topic)
    topic
  end

  defp assert_disconnected(topics) do
    for topic <- topics, do: assert_receive(%Broadcast{event: "disconnect", topic: ^topic})
  end

  test "revoking a session closes its channel and leaves a sibling session connected" do
    user = Fixtures.user()
    session = Fixtures.sign_in(user)
    sibling = Fixtures.sign_in(user)

    {:ok, _reply, channel} =
      subscribe_and_join(connect_socket!(ws_grant(session)), "session:me", %{
        "protocol_version" => SymmetryControl.Contracts.protocol_version()
      })

    monitor = Process.monitor(channel.channel_pid)
    topic = watch(:user_session, session.id)
    sibling_topic = watch(:user_session, sibling.id)

    assert :ok = Accounts.revoke_session(session.id, user.id)

    assert_push "session_disconnect", %{"reason" => "credential_revoked"}
    assert_receive {:DOWN, ^monitor, :process, _pid, :normal}
    assert_disconnected([topic])
    refute_received %Broadcast{event: "disconnect", topic: ^sibling_topic}
    assert :error = connect_socket(ws_grant(session))
  end

  test "revoking an instance disconnects its own, recall and run sockets" do
    world = World.new()
    recall = Fixtures.recall(world.instance)
    run = World.run!(world)

    topics = [
      watch(:instance_token, world.instance.id),
      watch(:recall_mcp_token, recall.record.id),
      watch(:run_token, run.run_id)
    ]

    assert :ok = World.revoke(world)
    assert_disconnected(topics)
  end

  test "disabling a user disconnects every socket and blocks new connects" do
    user = Fixtures.user()
    session = Fixtures.sign_in(user)
    instance = Fixtures.enroll(user)
    recall = Fixtures.recall(instance)
    grant = ws_grant(session)

    topics = [
      watch(:user_session, session.id),
      watch(:instance_token, instance.id),
      watch(:recall_mcp_token, recall.record.id)
    ]

    assert :ok = Accounts.disable_user(user.id)
    assert_disconnected(topics)

    for token <- [grant, instance.token, recall.token], do: assert(:error = connect_socket(token))
  end
end
