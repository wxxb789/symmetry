defmodule SymmetryControlWeb.SessionCookieTest do
  use ExUnit.Case, async: false

  alias SymmetryControlWeb.SessionCookie

  setup do
    previous = Application.get_env(:symmetry_control, :session)
    on_exit(fn -> Application.put_env(:symmetry_control, :session, previous) end)
    :ok
  end

  test "secure __Host- cookies are deleted with the same Secure scope as issuance" do
    Application.put_env(
      :symmetry_control,
      :session,
      :symmetry_control
      |> Application.get_env(:session, [])
      |> Keyword.put(:secure_cookies, true)
    )

    conn = SessionCookie.delete_session(Plug.Test.conn(:post, "/portal/api/logout"))
    cookie = conn.resp_cookies["__Host-sym_sess"]

    assert cookie[:secure] == true
    assert cookie[:path] == "/"
    assert cookie[:max_age] == 0
    assert cookie[:http_only] == true
  end

  test "loopback development cookies are issued and deleted without a Secure attribute" do
    Application.put_env(
      :symmetry_control,
      :session,
      :symmetry_control
      |> Application.get_env(:session, [])
      |> Keyword.put(:secure_cookies, false)
    )

    conn = SessionCookie.delete_session(Plug.Test.conn(:post, "/portal/api/logout"))
    cookie = conn.resp_cookies["sym_sess"]

    assert cookie[:secure] == false
    assert cookie[:max_age] == 0
  end
end
