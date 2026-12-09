defmodule SymmetryControlWeb.SessionCookie do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Settings

  def put_session(conn, raw_token, max_age_seconds) do
    put_resp_cookie(conn, Settings.session_cookie_name(), raw_token, cookie_opts(max_age_seconds))
  end

  def delete_session(conn), do: delete_resp_cookie(conn, Settings.session_cookie_name(), cookie_delete_opts())

  def put_login(conn, binding, max_age_seconds) do
    put_resp_cookie(conn, Settings.login_cookie_name(), binding, cookie_opts(max_age_seconds))
  end

  def delete_login(conn), do: delete_resp_cookie(conn, Settings.login_cookie_name(), cookie_delete_opts())

  def read_login(conn), do: conn.req_cookies[Settings.login_cookie_name()]
  def read_session(conn), do: conn.req_cookies[Settings.session_cookie_name()]

  def auth_payload(user, raw_token, expires_at) do
    display_name = bounded_display_name(user.display_name || user.email || user.id, user.id)

    user_payload =
      maybe_put_email(%{"id" => user.id, "display_name" => display_name}, user.email)

    %{
      "schema_version" => "symmetry.v2.auth_session",
      "user" => user_payload,
      "expires_at" => DateTime.to_iso8601(expires_at),
      "csrf_token" => Token.csrf_token(raw_token)
    }
  end

  defp bounded_display_name(value, fallback) when is_binary(value) do
    trimmed = String.trim(value)

    if trimmed == "" do
      truncate_codepoints(fallback, 200)
    else
      truncate_codepoints(trimmed, 200)
    end
  end

  defp bounded_display_name(_value, fallback), do: truncate_codepoints(fallback, 200)

  defp maybe_put_email(map, email) when is_binary(email) do
    len = codepoint_length(email)

    if len >= 3 and len <= 320 do
      Map.put(map, "email", email)
    else
      map
    end
  end

  defp maybe_put_email(map, _email), do: map

  defp codepoint_length(value), do: length(String.to_charlist(value))

  defp truncate_codepoints(value, max) do
    value
    |> String.to_charlist()
    |> Enum.take(max)
    |> List.to_string()
  end

  defp cookie_opts(max_age_seconds) do
    [
      http_only: true,
      secure: Settings.secure_cookies?(),
      same_site: "Lax",
      path: "/",
      max_age: max_age_seconds
    ]
  end

  # `__Host-` cookies are deleted only when the deletion carries the same Secure scope.
  defp cookie_delete_opts do
    [http_only: true, secure: Settings.secure_cookies?(), same_site: "Lax", path: "/"]
  end
end
