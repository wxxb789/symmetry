defmodule SymmetryControl.Archive.SearchBackend do
  @moduledoc """
  Phase 1 search seam. `PostgresFtsBackend` is the only implementation and the
  reserved `pg_trgm`/`pgvector` seams plug in behind this behaviour without
  changing MCP or HTTP signatures.
  """

  @type scope :: %{team_id: binary(), project_ids: [binary()], user_id: binary()}
  @type page :: %{rows: [map()], has_more: boolean(), offset: non_neg_integer()}

  @callback search_turns(scope(), map()) :: {:ok, page()} | {:error, :invalid_cursor}
  @callback search_sessions(scope(), map()) :: {:ok, page()} | {:error, :invalid_cursor}
  @callback search_memories(scope(), map()) :: {:ok, page()} | {:error, :invalid_cursor}
  @callback get_turn(scope(), map()) :: {:ok, [map()]} | {:error, :not_found | :quarantined | :invalid}
  @callback scan_turns(scope(), map()) ::
              {:ok, page()} | {:error, :invalid | :invalid_cursor | :not_found | :scan_timeout}
  @callback sketch(scope(), map()) ::
              {:ok, %{sketch: map(), has_more: boolean(), offset: non_neg_integer()}}
              | {:error, :not_found | :invalid_cursor}
  @callback room_turns(scope(), map()) :: {:ok, page()} | {:error, :invalid | :invalid_cursor | :not_found}

  def impl, do: Application.get_env(:symmetry_control, :archive_search_backend, SymmetryControl.Archive.PostgresFts)
end
