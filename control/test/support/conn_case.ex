defmodule SymmetryControl.ConnCase do
  @moduledoc false

  import Plug.Conn

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Settings

  defmacro __using__(opts) do
    quote do
      use SymmetryControl.DataCase, unquote(opts)

      import Phoenix.ConnTest, except: [build_conn: 0]
      import Plug.Conn
      import SymmetryControl.ConnCase

      @endpoint SymmetryControlWeb.Endpoint

      setup do
        {:ok, conn: SymmetryControl.ConnCase.build_conn()}
      end
    end
  end

  def build_conn do
    put_req_header(
      Phoenix.ConnTest.build_conn(),
      "x-symmetry-protocol-version",
      SymmetryControl.Contracts.protocol_version()
    )
  end

  def json_body(conn), do: Jason.decode!(conn.resp_body)

  def json_post(conn, path, body) do
    conn
    |> put_default_protocol_version()
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> Phoenix.ConnTest.dispatch(SymmetryControlWeb.Endpoint, :post, path, Jason.encode!(body))
  end

  def json_put(conn, path, body) do
    conn
    |> put_default_protocol_version()
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> Phoenix.ConnTest.dispatch(SymmetryControlWeb.Endpoint, :put, path, Jason.encode!(body))
  end

  def raw_post(conn, path, body) do
    conn
    |> put_default_protocol_version()
    |> put_req_header("content-type", "application/json")
    |> put_req_header("accept", "application/json")
    |> Phoenix.ConnTest.dispatch(SymmetryControlWeb.Endpoint, :post, path, body)
  end

  def send_cookie(conn, name, value) do
    put_req_header(conn, "cookie", "#{name}=#{value}")
  end

  def send_bearer(conn, token) do
    put_req_header(conn, "authorization", "Bearer " <> token)
  end

  def send_csrf(conn, raw_session_token) do
    conn
    |> put_req_header("origin", Settings.public_origin())
    |> put_req_header("x-symmetry-csrf", Token.csrf_token(raw_session_token))
  end

  defp put_default_protocol_version(conn) do
    case get_req_header(conn, "x-symmetry-protocol-version") do
      [] -> put_req_header(conn, "x-symmetry-protocol-version", SymmetryControl.Contracts.protocol_version())
      _ -> conn
    end
  end
end
