defmodule SymmetryControlWeb.ConnCase do
  @moduledoc """
  `SymmetryControl.DataCase` plus HTTP helpers over the real endpoint.

      as(instance.token) |> json_post("/api/v2/...", body) |> json_response(200)

  `as/1` sends a bearer token and, for a user session token, the Origin and CSRF
  headers a mutating browser call needs. `api_conn/0` carries only the current
  protocol version; `@conn` in the context is the same thing.
  """

  import Phoenix.ConnTest, only: [dispatch: 5]
  import Plug.Conn

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Contracts
  alias SymmetryControl.Settings

  @endpoint SymmetryControlWeb.Endpoint

  defmacro __using__(opts) do
    quote do
      use SymmetryControl.DataCase, unquote(opts)

      import Phoenix.ConnTest
      import Plug.Conn
      import SymmetryControlWeb.ConnCase

      @endpoint SymmetryControlWeb.Endpoint

      setup do: {:ok, conn: api_conn()}
    end
  end

  def api_conn do
    put_req_header(Phoenix.ConnTest.build_conn(), "x-symmetry-protocol-version", Contracts.protocol_version())
  end

  def as("sym_sess_" <> _ = token) do
    api_conn()
    |> bearer(token)
    |> csrf(token)
  end

  def as(token), do: bearer(api_conn(), token)

  def bearer(conn, token), do: put_req_header(conn, "authorization", "Bearer " <> token)

  @doc "The same-origin headers bound to a session token (needed with cookie auth too)."
  def csrf(conn, session_token) do
    conn
    |> put_req_header("origin", Settings.public_origin())
    |> put_req_header("x-symmetry-csrf", Token.csrf_token(session_token))
  end

  def session_cookie(conn, session_token),
    do: put_req_header(conn, "cookie", "#{Settings.session_cookie_name()}=#{session_token}")

  @doc "Sends `body` as JSON. A binary body is sent verbatim, for raw-bytes cases."
  def json_post(conn, path, body), do: send_json(conn, :post, path, body)
  def json_put(conn, path, body), do: send_json(conn, :put, path, body)

  defp send_json(conn, method, path, body) do
    body = if is_binary(body), do: body, else: Jason.encode!(body)

    conn
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> dispatch(@endpoint, method, path, body)
  end
end
