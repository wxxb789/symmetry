defmodule SymmetryControlWeb.PortalAccessTest do
  # async: false - rewrites the global :entra application env.
  use SymmetryControlWeb.ConnCase, async: false

  alias SymmetryControlWeb.Protocol

  # Every privileged portal route in the protocol manifest.
  defp routes do
    for %{"path" => "/portal/api" <> _ = path, "credential" => "user_session_privileged"} = operation <-
          Protocol.operations() do
      {operation["method"], Regex.replace(~r/\{[a-z_]+\}/, path, fn _ -> Ecto.UUID.generate() end)}
    end
  end

  defp call(conn, {method, path}), do: dispatch(conn, SymmetryControlWeb.Endpoint, method, path, nil)

  test "privileged portal routes need a session and refuse instance tokens" do
    instance = Fixtures.enroll()
    assert length(routes()) > 10

    for route <- routes() do
      assert %{"error" => "unauthenticated"} = json_response(call(api_conn(), route), 401), inspect(route)
      assert %{"error" => "unauthorized_credential_class"} = json_response(call(as(instance.token), route), 403)
    end
  end

  test "stale group verification blocks every privileged route but not the session bootstrap" do
    credential = Fixtures.sign_in()
    entra = Application.fetch_env!(:symmetry_control, :entra)
    put_env(:entra, Keyword.merge(entra, required_group_id: Ecto.UUID.generate(), group_revalidation_seconds: 300))

    bootstrap = fn -> credential.raw_token |> as() |> get("/portal/api/session") |> json_response(200) end
    verified_at = &update!("users", [id: credential.user_id], group_verified_at: &1)

    verified_at.(DateTime.utc_now())
    refute bootstrap.()["group_revalidation_required"]
    assert json_response(get(as(credential.raw_token), "/portal/api/board"), 200)

    verified_at.(DateTime.shift(DateTime.utc_now(), minute: -10))
    assert bootstrap.()["group_revalidation_required"]

    for route <- routes() do
      assert %{"error" => "group_revalidation_required"} = json_response(call(as(credential.raw_token), route), 403),
             inspect(route)
    end
  end
end
