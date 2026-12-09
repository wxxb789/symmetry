defmodule SymmetryControlWeb.Ingress do
  @moduledoc """
  Single bounded HTTP ingress point for wire bodies and the retired v1 surface.

  `/api/v1/*` is answered with `410 protocol_retired` before body parsing, method override,
  or content negotiation, so a malformed or unparsable legacy body and a non-JSON `Accept`
  header both still observe the retirement response. Every other mutating request reads at
  most one bounded raw body into `conn.assigns.raw_body`; contract endpoints scan and decode
  exactly those bytes once instead of letting a parser decode them first.
  """

  @behaviour Plug

  import Plug.Conn

  @max_body_bytes 1_048_576
  @read_length 65_536
  @mutating ~w(POST PUT PATCH DELETE)

  @impl true
  def init(opts), do: opts

  @impl true
  def call(conn, _opts) do
    cond do
      legacy_path?(conn.request_path) -> retire(conn)
      conn.method in @mutating -> read_raw_body(conn)
      true -> conn
    end
  end

  defp legacy_path?("/api/v1"), do: true
  defp legacy_path?(path), do: String.starts_with?(path, "/api/v1/")

  defp retire(conn) do
    conn
    |> put_resp_content_type("application/json")
    |> send_resp(:gone, Jason.encode!(%{"error" => "protocol_retired"}))
    |> halt()
  end

  defp read_raw_body(conn) do
    case read_body(conn, length: @max_body_bytes, read_length: @read_length, read_timeout: 15_000) do
      {:ok, body, conn} -> assign(conn, :raw_body, body)
      {:more, _partial, conn} -> too_large(conn)
      {:error, :too_large} -> too_large(conn)
      {:error, reason} -> send_error(conn, 400, "body_read_failed", inspect(reason))
    end
  end

  defp too_large(conn), do: send_error(conn, 413, "payload_too_large", "wire body exceeds 1 MiB")

  defp send_error(conn, status, error, detail) do
    conn
    |> put_resp_content_type("application/json")
    |> send_resp(status, Jason.encode!(%{"error" => error, "detail" => detail}))
    |> halt()
  end
end
