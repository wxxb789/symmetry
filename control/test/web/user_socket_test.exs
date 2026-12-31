defmodule SymmetryControlWeb.UserSocketTest do
  # async: false - rewrites the global :entra application env.
  use SymmetryControlWeb.ChannelCase, async: false

  alias SymmetryControl.Accounts

  defp entra(overrides), do: put_env(:entra, Keyword.merge(Application.fetch_env!(:symmetry_control, :entra), overrides))

  defp by_query(params), do: connect(SymmetryControlWeb.UserSocket, params, connect_info: %{})

  test "only transport credentials connect; long-lived bearers are refused in query parameters" do
    world = World.new()
    run = World.run!(world)
    recall = Fixtures.recall(world.instance)

    bearers = [
      {world.instance.token, %{}},
      {recall.token, %{}},
      {run.token, %{"run_id" => run.run_id}}
    ]

    for {token, params} <- bearers do
      assert {:ok, _socket} = connect_socket(token, params)

      for key <- ["token", "access_token"] do
        assert by_query(Map.put(params, key, token)) == :error
      end
    end

    grant = ws_grant(world.session)
    assert {:ok, _socket} = connect_socket(grant)
    assert {:ok, _socket} = by_query(%{"token" => grant})
    assert connect_socket(world.session.raw_token) == :error
    assert connect_socket(run.token) == :error
  end

  test "a WebSocket grant lives 300 seconds by default and is refused once expired" do
    session = Fixtures.sign_in()
    {:ok, grant} = Accounts.create_ws_grant(session)
    assert_in_delta DateTime.diff(grant.expires_at, DateTime.utc_now()), 300, 5

    entra(ws_grant_seconds: -1)
    assert connect_socket(ws_grant(session)) == :error
  end

  test "an expired run lease or a session past the group revalidation window cannot connect" do
    world = World.new()
    run = World.run!(world)
    update!("leases", [run_id: run.run_id], expires_at: DateTime.shift(DateTime.utc_now(), minute: -1))
    assert connect_socket(run.token, %{"run_id" => run.run_id}) == :error

    grant = ws_grant(world.session)
    assert {:ok, _socket} = connect_socket(grant)

    entra(required_group_id: Ecto.UUID.generate(), group_revalidation_seconds: 60)
    update!("users", [id: world.user.id], group_verified_at: DateTime.shift(DateTime.utc_now(), hour: -2))
    assert connect_socket(grant) == :error
  end
end
