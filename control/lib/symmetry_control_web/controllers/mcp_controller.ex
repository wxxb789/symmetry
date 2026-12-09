defmodule SymmetryControlWeb.McpController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Contracts.RawJson

  def handle(conn, _params) do
    body = conn.assigns[:raw_body] || ""

    case decode(body) do
      {:ok, %{"method" => method} = payload} ->
        respond(conn, payload["id"], method)

      {:ok, _payload} ->
        json_rpc_error(conn, nil, -32_600, "invalid request")

      {:error, code} ->
        conn
        |> put_status(:bad_request)
        |> json(%{"error" => "malformed_wire_json", "code" => Atom.to_string(code)})
    end
  end

  defp decode(body) do
    with :ok <- RawJson.scan(body),
         {:ok, payload} <- Jason.decode(body) do
      {:ok, payload}
    else
      {:error, {code, _message}} -> {:error, code}
      {:error, %Jason.DecodeError{}} -> {:error, :invalid_json}
    end
  end

  defp respond(conn, id, "initialize") do
    json(conn, %{
      "jsonrpc" => "2.0",
      "id" => id,
      "result" => %{
        "protocolVersion" => "2025-06-18",
        "serverInfo" => %{"name" => "symmetry", "version" => "2.0.0"},
        "capabilities" => %{"tools" => %{}}
      }
    })
  end

  defp respond(conn, id, "tools/list") do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "result" => %{"tools" => []}})
  end

  defp respond(conn, _id, "notifications/initialized") do
    send_resp(conn, :accepted, "")
  end

  defp respond(conn, id, _method) do
    json_rpc_error(conn, id, -32_601, "method not found")
  end

  defp json_rpc_error(conn, id, code, message) do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "error" => %{"code" => code, "message" => message}})
  end
end
