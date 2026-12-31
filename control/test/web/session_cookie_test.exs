defmodule SymmetryControlWeb.SessionCookieTest do
  # async: false - toggles the global :session application env.
  use ExUnit.Case, async: false

  import SymmetryControl.TestEnv

  alias SymmetryControl.Contracts
  alias SymmetryControlWeb.SessionCookie

  test "deletion carries the same scope as issuance, with and without Secure cookies" do
    for {secure?, name} <- [{true, "__Host-sym_sess"}, {false, "sym_sess"}] do
      put_env(:session, Keyword.put(Application.fetch_env!(:symmetry_control, :session), :secure_cookies, secure?))

      conn = SessionCookie.delete_session(Plug.Test.conn(:post, "/portal/api/logout"))

      assert %{secure: ^secure?, path: "/", http_only: true, max_age: 0} = conn.resp_cookies[name]
    end
  end

  test "the auth session payload bounds identity fields in code points and stays schema-valid" do
    base = %{id: Ecto.UUID.generate(), display_name: "Ada", email: "ada@example.com"}

    for {user, display_name, email} <- [
          {%{base | display_name: String.duplicate("😀", 210)}, String.duplicate("😀", 200), base.email},
          {%{base | display_name: "  "}, base.id, base.email},
          {%{base | email: "éé"}, "Ada", nil},
          {%{base | email: String.duplicate("a", 321)}, "Ada", nil}
        ] do
      payload = SessionCookie.auth_payload(user, "sym_sess_token", DateTime.utc_now())

      assert payload["user"]["display_name"] == display_name
      assert payload["user"]["email"] == email
      assert :ok = Contracts.validate(:auth_session, payload)
    end
  end
end
