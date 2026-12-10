defmodule SymmetryControl.Archive.Retention do
  @moduledoc """
  Payload expiry that preserves lineage.

  A turn referenced by `dream_attempt_inputs`, `memory_revision_inputs`, or
  `memory_citations` is expired in place: every raw payload field is cleared,
  `payload_expired_at` is set, and the tiny identity row survives so
  `ON DELETE RESTRICT` lineage and citation integrity stay intact. PostgreSQL
  regenerates `search_tsv` as empty on the update. Unreferenced expired turns
  are hard-deleted.
  """

  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @default_days 365
  @seconds_per_day 86_400

  @spec run(term(), map()) :: {:ok, map()} | {:error, :forbidden}
  def run(credential, params \\ %{}) do
    with {:ok, team_id} <- Scope.team_id(credential) do
      cutoff = cutoff(params["before"], params["days"])
      project_ids = Scope.project_ids(team_id)

      result =
        Repo.transaction(fn ->
          {expired, deleted} = expire_turns(project_ids, cutoff)
          %{"expired_turns" => expired, "deleted_turns" => deleted, "cutoff" => DateTime.to_iso8601(cutoff)}
        end)

      case result do
        {:ok, map} -> {:ok, map}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  @spec run_all(map()) :: {:ok, map()} | {:error, term()}
  def run_all(params \\ %{}) do
    cutoff = cutoff(params["before"], params["days"])

    project_ids =
      "SELECT id::text FROM projects"
      |> Repo.query!()
      |> Map.fetch!(:rows)
      |> List.flatten()

    if project_ids == [] do
      {:ok, %{"expired_turns" => 0, "deleted_turns" => 0, "cutoff" => DateTime.to_iso8601(cutoff)}}
    else
      Repo.transaction(fn ->
        {expired, deleted} = expire_turns(project_ids, cutoff)
        %{"expired_turns" => expired, "deleted_turns" => deleted, "cutoff" => DateTime.to_iso8601(cutoff)}
      end)
    end
  end

  @spec expire_turns([binary()], DateTime.t()) :: {non_neg_integer(), non_neg_integer()}
  def expire_turns(project_ids, cutoff) do
    referenced = """
    (EXISTS (SELECT 1 FROM dream_attempt_inputs d WHERE d.turn_id = t.id)
      OR EXISTS (SELECT 1 FROM memory_revision_inputs m WHERE m.turn_id = t.id)
      OR EXISTS (SELECT 1 FROM memory_citations c WHERE c.turn_id = t.id))
    """

    %{rows: expired_rows} =
      Repo.query!(
        """
        UPDATE collected_turns t
        SET content_text = '',
            structured_payload = NULL,
            files_touched = '{}',
            files_touched_text = '',
            tool_name = NULL,
            payload_expired_at = now()
        FROM collected_sessions s
        WHERE s.id = t.session_id
          AND s.project_id = ANY($1::uuid[])
          AND t.occurred_at < $2
          AND t.payload_expired_at IS NULL
          AND #{referenced}
        RETURNING t.id
        """,
        [UUID.dump_all(project_ids), cutoff]
      )

    %{rows: deleted_rows} =
      Repo.query!(
        """
        DELETE FROM collected_turns t
        USING collected_sessions s
        WHERE s.id = t.session_id
          AND s.project_id = ANY($1::uuid[])
          AND t.occurred_at < $2
          AND t.payload_expired_at IS NULL
          AND NOT #{referenced}
        RETURNING t.id
        """,
        [UUID.dump_all(project_ids), cutoff]
      )

    {length(expired_rows), length(deleted_rows)}
  end

  defp cutoff(nil, days) do
    DateTime.utc_now()
    |> DateTime.shift(second: -(days(days) * @seconds_per_day))
    |> DateTime.truncate(:microsecond)
  end

  defp cutoff(%DateTime{} = value, _days), do: DateTime.truncate(value, :microsecond)

  defp cutoff(value, days) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, _} -> DateTime.truncate(datetime, :microsecond)
      _ -> cutoff(nil, days)
    end
  end

  defp cutoff(_value, days), do: cutoff(nil, days)

  defp days(nil), do: @default_days
  defp days(value) when is_integer(value) and value > 0, do: value
  defp days(_), do: @default_days
end
