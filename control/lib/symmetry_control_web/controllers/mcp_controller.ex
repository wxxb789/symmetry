defmodule SymmetryControlWeb.McpController do
  use SymmetryControlWeb, :controller

  alias SymmetryControl.Archive.Recall
  alias SymmetryControl.Contracts.RawJson

  @max_id_bytes 128

  def handle(conn, _params) do
    body = conn.assigns[:raw_body] || ""

    case decode(body) do
      {:ok, %{"method" => method} = payload} ->
        case validate_id(payload["id"]) do
          :ok ->
            respond(conn, payload["id"], method, payload["params"] || %{})

          :error ->
            json_rpc_error(conn, nil, -32_600, "invalid request id")
        end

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

  defp validate_id(nil), do: :ok
  defp validate_id(id) when is_integer(id), do: :ok
  defp validate_id(id) when is_binary(id), do: if(byte_size(id) <= @max_id_bytes, do: :ok, else: :error)
  defp validate_id(_), do: :error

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
        reserve = envelope_overhead(id, name)

        case Recall.execute(conn.assigns.credential, name, arguments, envelope_reserve: reserve) do
          {:ok, result} ->
            cap = tool_cap(name, arguments)
            envelope = build_capped_envelope(id, name, result, cap)
            conn |> put_resp_content_type("application/json") |> send_resp(200, envelope)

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

  defp tool_cap("symmetry_get_turn", %{"max_bytes" => max_bytes}) when is_integer(max_bytes) do
    min(max_bytes, Recall.wire_limit("symmetry_get_turn"))
  end

  defp tool_cap(name, _arguments), do: Recall.wire_limit(name)

  defp envelope_overhead(id, name) do
    sample = %{
      "jsonrpc" => "2.0",
      "id" => id,
      "result" => %{
        "content" => [%{"type" => "text", "text" => "#{name} count=20 truncated=true"}],
        "structuredContent" => %{},
        "isError" => false
      }
    }

    byte_size(Jason.encode!(sample)) + 32
  end

  defp build_capped_envelope(id, name, result, cap) do
    encoded = encode_envelope(id, summary_line(name, result), result)

    if byte_size(encoded) <= cap do
      encoded
    else
      # First shorten the text summary, then trim structuredContent fields so the
      # ACTUAL serialized JSON-RPC wire response NEVER exceeds `cap`.
      encoded_short = encode_envelope(id, "", result)

      if byte_size(encoded_short) <= cap do
        encoded_short
      else
        trimmed_result = trim_result_to_cap(id, result, cap)
        encode_envelope(id, "", trimmed_result)
      end
    end
  end

  defp encode_envelope(id, text, result) do
    Jason.encode!(%{
      "jsonrpc" => "2.0",
      "id" => id,
      "result" => %{
        "content" => [%{"type" => "text", "text" => text}],
        "structuredContent" => result,
        "isError" => false
      }
    })
  end

  defp trim_result_to_cap(id, %{"turns" => [first | _]}, cap) do
    minimal_turn = %{
      "turn_id" => first["turn_id"],
      "session_id" => first["session_id"],
      "incarnation_seq" => first["incarnation_seq"],
      "turn_seq" => first["turn_seq"],
      "truncated" => true
    }

    candidate = %{"turns" => [minimal_turn], "truncated" => true}
    if byte_size(encode_envelope(id, "", candidate)) <= cap, do: candidate, else: %{"turns" => [], "truncated" => true}
  end

  defp trim_result_to_cap(id, result, cap) do
    stripped =
      result
      |> Map.put("truncated", true)
      |> Map.delete("files_touched")

    if byte_size(encode_envelope(id, "", stripped)) <= cap, do: stripped, else: %{"truncated" => true}
  end

  defp json_rpc_error(conn, id, code, message) do
    json(conn, %{"jsonrpc" => "2.0", "id" => id, "error" => %{"code" => code, "message" => message}})
  end
end
