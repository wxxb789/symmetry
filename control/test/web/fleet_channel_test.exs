defmodule SymmetryControlWeb.FleetChannelTest do
  use SymmetryControlWeb.ChannelCase

  alias SymmetryControl.Accounts

  defp join_fleet(socket, team_id),
    do:
      subscribe_and_join(socket, "fleet:" <> team_id, %{
        "protocol_version" => SymmetryControl.Contracts.protocol_version()
      })

  defp outsider do
    user = Fixtures.user()
    team = insert!("teams", %{slug: Fixtures.unique("team"), name: "Other"})
    update!("users", [id: user.id], team_id: team)
    %{user | team_id: team}
  end

  test "only own-team user sessions and instance tokens join the fleet topic" do
    world = World.new()
    run = World.run!(world)
    team_id = world.user.team_id
    other = outsider()

    assert {:ok, %{team_id: ^team_id}, _} = join_fleet(connect_socket!(ws_grant(world.session)), team_id)
    assert {:ok, _reply, _} = join_fleet(connect_socket!(world.instance.token), team_id)
    assert_push "presence_state", %{}

    forbidden = [
      connect_socket!(run.token, %{"run_id" => run.run_id}),
      connect_socket!(Fixtures.recall(world.instance).token),
      connect_socket!(ws_grant(Fixtures.sign_in(other))),
      connect_socket!(Fixtures.enroll(other).token)
    ]

    for socket <- forbidden do
      assert {:error, %{error: "forbidden", retry: "never"}} = join_fleet(socket, team_id)
    end
  end

  test "a join on a socket whose instance was revoked afterwards is unauthorized" do
    user = Fixtures.user()
    instance = Fixtures.enroll(user)
    socket = connect_socket!(instance.token)

    :ok = Accounts.revoke_instance(instance.id, user.id)

    assert {:error, %{error: "unauthorized", retry: "never"}} = join_fleet(socket, user.team_id)
  end
end
