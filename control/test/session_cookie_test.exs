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

  test "auth_payload bounds display_name and email in Unicode code points to Draft 7 limits" do
    astral = String.duplicate("😀", 210)
    user = %{id: "0193ad10-1234-7abc-8def-0123456789ab", display_name: astral, email: "éé"}
    payload = SessionCookie.auth_payload(user, "sym_sess_token", ~U[2026-12-16 14:06:02Z])

    # 210 astral characters truncated to exactly 200 code points, valid under auth-session schema.
    assert String.length(payload["user"]["display_name"]) == 200
    # 2 code points (4 UTF-8 bytes) must NOT pass the 3-code-point email minimum.
    refute Map.has_key?(payload["user"], "email")
    assert :ok = SymmetryControl.Contracts.validate(:auth_session, payload)

    # 101 astral chars (202 UTF-16 code units, 101 code points) stay intact.
    astral_101 = String.duplicate("😀", 101)

    payload_101 =
      SessionCookie.auth_payload(
        %{user | display_name: astral_101, email: "ok@example.com"},
        "sym_sess_token",
        ~U[2026-12-16 14:06:02Z]
      )

    assert payload_101["user"]["display_name"] == astral_101
    assert payload_101["user"]["email"] == "ok@example.com"
    assert :ok = SymmetryControl.Contracts.validate(:auth_session, payload_101)
  end
end
