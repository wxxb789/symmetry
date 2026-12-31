defmodule SymmetryControlWeb.ChannelJoinVersionTest do
  use SymmetryControlWeb.ChannelCase

  alias SymmetryControl.Contracts

  test "every channel topic admits a join only with the current protocol version" do
    session = Fixtures.sign_in()
    room = Fixtures.room(Fixtures.project())
    current = Contracts.protocol_version()
    stale = current <> ".stale"

    for topic <- ["workroom:" <> room.id, "fleet:" <> session.user.team_id, "session:any"] do
      join = fn payload -> subscribe_and_join(connect_socket!(ws_grant(session)), topic, payload) end

      assert {:ok, _reply, _channel} = join.(%{"protocol_version" => current}), topic

      for {payload, received} <- [{%{"protocol_version" => stale}, stale}, {%{}, "missing"}] do
        assert {:error, %{error: "protocol_version_mismatch", retry: "never", context: context}} = join.(payload), topic
        assert context == %{expected: current, received: received}
      end
    end
  end
end
