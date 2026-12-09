defmodule SymmetryControl.Archive.Recall do
  @moduledoc """
  Bounded, provenance-linked recall used by both the MCP surface and the
  archive search HTTP endpoint.

  - Enforces negative trust-class checks at the Recall boundary (rejecting
    isolated automation `run_token` credentials).
  - Validates tool arguments against each tool's schema BEFORE hitting the DB
    so malformed inputs return clean JSON-RPC `-32602` / `400` errors.
  - Budgets the FULL encoded payload (including MCP envelope overhead) under
    each tool's hard UTF-8 byte ceiling.
  - `symmetry_get_turn` dynamically truncates turn content to fit WITH metadata
    inside the cap (never dropping the entire turn) and requires explicit
    `incarnation_seq` on coordinate selectors.
  - Emits continuation cursors whenever SQL hit its limit OR byte trimming
    dropped rows, with exact `prior_offset + consumed_rows` and independent
    stream offsets (`m:<offset>,t:<offset>`) for `symmetry_recall`.
  """

  alias SymmetryControl.Accounts
  alias SymmetryControl.Archive.Bounds
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.SearchBackend

  @recall_bytes 3_072
  @sessions_bytes 4_096
  @turns_bytes 3_072
  @memories_bytes 3_072
  @turn_bytes 16_384
  @sketch_bytes 2_048
  @scan_bytes 3_072
  @room_bytes 12_288

  # Reserve envelope bytes for MCP JSON-RPC wrapper so full wire response stays <= cap.
  @mcp_envelope_reserve 256

  @uuid_pattern "^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"
  @max_pg_int 2_147_483_647
  @roles ~w(user assistant tool_call tool_result compaction)
  @harnesses ~w(claude codex omp pi omo opencode dsh antigravity)
  @outcomes ~w(active succeeded failed aborted unknown)

  @session_filter_schema %{
    "query" => %{"type" => "string", "minLength" => 1, "maxLength" => 512},
    "project_id" => %{"type" => "string", "pattern" => @uuid_pattern},
    "repository_slug" => %{"type" => "string", "minLength" => 1, "maxLength" => 256},
    "file_path" => %{"type" => "string", "minLength" => 1, "maxLength" => 512},
    "author" => %{"type" => "string", "pattern" => @uuid_pattern},
    "harness" => %{"type" => "string", "enum" => @harnesses},
    "branch" => %{"type" => "string", "minLength" => 1, "maxLength" => 255},
    "outcome" => %{"type" => "string", "enum" => @outcomes},
    "since" => %{"type" => "string"},
    "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20},
    "cursor" => %{"type" => "string", "maxLength" => 64}
  }

  @tool_defs [
    %{
      "name" => "symmetry_recall",
      "description" => "Bounded team memory + archived turn recall with provenance.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["query"],
        "properties" => %{
          "query" => %{"type" => "string", "minLength" => 1, "maxLength" => 512},
          "project_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "repository_slug" => %{"type" => "string", "minLength" => 1, "maxLength" => 256},
          "file_path" => %{"type" => "string", "minLength" => 1, "maxLength" => 512},
          "author" => %{"type" => "string", "pattern" => @uuid_pattern},
          "harness" => %{"type" => "string", "enum" => @harnesses},
          "since" => %{"type" => "string"},
          "include_memory" => %{"type" => "boolean"},
          "cursor" => %{"type" => "string", "maxLength" => 64},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20}
        }
      }
    },
    %{
      "name" => "symmetry_search_sessions",
      "description" => "Search archived sessions by native full-text query.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_search_turns",
      "description" => "Search archived turns, returning plain snippets with match spans.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_search_memories",
      "description" => "Search project memory notes and revisions.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_get_turn",
      "description" => "Fetch scrubbed non-quarantined turns by immutable id or explicit coordinates.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "properties" => %{
          "turn_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "session_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "turn_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "from_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "to_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 5},
          "max_bytes" => %{"type" => "integer", "minimum" => 256, "maximum" => @turn_bytes}
        }
      }
    },
    %{
      "name" => "symmetry_sketch",
      "description" => "Session metadata and a paginated one-line outline of non-quarantined turns.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["session_id"],
        "properties" => %{
          "session_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "cursor" => %{"type" => "string", "maxLength" => 64}
        }
      }
    },
    %{
      "name" => "symmetry_scan",
      "description" => "Bounded keyword or linear RE2-subset scan over a session's turns.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["session_id", "keyword_or_re2"],
        "properties" => %{
          "session_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "keyword_or_re2" => %{"type" => "string", "minLength" => 1, "maxLength" => 256},
          "role_filter" => %{
            "oneOf" => [
              %{"type" => "string", "enum" => @roles},
              %{"type" => "array", "items" => %{"type" => "string", "enum" => @roles}, "maxItems" => 5}
            ]
          },
          "from_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "to_seq" => %{"type" => "integer", "minimum" => 1, "maximum" => @max_pg_int},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20},
          "cursor" => %{"type" => "string", "maxLength" => 64}
        }
      }
    },
    %{
      "name" => "symmetry_get_room_turns",
      "description" => "Durable non-quarantined room events linked to archived turns.",
      "inputSchema" => %{
        "type" => "object",
        "additionalProperties" => false,
        "required" => ["workroom_id", "from_seq", "to_seq"],
        "properties" => %{
          "workroom_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "project_id" => %{"type" => "string", "pattern" => @uuid_pattern},
          "from_seq" => %{"type" => "integer", "minimum" => 0, "maximum" => @max_pg_int},
          "to_seq" => %{"type" => "integer", "minimum" => 0, "maximum" => @max_pg_int},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20},
          "cursor" => %{"type" => "string", "maxLength" => 64}
        }
      }
    }
  ]

  @spec tools() :: [map()]
  def tools, do: @tool_defs

  @spec validate_arguments(String.t(), term()) :: :ok | {:error, %{code: String.t(), message: String.t(), status: atom()}}
  def validate_arguments(name, args) when is_map(args) do
    case Enum.find(@tool_defs, &(&1["name"] == name)) do
      nil ->
        error(:not_found, "unknown_tool", "unknown tool")

      tool_def ->
        resolved = resolve_tool_schema(name, tool_def["inputSchema"])

        case ExJsonSchema.Validator.validate(resolved, args) do
          :ok ->
            validate_tool_semantics(name, args)

          {:error, errors} ->
            detail =
              errors
              |> Enum.take(3)
              |> Enum.map_join("; ", fn {msg, path} -> "#{path}: #{msg}" end)

            error(:bad_request, "invalid_params", "invalid arguments: #{detail}")
        end
    end
  end

  def validate_arguments(_name, _args), do: error(:bad_request, "invalid_params", "arguments must be an object")

  @spec execute(term(), String.t(), map()) ::
          {:ok, map()} | {:error, %{code: String.t(), message: String.t(), status: atom()}}
  def execute(credential, name, args) when is_map(args) do
    with :ok <- check_trust_class(credential),
         :ok <- validate_arguments(name, args),
         {:ok, scope} <- scope(credential, args) do
      dispatch(scope, name, args)
    end
  end

  def execute(_credential, _name, _args), do: error(:bad_request, "invalid_params", "arguments must be an object")

  @spec search(term(), String.t(), map()) :: {:ok, map()} | {:error, map()}
  def search(credential, scope_name, args) do
    tool =
      case scope_name do
        "sessions" -> "symmetry_search_sessions"
        "memories" -> "symmetry_search_memories"
        "recall" -> "symmetry_recall"
        _ -> "symmetry_search_turns"
      end

    cleaned = Map.drop(args, ["schema_version", "scope"])
    execute(credential, tool, cleaned)
  end

  @spec wire_limit(String.t()) :: pos_integer()
  def wire_limit("symmetry_recall"), do: @recall_bytes
  def wire_limit("symmetry_search_sessions"), do: @sessions_bytes
  def wire_limit("symmetry_search_turns"), do: @turns_bytes
  def wire_limit("symmetry_search_memories"), do: @memories_bytes
  def wire_limit("symmetry_get_turn"), do: @turn_bytes
  def wire_limit("symmetry_sketch"), do: @sketch_bytes
  def wire_limit("symmetry_scan"), do: @scan_bytes
  def wire_limit("symmetry_get_room_turns"), do: @room_bytes
  def wire_limit(_), do: @recall_bytes

  defp check_trust_class(credential) do
    if Accounts.recall_allowed?(credential) do
      :ok
    else
      error(:forbidden, "unauthorized_credential_class", "isolated automation runs cannot access team Recall")
    end
  end

  defp validate_tool_semantics("symmetry_get_turn", args) do
    has_turn_id = is_binary(args["turn_id"]) and args["turn_id"] != ""

    has_coord =
      is_binary(args["session_id"]) and is_integer(args["incarnation_seq"]) and
        (is_integer(args["turn_seq"]) or is_integer(args["from_seq"]))

    cond do
      has_turn_id ->
        :ok

      has_coord and is_integer(args["from_seq"]) and is_integer(args["to_seq"]) and args["to_seq"] < args["from_seq"] ->
        error(:bad_request, "invalid_params", "to_seq must be >= from_seq")

      has_coord ->
        :ok

      true ->
        error(
          :bad_request,
          "invalid_params",
          "provide turn_id or explicit (session_id, incarnation_seq, turn_seq|from_seq)"
        )
    end
  end

  defp validate_tool_semantics("symmetry_get_room_turns", args) do
    if args["to_seq"] < args["from_seq"] do
      error(:bad_request, "invalid_params", "to_seq must be >= from_seq")
    else
      :ok
    end
  end

  defp validate_tool_semantics("symmetry_scan", args) do
    if is_integer(args["from_seq"]) and is_integer(args["to_seq"]) and args["to_seq"] < args["from_seq"] do
      error(:bad_request, "invalid_params", "to_seq must be >= from_seq")
    else
      :ok
    end
  end

  defp validate_tool_semantics(_name, _args), do: :ok

  defp resolve_tool_schema(name, schema) do
    cache_key = {__MODULE__, :tool_schema, name}

    case :persistent_term.get(cache_key, nil) do
      nil ->
        resolved = ExJsonSchema.Schema.resolve(schema)
        :persistent_term.put(cache_key, resolved)
        resolved

      resolved ->
        resolved
    end
  end

  defp scope(credential, args) do
    case Scope.team_id(credential) do
      {:ok, team_id} ->
        project_ids = Scope.project_ids(team_id)

        cond do
          project_ids == [] ->
            error(:forbidden, "no_project_scope", "credential has no project scope")

          is_binary(args["project_id"]) and args["project_id"] != "" ->
            if args["project_id"] in project_ids do
              {:ok, %{team_id: team_id, project_ids: [args["project_id"]], user_id: credential.user_id}}
            else
              error(:not_found, "project_not_found", "project is outside credential scope")
            end

          true ->
            {:ok, %{team_id: team_id, project_ids: project_ids, user_id: credential.user_id}}
        end

      _ ->
        error(:forbidden, "no_team_scope", "credential has no team scope")
    end
  end

  defp dispatch(scope, "symmetry_recall", args), do: recall(scope, args)
  defp dispatch(scope, "symmetry_search_sessions", args), do: search_sessions(scope, args)
  defp dispatch(scope, "symmetry_search_turns", args), do: search_turns(scope, args)
  defp dispatch(scope, "symmetry_search_memories", args), do: search_memories(scope, args)
  defp dispatch(scope, "symmetry_get_turn", args), do: get_turn(scope, args)
  defp dispatch(scope, "symmetry_sketch", args), do: sketch(scope, args)
  defp dispatch(scope, "symmetry_scan", args), do: scan(scope, args)
  defp dispatch(scope, "symmetry_get_room_turns", args), do: room_turns(scope, args)
  defp dispatch(_scope, _name, _args), do: error(:not_found, "unknown_tool", "unknown tool")

  defp recall(scope, args) do
    limit = clamp(args["limit"], 10)
    {mem_offset, turn_offset} = parse_recall_cursor(args["cursor"])
    params = normalize(args, limit)
    backend = SearchBackend.impl()

    {:ok, mem_page} = memory_hits(backend, scope, Map.put(params, "cursor", Integer.to_string(mem_offset)), args)

    {:ok, turn_page} =
      backend.search_turns(scope, params |> Map.put("limit", limit) |> Map.put("cursor", Integer.to_string(turn_offset)))

    budget = @recall_bytes - @mcp_envelope_reserve

    {memories, turns, trimmed?} =
      fit_recall(mem_page.rows, turn_page.rows, budget)

    mem_more? = mem_page.has_more or length(memories) < length(mem_page.rows)
    turn_more? = turn_page.has_more or length(turns) < length(turn_page.rows)
    truncated = trimmed? or mem_more? or turn_more?

    next_cursor =
      if truncated do
        next_mem = mem_offset + length(memories)
        next_turn = turn_offset + length(turns)
        "m:#{next_mem},t:#{next_turn}"
      end

    {:ok,
     %{
       "memories" => memories,
       "turns" => turns,
       "truncated" => truncated,
       "next_cursor" => next_cursor
     }}
  end

  defp memory_hits(_backend, _scope, _params, %{"include_memory" => false}) do
    {:ok, %{rows: [], has_more: false, offset: 0}}
  end

  defp memory_hits(backend, scope, params, _args) do
    backend.search_memories(scope, Map.put(params, "limit", 5))
  end

  defp search_sessions(scope, args) do
    bounded_search(scope, args, :search_sessions, "sessions", @sessions_bytes)
  end

  defp search_turns(scope, args) do
    bounded_search(scope, args, :search_turns, "turns", @turns_bytes)
  end

  defp search_memories(scope, args) do
    bounded_search(scope, args, :search_memories, "memories", @memories_bytes)
  end

  defp bounded_search(scope, args, callback, key, max_bytes) do
    params = normalize(args, 20)

    with {:ok, page} <- apply(SearchBackend.impl(), callback, [scope, params]) do
      budget = max_bytes - @mcp_envelope_reserve
      {kept, trimmed?} = Bounds.fit(page.rows, budget)
      truncated = trimmed? or page.has_more
      next_cursor = if truncated, do: Integer.to_string(page.offset + length(kept))

      {:ok,
       %{
         "scope" => key,
         key => kept,
         "truncated" => truncated,
         "next_cursor" => next_cursor
       }}
    end
  end

  defp get_turn(scope, args) do
    params = normalize_turn_args(args)
    requested_max = min(args["max_bytes"] || @turn_bytes, @turn_bytes)
    budget = max(requested_max - @mcp_envelope_reserve, 256)

    case SearchBackend.impl().get_turn(scope, params) do
      {:ok, turns} ->
        {fitted, truncated} = fit_turns_with_dynamic_truncation(turns, budget)
        {:ok, %{"turns" => fitted, "truncated" => truncated}}

      {:error, :quarantined} ->
        error(:not_found, "turn_quarantined", "turn is quarantined")

      {:error, :not_found} ->
        error(:not_found, "turn_not_found", "turn not found")

      {:error, :invalid} ->
        error(:bad_request, "invalid_params", "provide turn_id or explicit (session_id, incarnation_seq, turn_seq)")
    end
  end

  defp fit_turns_with_dynamic_truncation(turns, max_bytes) do
    {kept, _used, truncated?} =
      Enum.reduce_while(turns, {[], 0, false}, fn turn, {acc, used, trunc_acc} ->
        remaining = max_bytes - used

        if remaining <= 0 do
          {:halt, {acc, used, true}}
        else
          {fitted_turn, turn_truncated?} = fit_single_turn(turn, remaining)
          size = fitted_turn |> Jason.encode!() |> byte_size()

          cond do
            used + size <= max_bytes ->
              {:cont, {[fitted_turn | acc], used + size, trunc_acc or turn_truncated?}}

            acc == [] ->
              # Never drop the sole requested turn: keep coordinates & bounded empty content if tiny budget.
              minimal =
                fitted_turn
                |> Map.put("content_text", "")
                |> Map.put("structured_payload", nil)
                |> Map.put("files_touched", [])
                |> Map.put("truncated", true)

              {:halt, {[minimal], used + encoded_size(minimal), true}}

            true ->
              {:halt, {acc, used, true}}
          end
        end
      end)

    {Enum.reverse(kept), truncated?}
  end

  defp fit_single_turn(turn, budget) do
    full_size = encoded_size(turn)

    if full_size <= budget do
      {turn, turn["truncated"] == true}
    else
      # Compute overhead of the turn metadata with empty content_text, then fill remaining bytes.
      base_turn =
        turn
        |> Map.put("content_text", "")
        |> Map.put("truncated", true)

      base_turn =
        if encoded_size(base_turn) > budget do
          Map.put(base_turn, "structured_payload", nil)
        else
          base_turn
        end

      overhead = encoded_size(base_turn)
      # Account for JSON escaping margin when trimming content_text.
      avail = max(budget - overhead - 16, 0)
      content = turn["content_text"] || ""
      {trimmed, _cut?, _total} = trim_json_encoded(content, avail)

      fitted =
        base_turn
        |> Map.put("content_text", trimmed)
        |> Map.put("truncated", true)

      {fitted, true}
    end
  end

  defp trim_json_encoded(text, max_encoded_bytes) when max_encoded_bytes <= 0 do
    {"", byte_size(text) > 0, byte_size(text)}
  end

  defp trim_json_encoded(text, max_encoded_bytes) do
    {candidate, truncated?, total} = Bounds.truncate_text(text, max_encoded_bytes)
    encoded_len = byte_size(Jason.encode!(candidate)) - 2

    if encoded_len <= max_encoded_bytes do
      {candidate, truncated?, total}
    else
      # Shrink proportionally if JSON escaping expanded bytes.
      next_limit = max(div(byte_size(candidate) * max_encoded_bytes, max(encoded_len, 1)) - 4, 0)
      trim_json_encoded(candidate, next_limit)
    end
  end

  defp sketch(scope, args) do
    case SearchBackend.impl().sketch(scope, normalize(args, 1)) do
      {:ok, %{sketch: sketch_map, has_more: has_more, offset: offset}} ->
        budget = @sketch_bytes - @mcp_envelope_reserve
        {kept, trimmed?, consumed_outline} = fit_sketch(sketch_map, budget)
        truncated = trimmed? or has_more
        next_cursor = if truncated, do: Integer.to_string(offset + consumed_outline)

        {:ok,
         kept
         |> Map.put("truncated", truncated)
         |> Map.put("next_cursor", next_cursor)}

      {:error, :not_found} ->
        error(:not_found, "session_not_found", "session not found")
    end
  end

  defp fit_sketch(sketch_map, max_bytes) do
    outline = sketch_map["outline"] || []
    base = Map.put(sketch_map, "outline", [])
    base_size = encoded_size(base)

    {base, base_trimmed?} =
      if base_size > max_bytes do
        {Map.put(base, "files_touched", []), true}
      else
        {base, false}
      end

    remaining = max(max_bytes - encoded_size(base) - 64, 0)
    {kept_outline, outline_trimmed?} = Bounds.fit(outline, remaining)

    {Map.put(base, "outline", kept_outline), base_trimmed? or outline_trimmed?, length(kept_outline)}
  end

  defp scan(scope, args) do
    case SearchBackend.impl().scan_turns(scope, normalize(args, 20)) do
      {:ok, page} ->
        budget = @scan_bytes - @mcp_envelope_reserve
        {kept, trimmed?} = Bounds.fit(page.rows, budget)
        truncated = trimmed? or page.has_more
        next_cursor = if truncated, do: Integer.to_string(page.offset + length(kept))
        {:ok, %{"turns" => kept, "truncated" => truncated, "next_cursor" => next_cursor}}

      {:error, :not_found} ->
        error(:not_found, "session_not_found", "session not found")

      {:error, _} ->
        error(:bad_request, "invalid_params", "keyword_or_re2 is not a bounded linear expression")
    end
  end

  defp room_turns(scope, args) do
    case SearchBackend.impl().room_turns(scope, normalize(args, 20)) do
      {:ok, page} ->
        budget = @room_bytes - @mcp_envelope_reserve
        {kept, trimmed?} = Bounds.fit(page.rows, budget)
        truncated = trimmed? or page.has_more
        next_cursor = if truncated, do: Integer.to_string(page.offset + length(kept))
        {:ok, %{"events" => kept, "truncated" => truncated, "next_cursor" => next_cursor}}

      {:error, :not_found} ->
        error(:not_found, "workroom_not_found", "workroom not found")

      {:error, _} ->
        error(:bad_request, "invalid_params", "from_seq/to_seq are required")
    end
  end

  # --- bounds ------------------------------------------------------------

  defp fit_recall(memories, turns, max_bytes) do
    # Interleave/budget memories first (up to half budget) then turns, keeping
    # total encoded size strictly within max_bytes.
    {kept_mem, used_mem, mem_trimmed?} = fit_list(memories, div(max_bytes, 2))
    {kept_turns, _used_turns, turns_trimmed?} = fit_list(turns, max_bytes - used_mem)
    {kept_mem, kept_turns, mem_trimmed? or turns_trimmed?}
  end

  defp fit_list(entries, max_bytes) do
    {kept, used, trimmed?} =
      Enum.reduce_while(entries, {[], 0, false}, fn entry, {acc, used, false} ->
        size = encoded_size(entry) + 1

        if used + size > max_bytes do
          {:halt, {acc, used, true}}
        else
          {:cont, {[entry | acc], used + size, false}}
        end
      end)

    {Enum.reverse(kept), used, trimmed?}
  end

  defp parse_recall_cursor(nil), do: {0, 0}

  defp parse_recall_cursor(cursor) when is_binary(cursor) do
    case Regex.run(~r/^m:(\d+),t:(\d+)$/, cursor) do
      [_, m, t] ->
        {String.to_integer(m), String.to_integer(t)}

      _ ->
        case Integer.parse(cursor) do
          {n, ""} when n >= 0 -> {0, n}
          _ -> {0, 0}
        end
    end
  end

  defp parse_recall_cursor(_), do: {0, 0}

  defp encoded_size(term), do: term |> Jason.encode!() |> byte_size()

  # --- params ------------------------------------------------------------

  defp normalize(args, limit) do
    args
    |> Map.put("limit", clamp(args["limit"], limit))
    |> Map.put("query", args["query"] || args["q"] || "")
    |> intify(["incarnation_seq", "turn_seq", "from_seq", "to_seq", "max_bytes", "limit"])
  end

  defp normalize_turn_args(args) do
    args
    |> intify(["incarnation_seq", "turn_seq", "from_seq", "to_seq", "max_bytes", "limit"])
    |> Map.put("limit", min(clamp(args["limit"], 5), 5))
  end

  defp intify(args, keys) do
    Enum.reduce(keys, args, fn key, acc ->
      case acc[key] do
        value when is_binary(value) ->
          case Integer.parse(value) do
            {int, ""} -> Map.put(acc, key, int)
            _ -> acc
          end

        _ ->
          acc
      end
    end)
  end

  defp clamp(nil, default), do: default
  defp clamp(value, _default) when not is_integer(value), do: 10
  defp clamp(value, default) when value < 1, do: default
  defp clamp(value, _default), do: min(value, 20)

  defp error(status, code, message), do: {:error, %{status: status, code: code, message: message}}
end
