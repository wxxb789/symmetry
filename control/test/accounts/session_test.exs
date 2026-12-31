defmodule SymmetryControlWeb.SessionTest do
  @moduledoc "Cookie sessions, and the rejection of everything a disabled user holds."
  use SymmetryControlWeb.ConnCase

  alias SymmetryControl.Accounts

  test "a session cookie authorizes reads, and logout needs the CSRF token and Origin" do
    token = Fixtures.sign_in().raw_token
    cookie = fn -> session_cookie(api_conn(), token) end

    assert cookie.() |> get("/portal/api/session") |> json_response(200)

    assert %{"error" => "origin_or_csrf_rejected"} =
             cookie.() |> post("/portal/api/logout") |> json_response(403)

    assert cookie.() |> csrf(token) |> post("/portal/api/logout") |> response(204)

    assert %{"error" => "credential_revoked"} = cookie.() |> get("/portal/api/session") |> json_response(401)
  end

  test "a disabled user's session, instance and recall tokens are all rejected" do
    user = Fixtures.user()
    session = Fixtures.sign_in(user)
    instance = Fixtures.enroll(user)
    recall = Fixtures.recall(instance)

    :ok = Accounts.disable_user(user.id)

    requests = [
      get(as(session.raw_token), "/portal/api/session"),
      json_post(as(instance.token), "/api/v2/recall-tokens", %{schema_version: "symmetry.v2.recall_token_request"}),
      json_post(as(recall.token), "/mcp/symmetry", %{jsonrpc: "2.0", id: 1, method: "tools/list"})
    ]

    for response <- requests, do: assert(%{"error" => "user_disabled"} = json_response(response, 403))
    assert Accounts.authenticate_session(session.raw_token) == {:error, :user_disabled}
  end
end
