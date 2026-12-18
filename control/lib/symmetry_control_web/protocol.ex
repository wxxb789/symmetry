defmodule SymmetryControlWeb.Protocol do
  @moduledoc """
  The single compile-time protocol adapter for every HTTP controller and Channel.

  `protocol-manifest.json` is read once while this module compiles: request schemas,
  accepted response schemas, path-parameter schemas, channel topics, and event schemas
  all come from that table. Requests never compile a schema, never name one by hand,
  and never fall back to a lenient map decoder.
  """

  alias SymmetryControl.Contracts
  alias SymmetryControl.Contracts.RawJson
  alias SymmetryControl.Settings
  alias SymmetryControlWeb.WireErrors

  @manifest_file Path.join(Contracts.contracts_root(), "generated/protocol-manifest.json")
  @external_resource @manifest_file
  @manifest @manifest_file |> File.read!() |> Jason.decode!()
  @protocol_version @manifest["protocol_version"]
  @raw_scan_errors [:invalid_utf8, :invalid_json, :duplicate_key, :unsafe_integer, :trailing_data, :payload_too_large]

  for_result =
    for operation <- @manifest["http"] do
      segments =
        operation["path"]
        |> String.split("/", trim: true)
        |> Enum.map(fn
          "{" <> rest -> {:param, String.trim_trailing(rest, "}")}
          literal -> literal
        end)

      {operation["method"], segments, operation}
    end

  @routes Enum.sort_by(for_result, fn {method, segments, operation} -> {method, segments, operation["operation_id"]} end)

  @route_index Enum.group_by(@routes, fn {method, [first | _], _operation} -> {method, first} end)
  @channels Map.new(@manifest["channels"], &{&1["topic"], &1})

  @type operation :: map()
  @type rejection :: {:error, atom(), String.t()}

  defmodule ResponseError do
    @moduledoc false

    defexception [:message]
  end

  @doc "The compiled protocol version."
  @spec protocol_version() :: String.t()
  def protocol_version, do: @protocol_version

  @doc "Every compiled HTTP operation, in manifest order."
  @spec operations() :: [operation()]
  def operations, do: @manifest["http"]

  @doc "Compiled `\"METHOD /path/{param}\"` route keys."
  @spec route_keys() :: [String.t()]
  def route_keys do
    Enum.map(@manifest["http"], fn operation ->
      operation["method"] <> " " <> operation["path"]
    end)
  end

  @doc "Every compiled Channel operation keyed by its wildcard topic."
  @spec channels() :: %{String.t() => map()}
  def channels, do: @channels

  @doc "Resolves the manifest operation for a routed conn."
  @spec operation(Plug.Conn.t()) :: {:ok, operation()} | :error
  def operation(%Plug.Conn{} = conn) do
    case conn.private[:protocol_operation] || conn.assigns[:protocol_operation] do
      nil -> match_operation(conn.method, conn.path_info)
      operation -> {:ok, operation}
    end
  end

  @doc "Resolves the manifest operation for a method and already-normalized path_info."
  @spec operation_for(String.t(), [String.t()]) :: {:ok, operation()} | :error
  def operation_for(method, path_info) when is_binary(method) and is_list(path_info) do
    match_operation(method, path_info)
  end

  @spec operation!(Plug.Conn.t()) :: operation()
  def operation!(%Plug.Conn{} = conn) do
    case operation(conn) do
      {:ok, operation} -> operation
      :error -> raise ArgumentError, "no compiled protocol operation for #{conn.method} #{conn.request_path}"
    end
  end

  @doc "Validates declared UUID path parameters against their compiled schemas."
  @spec validate_path_params(operation(), map()) :: :ok | {:error, :invalid_param, map()}
  def validate_path_params(operation, path_params) do
    operation
    |> Map.get("parameters", [])
    |> Enum.reduce_while(:ok, fn
      %{"in" => "path", "name" => name, "schema" => schema}, :ok when is_binary(schema) ->
        case Map.get(path_params, name) do
          nil ->
            {:halt, {:error, :invalid_param, %{parameter: name}}}

          value ->
            case Contracts.validate(schema, value, Settings.contracts_dir()) do
              :ok -> {:cont, :ok}
              {:error, _code, _detail} -> {:halt, {:error, :invalid_param, %{parameter: name}}}
            end
        end

      _parameter, :ok ->
        {:cont, :ok}
    end)
  end

  @doc """
  Validates declared query parameters that carry a compiled schema (such as UUIDs,
  SHA-256 digests, or enums) when present and non-empty.
  """
  @spec validate_query_params(operation(), map()) :: :ok | {:error, :invalid_param, map()}
  def validate_query_params(operation, query_params) when is_map(query_params) do
    operation
    |> Map.get("parameters", [])
    |> Enum.reduce_while(:ok, fn
      %{"in" => "query", "name" => name, "schema" => schema}, :ok when is_binary(schema) ->
        case Map.get(query_params, name) do
          value when value in [nil, ""] ->
            {:cont, :ok}

          value when is_binary(value) ->
            case Contracts.validate(schema, value, Settings.contracts_dir()) do
              :ok -> {:cont, :ok}
              {:error, _code, _detail} -> {:halt, {:error, :invalid_param, %{parameter: name}}}
            end

          _other ->
            {:halt, {:error, :invalid_param, %{parameter: name}}}
        end

      _parameter, :ok ->
        {:cont, :ok}
    end)
  end

  def validate_query_params(_operation, _query_params), do: :ok

  @doc """
  Decodes and validates the routed request body against the operation's compiled
  request schema. Operations that declare no body accept only an empty JSON object.
  """
  @spec decode(Plug.Conn.t()) :: {:ok, map()} | rejection()
  def decode(%Plug.Conn{} = conn) do
    operation = operation!(conn)
    body = conn.assigns[:raw_body] || ""

    case operation["request_schema"] do
      nil ->
        decode_undeclared_body(body)

      schema ->
        cap = operation["body_cap_bytes"] || 1_048_576
        Contracts.decode(schema, body, Settings.contracts_dir(), max_bytes: cap)
    end
  end

  @doc "Decodes with an empty body allowed, for optional portal/channel bodies."
  @spec decode_optional(Plug.Conn.t()) :: {:ok, map()} | rejection()
  def decode_optional(conn) do
    case conn.assigns[:raw_body] do
      empty when empty in [nil, ""] -> {:ok, %{}}
      _body -> decode(conn)
    end
  end

  @doc """
  Channel half of the handshake: a join naming another protocol version is rejected
  with the compiled envelope, and the join payload must satisfy its compiled schema.
  """
  @spec check_join(String.t(), map()) :: :ok | {:error, map()}
  def check_join(topic, payload) when is_map(payload) do
    with :ok <- check_protocol_version(payload),
         {:ok, _validated} <- decode_channel(topic, :join, payload) do
      :ok
    else
      {:error, :protocol_version_mismatch, received} ->
        WireErrors.channel_error(:protocol_version_mismatch,
          context: %{expected: @protocol_version, received: received}
        )

      {:error, code, detail} when is_atom(code) ->
        WireErrors.channel_error(code, detail: detail)
    end
  end

  def check_join(_topic, _payload), do: WireErrors.channel_error(:invalid_request)

  @doc "Compiled schema for a Channel inbound event, or `nil` when it is undeclared."
  @spec channel_event_schema(String.t(), String.t()) :: String.t() | nil
  def channel_event_schema(topic, event) do
    case channel(topic) do
      nil ->
        nil

      channel ->
        Enum.find_value(channel["inbound"], fn
          %{"event" => ^event, "schema" => schema} -> schema
          _entry -> nil
        end)
    end
  end

  @doc "Validates one inbound Channel event payload against its compiled schema."
  @spec decode_channel(String.t(), atom() | String.t(), map()) :: {:ok, map()} | rejection()
  def decode_channel(topic, event, payload) when is_map(payload) do
    channel = channel(topic)
    event = to_string(event)

    with true <- not is_nil(channel),
         {:ok, schema} <- join_or_event_schema(channel, event),
         :ok <- validate_payload(schema, payload) do
      {:ok, payload}
    else
      false -> {:error, :unknown_event, "undeclared channel topic"}
      :error -> {:error, :unknown_event, "undeclared channel event"}
      {:error, :schema_invalid, detail} -> {:error, :invalid_request, detail}
    end
  end

  def decode_channel(_topic, _event, _payload), do: {:error, :invalid_request, "payload must be a JSON object"}

  @doc """
  Sends one HTTP JSON response. In `:test`, the payload must satisfy the operation's
  compiled response schema before it is written.
  """
  @spec json(Plug.Conn.t(), atom() | integer(), term()) :: Plug.Conn.t()
  def json(conn, status, payload) do
    conn = Plug.Conn.put_status(conn, status)
    assert_response(conn, payload)
    Phoenix.Controller.json(conn, payload)
  end

  @doc """
  Writes one already-serialized JSON body. In `:test`, the decoded body must satisfy the
  operation's compiled response schema before it is written; the bytes are never re-encoded
  so byte-budgeted envelopes stay exact.
  """
  @spec json_raw(Plug.Conn.t(), atom() | integer(), String.t()) :: Plug.Conn.t()
  def json_raw(conn, status, body) when is_binary(body) do
    conn = Plug.Conn.put_status(conn, status)
    assert_response(conn, Jason.decode!(body))

    conn
    |> Plug.Conn.put_resp_content_type("application/json")
    |> Plug.Conn.send_resp(conn.status, body)
  end

  @doc """
  Sends one catalogued error envelope. Errors are validated against the compiled
  `wire-error` schema, never against the operation's success schema.
  """
  @spec error_json(Plug.Conn.t(), atom() | integer(), map()) :: Plug.Conn.t()
  def error_json(conn, status, payload) do
    conn = Plug.Conn.put_status(conn, status)
    assert_error(payload)
    Phoenix.Controller.json(conn, payload)
  end

  if Mix.env() == :test do
    @doc "Eagerly builds and warms the compiled workroom reply validators for channel tests."
    @spec warm!() :: :ok
    def warm! do
      channel = Map.fetch!(channels(), "workroom:*")
      schemas = [get_in(channel, ["join", "reply"]) | Map.values(channel["inbound_replies"] || %{})]
      compiled = Contracts.schemas!()

      Enum.each(schemas, fn schema ->
        JSV.validate(%{}, Map.fetch!(compiled, schema), cast: false)
      end)

      :ok
    end
  else
    @spec warm!() :: :ok
    def warm!, do: :ok
  end

  @doc "Asserts a Channel join, error, or per-inbound reply against its compiled schema in `:test`."
  @spec assert_channel_reply!(String.t(), atom() | String.t(), term()) :: :ok
  def assert_channel_reply!(topic, kind, payload)

  if Mix.env() == :test do
    def assert_channel_reply!(topic, kind, payload) do
      case reply_schema(channel!(topic), kind) do
        nil ->
          :ok

        schema ->
          case validate_roundtrip(schema, payload) do
            :ok ->
              :ok

            {:error, :schema_invalid, detail} ->
              raise ResponseError,
                message: "channel #{topic} #{kind} reply violates #{schema}: #{detail}"
          end
      end
    end
  else
    def assert_channel_reply!(_topic, _kind, _payload), do: :ok
  end

  if Mix.env() == :test do
    defp assert_response(conn, payload) do
      operation = operation!(conn)
      declared = Map.get(operation, "responses", [])
      matched = Enum.find(declared, fn entry -> entry["status"] == conn.status end)

      if declared != [] and is_nil(matched) do
        allowed = Enum.map_join(declared, ", ", &to_string(&1["status"]))

        raise ResponseError,
          message:
            "#{operation["operation_id"]} returned undeclared HTTP status #{conn.status} " <>
              "(declared: #{allowed})"
      end

      schema = (matched && matched["schema"]) || get_in(operation, ["response", "schema"])

      if is_binary(schema) and body?(payload) do
        case validate_roundtrip(schema, payload) do
          :ok ->
            :ok

          {:error, :schema_invalid, detail} ->
            raise ResponseError,
              message:
                "#{operation["operation_id"]} response violates #{schema} " <>
                  "(status #{conn.status}): #{detail}"
        end
      end

      :ok
    end

    defp body?(nil), do: false
    defp body?(""), do: false
    defp body?(_payload), do: true

    defp assert_error(payload) do
      case validate_roundtrip("wire-error", payload) do
        :ok ->
          :ok

        {:error, :schema_invalid, detail} ->
          raise ResponseError, message: "error envelope violates wire-error: #{detail}"
      end
    end
  else
    defp assert_response(_conn, _payload), do: :ok
    defp assert_error(_payload), do: :ok
  end

  if Mix.env() == :test do
    defp reply_schema(channel, :join), do: get_in(channel, ["join", "reply"])
    defp reply_schema(channel, :error), do: reply_schema_by_event(channel, "error")
    defp reply_schema(channel, :ok), do: reply_schema_by_event(channel, "ok")
    defp reply_schema(channel, event) when is_binary(event) do
      Map.get(channel["inbound_replies"] || %{}, event)
    end

    defp reply_schema_by_event(channel, event) do
      Enum.find_value(channel["replies"], fn
        %{"event" => ^event, "schema" => schema} -> schema
        _entry -> nil
      end)
    end

    defp channel!(topic) do
      channel(topic) || raise ArgumentError, "undeclared channel topic #{inspect(topic)}"
    end

    defp validate_roundtrip(schema, payload) do
      payload
      |> Jason.encode!()
      |> Jason.decode!()
      |> then(&Contracts.validate(schema, &1, Settings.contracts_dir()))
    end
  end

  defp channel(topic) when is_binary(topic) do
    prefix = topic |> String.split(":", parts: 2) |> hd()
    Map.get(@channels, prefix <> ":*")
  end

  defp channel(_topic), do: nil

  defp join_or_event_schema(channel, "join"), do: {:ok, get_in(channel, ["join", "request"])}

  defp join_or_event_schema(channel, event) do
    case channel_event_schema(channel["topic"], event) do
      nil -> :error
      schema -> {:ok, schema}
    end
  end

  defp validate_payload(nil, _payload), do: :ok
  defp validate_payload(schema, payload), do: Contracts.validate(schema, payload, Settings.contracts_dir())

  defp check_protocol_version(payload) do
    case Map.get(payload, "protocol_version") do
      nil ->
        {:error, :protocol_version_mismatch, "missing"}

      version ->
        if version == @protocol_version, do: :ok, else: {:error, :protocol_version_mismatch, describe(version)}
    end
  end

  defp describe(version) when is_binary(version), do: version
  defp describe(_version), do: "invalid"

  defp decode_undeclared_body(""), do: {:ok, %{}}

  defp decode_undeclared_body(body) do
    with :ok <- RawJson.scan(body),
         {:ok, decoded} when is_map(decoded) <- Jason.decode(body),
         true <- map_size(decoded) == 0 do
      {:ok, %{}}
    else
      {:error, {code, message}} -> {:error, code, message}
      {:error, %Jason.DecodeError{} = error} -> {:error, :invalid_json, Exception.message(error)}
      {:ok, _decoded} -> {:error, :invalid_request, "operation does not accept a body"}
      _other -> {:error, :invalid_request, "operation does not accept a body"}
    end
  end

  defp match_operation(method, path_info) do
    case path_info do
      [first | _] -> find_operation(method, first, path_info)
      [] -> find_operation(method, "", path_info)
    end
  end

  defp find_operation(method, first, path_info) do
    @route_index
    |> Map.get({method, first}, [])
    |> Enum.find_value(fn {_method, segments, operation} ->
      if segments_match?(segments, path_info), do: operation
    end)
    |> case do
      nil -> :error
      operation -> {:ok, operation}
    end
  end

  defp segments_match?([], []), do: true

  defp segments_match?([{:param, name} | rest], [_value | rest_path]) when is_binary(name),
    do: segments_match?(rest, rest_path)

  defp segments_match?([literal | rest], [literal | rest_path]) when is_binary(literal),
    do: segments_match?(rest, rest_path)

  defp segments_match?(_template, _path), do: false

  @doc "Classifies a raw scan or schema rejection as the compiled malformed-body wire error."
  @spec malformed_code(atom()) :: atom()
  def malformed_code(code) when code in @raw_scan_errors, do: :malformed_wire_json
  def malformed_code(:schema_invalid), do: :malformed_wire_json
  def malformed_code(code), do: code
end
