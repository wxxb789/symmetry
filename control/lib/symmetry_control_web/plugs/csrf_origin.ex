defmodule SymmetryControlWeb.Plugs.CsrfOrigin do
  @moduledoc """
  Cookie-authenticated mutations require the exact configured Origin and the
  per-session CSRF token. Bearer credentials carry no ambient browser authority
  and are exempt.
  """

  @behaviour Plug

  import Plug.Conn

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Settings

  @mutating ~w(POST PUT PATCH DELETE)

  @impl true
  def init(opts), do: opts

  @impl true
  def call(%{method: method, assigns: %{credential: %Credential{kind: :user_session, raw_token: raw}}} = conn, _opts)
      when method in @mutating do
    if valid_origin?(conn) and valid_csrf?(conn, raw) do
      conn
    else
      reject(conn)
    end
  end

  def call(conn, _opts), do: conn

  defp valid_origin?(conn) do
    case get_req_header(conn, "origin") do
      [origin] -> origin == Settings.public_origin()
      _other -> false
    end
  end

  defp valid_csrf?(conn, raw_token) do
    case get_req_header(conn, "x-symmetry-csrf") do
      [token] -> Token.secure_compare(token, Token.csrf_token(raw_token))
      _other -> false
    end
  end

  defp reject(conn) do
    conn
    |> put_status(403)
    |> Phoenix.Controller.json(%{"error" => "origin_or_csrf_rejected"})
    |> halt()
  end
end
