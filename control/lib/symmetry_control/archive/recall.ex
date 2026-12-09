defmodule SymmetryControl.Archive.Recall do
  @moduledoc """
  Bounded, provenance-linked recall used by both the MCP surface and the
  archive search HTTP endpoint.

  Every tool returns plain data under a hard UTF-8 byte ceiling, strips any
  quarantined or imported-seed turn, and reports `next_cursor` only when the
  ceiling actually dropped entries.
  """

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

  @session_filter_schema %{
    "query" => %{"type" => "string", "maxLength" => 512},
    "project_id" => %{"type" => "string"},
    "repository_slug" => %{"type" => "string"},
    "file_path" => %{"type" => "string"},
    "author" => %{"type" => "string"},
    "harness" => %{"type" => "string"},
    "branch" => %{"type" => "string"},
    "outcome" => %{"type" => "string"},
    "since" => %{"type" => "string"},
    "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20},
    "cursor" => %{"type" => "string"}
  }

  @tool_defs [
    %{
      "name" => "symmetry_recall",
      "description" => "Bounded team memory + archived turn recall with provenance.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["query"],
        "properties" => %{
          "query" => %{"type" => "string", "maxLength" => 512},
          "project_id" => %{"type" => "string"},
          "repository_slug" => %{"type" => "string"},
          "file_path" => %{"type" => "string"},
          "author" => %{"type" => "string"},
          "harness" => %{"type" => "string"},
          "since" => %{"type" => "string"},
          "include_memory" => %{"type" => "boolean"},
          "cursor" => %{"type" => "string"},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20}
        }
      }
    },
    %{
      "name" => "symmetry_search_sessions",
      "description" => "Search archived sessions by native full-text query.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_search_turns",
      "description" => "Search archived turns, returning plain snippets with match spans.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_search_memories",
      "description" => "Search project memory notes and revisions.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["query"],
        "properties" => @session_filter_schema
      }
    },
    %{
      "name" => "symmetry_get_turn",
      "description" => "Fetch scrubbed non-quarantined turns by immutable id or coordinates.",
      "inputSchema" => %{
        "type" => "object",
        "properties" => %{
          "turn_id" => %{"type" => "string"},
          "session_id" => %{"type" => "string"},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1},
          "turn_seq" => %{"type" => "integer", "minimum" => 1},
          "from_seq" => %{"type" => "integer", "minimum" => 1},
          "to_seq" => %{"type" => "integer", "minimum" => 1},
          "max_bytes" => %{"type" => "integer", "minimum" => 1, "maximum" => 16_384}
        }
      }
    },
    %{
      "name" => "symmetry_sketch",
      "description" => "Session metadata and a paginated one-line outline of non-quarantined turns.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["session_id"],
        "properties" => %{
          "session_id" => %{"type" => "string"},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1}
        }
      }
    },
    %{
      "name" => "symmetry_scan",
      "description" => "Bounded keyword or RE2-style scan over a session's turns.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["session_id", "keyword_or_re2"],
        "properties" => %{
          "session_id" => %{"type" => "string"},
          "incarnation_seq" => %{"type" => "integer", "minimum" => 1},
          "keyword_or_re2" => %{"type" => "string"},
          "from_seq" => %{"type" => "integer", "minimum" => 1},
          "to_seq" => %{"type" => "integer", "minimum" => 1},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20}
        }
      }
    },
    %{
      "name" => "symmetry_get_room_turns",
      "description" => "Durable non-quarantined room events linked to archived turns.",
      "inputSchema" => %{
        "type" => "object",
        "required" => ["workroom_id", "from_seq", "to_seq"],
        "properties" => %{
          "workroom_id" => %{"type" => "string"},
          "from_seq" => %{"type" => "integer"},
          "to_seq" => %{"type" => "integer"},
          "limit" => %{"type" => "integer", "minimum" => 1, "maximum" => 20}
        }
      }
    }
  ]

  @spec tools() :: [map()]
  def tools, do: @tool_defs

  @spec execute(term(), String.t(), map()) ::
          {:ok, map()} | {:error, %{code: String.t(), message: String.t(), status: atom()}}
  def execute(credential, name, args) when is_map(args) do
    with {:ok, scope} <- scope(credential, args) do
      dispatch(scope, name, args)
    end
  end

  def execute(_credential, _name, _args), do: error(:bad_request, "invalid_arguments", "arguments must be an object")

  @spec search(term(), String.t(), map()) :: {:ok, map()} | {:error, map()}
  def search(credential, scope_name, args) do
    tool =
      case scope_name do
        "sessions" -> "symmetry_search_sessions"
        "memories" -> "symmetry_search_memories"
        "recall" -> "symmetry_recall"
        _ -> "symmetry_search_turns"
      end

    execute(credential, tool, args)
  end

  defp scope(credential, args) do
    case Scope.team_id(credential) do
      {:ok, team_id} ->
        project_ids = Scope.project_ids(team_id)

        cond do
          project_ids == [] ->
            {:error, error(:forbidden, "no_project_scope", "credential has no project scope")}

          is_binary(args["project_id"]) and args["project_id"] != "" ->
            if args["project_id"] in project_ids do
              {:ok, %{team_id: team_id, project_ids: [args["project_id"]], user_id: credential.user_id}}
            else
              {:error, error(:not_found, "project_not_found", "project is outside credential scope")}
            end

          true ->
            {:ok, %{team_id: team_id, project_ids: project_ids, user_id: credential.user_id}}
        end

      _ ->
        {:error, error(:forbidden, "no_team_scope", "credential has no team scope")}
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
    params = normalize(args, limit)
    backend = SearchBackend.impl()

    with {:ok, memories} <- memory_hits(backend, scope, params, args) do
      {:ok, turns} = backend.search_turns(scope, %{params | "limit" => limit})
      {:ok, {memories, turns, truncated}} = fit_recall(memories, turns, @recall_bytes - 256)

      {:ok,
       %{"memories" => memories, "turns" => turns, "truncated" => truncated, "next_cursor" => cursor(truncated, limit)}}
    end
  end

  defp memory_hits(_backend, _scope, _params, %{"include_memory" => false}), do: {:ok, []}

  defp memory_hits(backend, scope, params, _args) do
    {:ok, memories} = backend.search_memories(scope, %{params | "limit" => 5})
    {:ok, memories}
  end

  defp search_sessions(scope, args) do
    with {:ok, rows} <- SearchBackend.impl().search_sessions(scope, normalize(args, 20)) do
      {kept, truncated} = Bounds.fit(rows, @sessions_bytes - 128)

      {:ok,
       %{
         "scope" => "sessions",
         "sessions" => kept,
         "truncated" => truncated,
         "next_cursor" => cursor(truncated, length(kept))
       }}
    end
  end

  defp search_turns(scope, args) do
    with {:ok, rows} <- SearchBackend.impl().search_turns(scope, normalize(args, 20)) do
      {kept, truncated} = Bounds.fit(rows, @turns_bytes - 128)

      {:ok,
       %{"scope" => "turns", "turns" => kept, "truncated" => truncated, "next_cursor" => cursor(truncated, length(kept))}}
    end
  end

  defp search_memories(scope, args) do
    with {:ok, rows} <- SearchBackend.impl().search_memories(scope, normalize(args, 20)) do
      {kept, truncated} = Bounds.fit(rows, @memories_bytes - 128)

      {:ok,
       %{
         "scope" => "memories",
         "memories" => kept,
         "truncated" => truncated,
         "next_cursor" => cursor(truncated, length(kept))
       }}
    end
  end

  defp get_turn(scope, args) do
    params = normalize_turn_args(args)

    case SearchBackend.impl().get_turn(scope, params) do
      {:ok, turns} ->
        {kept, truncated} = Bounds.fit(turns, min(args["max_bytes"] || @turn_bytes, @turn_bytes) - 128)
        {:ok, %{"turns" => kept, "truncated" => truncated}}

      {:error, :quarantined} ->
        error(:not_found, "turn_quarantined", "turn is quarantined")

      {:error, :not_found} ->
        error(:not_found, "turn_not_found", "turn not found")

      {:error, :invalid} ->
        error(:bad_request, "invalid_turn_selector", "provide turn_id or explicit coordinates")
    end
  end

  defp sketch(scope, args) do
    case SearchBackend.impl().sketch(scope, normalize(args, 1)) do
      {:ok, sketch} ->
        {kept, truncated} = fit_map(sketch, @sketch_bytes)
        {:ok, Map.put(kept, "truncated", truncated)}

      {:error, :not_found} ->
        error(:not_found, "session_not_found", "session not found")
    end
  end

  defp scan(scope, args) do
    case SearchBackend.impl().scan_turns(scope, normalize(args, 20)) do
      {:ok, rows} ->
        {kept, truncated} = Bounds.fit(rows, @scan_bytes - 128)
        {:ok, %{"turns" => kept, "truncated" => truncated}}

      {:error, :not_found} ->
        error(:not_found, "session_not_found", "session not found")

      {:error, _} ->
        error(:bad_request, "invalid_scan", "keyword_or_re2 is not a bounded expression")
    end
  end

  defp room_turns(scope, args) do
    case SearchBackend.impl().room_turns(scope, normalize(args, 20)) do
      {:ok, rows} ->
        {kept, truncated} = Bounds.fit(rows, @room_bytes - 128)
        {:ok, %{"events" => kept, "truncated" => truncated}}

      {:error, :not_found} ->
        error(:not_found, "workroom_not_found", "workroom not found")

      {:error, _} ->
        error(:bad_request, "invalid_room_range", "from_seq/to_seq are required")
    end
  end

  # --- bounds ------------------------------------------------------------

  defp fit_recall(memories, turns, max_bytes) do
    {memories, turns, _used, truncated} =
      Enum.reduce(Enum.map(memories, &{:memory, &1}) ++ Enum.map(turns, &{:turn, &1}), {[], [], 0, false}, fn
        _entry, {memories, turns, used, true} = acc ->
          _ = {memories, turns, used}
          acc

        {kind, entry}, {memories, turns, used, false} ->
          size = entry |> Jason.encode!() |> byte_size()

          if used + size > max_bytes do
            {memories, turns, used, true}
          else
            case kind do
              :memory -> {[entry | memories], turns, used + size, false}
              :turn -> {memories, [entry | turns], used + size, false}
            end
          end
      end)

    {:ok, {Enum.reverse(memories), Enum.reverse(turns), truncated}}
  end

  defp fit_map(map, max_bytes) do
    # Drop the largest optional member first (outline, then files) until the
    # encoded map fits; metadata itself is always small.
    ["outline", "files_touched"]
    |> Enum.reduce_while({map, false}, fn key, {current, _} ->
      if encoded_size(current) <= max_bytes do
        {:halt, {current, false}}
      else
        {:cont, {Map.delete(current, key), true}}
      end
    end)
    |> then(fn {current, truncated?} ->
      if encoded_size(current) <= max_bytes, do: {current, truncated?}, else: {%{}, true}
    end)
  end

  defp encoded_size(map), do: map |> Jason.encode!() |> byte_size()

  defp cursor(false, _consumed), do: nil
  defp cursor(true, consumed), do: Integer.to_string(consumed)

  # --- params ------------------------------------------------------------

  defp normalize(args, limit) do
    args
    |> Map.put("limit", clamp(args["limit"], limit))
    |> Map.put("query", args["query"] || args["q"] || "")
    |> intify(["incarnation_seq", "turn_seq", "from_seq", "to_seq", "max_bytes", "limit", "from_seq", "to_seq"])
  end

  defp normalize_turn_args(args) do
    args
    |> intify(["incarnation_seq", "turn_seq", "from_seq", "to_seq", "max_bytes", "limit"])
    |> Map.put("limit", clamp(args["limit"], 5))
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
