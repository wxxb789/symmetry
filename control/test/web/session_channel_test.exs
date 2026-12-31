defmodule SymmetryControlWeb.SessionChannelTest do
  use SymmetryControlWeb.ChannelCase

  test "a check-in replies ok without querying the credential again" do
    socket = Fixtures.sign_in() |> ws_grant() |> connect_socket!()
    payload = %{"protocol_version" => SymmetryControl.Contracts.protocol_version()}
    {:ok, _reply, channel} = subscribe_and_join(socket, "session:any", payload)

    assert_reply push(channel, "checkin", %{}), :ok

    # The handler runs here rather than in the channel so its queries can be captured.
    joined = :sys.get_state(channel.channel_pid)

    assert {{:reply, :ok, _socket}, []} =
             capture_queries(fn -> SymmetryControlWeb.SessionChannel.handle_in("checkin", %{}, joined) end)
  end
end
