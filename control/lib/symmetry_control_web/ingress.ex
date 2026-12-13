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

  alias SymmetryControlWeb.WireErrors

  @max_body_bytes 1_048_576
  @archive_ingest_max_bytes 512 * 1024
  @read_length 65_536
  @mutating ~w(POST PUT PATCH DELETE)

  @impl true
  def init(opts), do: opts

  @impl true
  def call(conn, _opts) do
    normalized_path = normalize_path_info(conn.path_info)

    cond do
      legacy_path?(normalized_path) -> retire(conn)
      conn.method in @mutating -> read_raw_body(conn, normalized_path)
      true -> conn
    end
  end

  defp normalize_path_info(path_info) when is_list(path_info) do
    Enum.map(path_info, fn segment ->
      try do
        URI.decode(segment)
      rescue
        ArgumentError -> segment
      end
    end)
  end

  defp normalize_path_info(other), do: other

  defp legacy_path?(["api", "v1" | _]), do: true
  defp legacy_path?(_), do: false

  defp retire(conn), do: WireErrors.error(conn, :protocol_retired)

  defp read_raw_body(conn, normalized_path) do
    {limit, error_code, detail} = body_limit(normalized_path)

    case read_body(conn, length: limit, read_length: @read_length, read_timeout: 15_000) do
      {:ok, body, conn} ->
        assign(conn, :raw_body, body)

      {:more, partial, conn} when byte_size(partial) == limit ->
        # Bandit HTTP/1 chunked reading returns `:more` upon hitting the read
        # budget before reading the terminal zero chunk. Peek 1 byte to prove
        # EOF vs actual excess.
        case read_body(conn, length: 1, read_length: 1, read_timeout: 15_000) do
          {:ok, "", conn} -> assign(conn, :raw_body, partial)
          {:ok, _extra, conn} -> send_error(conn, 413, error_code, detail)
          {:more, _extra, conn} -> send_error(conn, 413, error_code, detail)
          {:error, :too_large} -> send_error(conn, 413, error_code, detail)
          {:error, _reason} -> send_error(conn, 400, "body_read_failed", "request body could not be read")
        end

      {:more, _partial, conn} ->
        send_error(conn, 413, error_code, detail)

      {:error, :too_large} ->
        send_error(conn, 413, error_code, detail)

      {:error, _reason} ->
        send_error(conn, 400, "body_read_failed", "request body could not be read")
    end
  end

  defp body_limit(["api", "v2", "archive", "ingest"]) do
    {@archive_ingest_max_bytes, "compressed_body_too_large", "request body exceeds 512 KiB"}
  end

  defp body_limit(_path) do
    {@max_body_bytes, "payload_too_large", "wire body exceeds 1 MiB"}
  end

  defp send_error(conn, status, "body_read_failed", detail) do
    WireErrors.error(conn, :body_read_failed, status: status, detail: detail)
  end

  defp send_error(conn, status, error, detail), do: WireErrors.error(conn, error, status: status, detail: detail)
end
