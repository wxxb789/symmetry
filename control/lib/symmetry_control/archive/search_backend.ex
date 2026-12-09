defmodule SymmetryControl.Archive.SearchBackend do
  @moduledoc """
  Phase 1 search seam. `PostgresFtsBackend` is the only implementation and the
  reserved `pg_trgm`/`pgvector` seams plug in behind this behaviour without
  changing MCP or HTTP signatures.
  """

  @type scope :: %{team_id: binary(), project_ids: [binary()], user_id: binary()}

  @callback search_turns(scope(), map()) :: {:ok, [map()]}
  @callback search_sessions(scope(), map()) :: {:ok, [map()]}
  @callback search_memories(scope(), map()) :: {:ok, [map()]}
  @callback get_turn(scope(), map()) :: {:ok, map()} | {:error, :not_found | :quarantined | :invalid}
  @callback scan_turns(scope(), map()) :: {:ok, [map()]} | {:error, :invalid | :not_found}
  @callback sketch(scope(), map()) :: {:ok, map()} | {:error, :not_found}
  @callback room_turns(scope(), map()) :: {:ok, [map()]} | {:error, :not_found}

  def impl, do: Application.get_env(:symmetry_control, :archive_search_backend, SymmetryControl.Archive.PostgresFts)
end
