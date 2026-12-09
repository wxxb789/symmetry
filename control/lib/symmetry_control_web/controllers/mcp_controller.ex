defmodule SymmetryControlWeb.McpController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Contracts.RawJson

  def handle(conn, _params) do
    body = conn.assigns[:raw_body] || ""

    case decode(body) do
      {:ok, %{"method" => method} = payload} ->
        respond(conn, payload["id"], method, payload["params"] || %{})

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

  defp respond(conn, id, "initialize", _params) do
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

  defp respond(conn, id, "tools/list", _params) do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "result" => %{"tools" => Recall.tools()}})
  end

  defp respond(conn, id, "tools/call", %{"name" => name} = params) when is_binary(name) do
    arguments = Map.get(params, "arguments", %{})

    case Recall.validate_arguments(name, arguments) do
      {:error, %{code: "unknown_tool", message: message}} ->
        json_rpc_error(conn, id, -32_601, message)

      {:error, %{code: "invalid_params", message: message}} ->
        json_rpc_error(conn, id, -32_602, message)

      :ok ->
        case Recall.execute(conn.assigns.credential, name, arguments) do
          {:ok, result} ->
            # Avoid duplicating the entire JSON payload in both `content[].text` and
            # `structuredContent`, keeping the FULL encoded MCP response under the hard
            # wire ceiling for the tool.
            json(conn, %{
              "jsonrpc" => "2.0",
              "id" => id,
              "result" => %{
                "content" => [%{"type" => "text", "text" => summary_line(name, result)}],
                "structuredContent" => result,
                "isError" => false
              }
            })

          {:error, %{code: "invalid_params", message: message}} ->
            json_rpc_error(conn, id, -32_602, message)

          {:error, %{code: code, message: message}} ->
            json(conn, %{
              "jsonrpc" => "2.0",
              "id" => id,
              "result" => %{
                "content" => [%{"type" => "text", "text" => message}],
                "structuredContent" => %{"error" => code},
                "isError" => true
              }
            })
        end
    end
  end

  defp respond(conn, id, "tools/call", _params) do
    json_rpc_error(conn, id, -32_602, "invalid params")
  end

  defp respond(conn, id, "ping", _params) do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "result" => %{}})
  end

  defp respond(conn, _id, "notifications/initialized", _params) do
    send_resp(conn, :accepted, "")
  end

  defp respond(conn, id, _method, _params) do
    json_rpc_error(conn, id, -32_601, "method not found")
  end

  defp summary_line("symmetry_recall", result) do
    "memories=#{length(result["memories"] || [])} turns=#{length(result["turns"] || [])} truncated=#{result["truncated"] == true}"
  end

  defp summary_line("symmetry_sketch", result) do
    "session=#{result["session_id"]} outline=#{length(result["outline"] || [])} truncated=#{result["truncated"] == true}"
  end

  defp summary_line(name, result) do
    count =
      cond do
        is_list(result["turns"]) -> length(result["turns"])
        is_list(result["sessions"]) -> length(result["sessions"])
        is_list(result["memories"]) -> length(result["memories"])
        is_list(result["events"]) -> length(result["events"])
        true -> 0
      end

    "#{name} count=#{count} truncated=#{result["truncated"] == true}"
  end

  defp json_rpc_error(conn, id, code, message) do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "error" => %{"code" => code, "message" => message}})
  end
end
