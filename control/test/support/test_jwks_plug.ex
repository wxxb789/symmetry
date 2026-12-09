defmodule SymmetryControl.TestJwksPlug do
  @moduledoc false

  import Plug.Conn

  def init(jwks), do: jwks

  def call(conn, jwks) do
    conn
    |> put_resp_content_type("application/json")
    |> send_resp(:ok, Jason.encode!(jwks))
  end
end
