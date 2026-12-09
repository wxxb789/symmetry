defmodule SymmetryControl.Archive.Quarantine do
  @moduledoc """
  Full read-path quarantine for archived turns.

  Targets are resolved to immutable `turn_id`s and locked `FOR UPDATE` in
  ascending UUID order. Clearing `content_text`, `files_touched`,
  `files_touched_text`, `tool_name`, and `structured_payload` regenerates
  PostgreSQL's `search_tsv` as empty without ever updating the GENERATED
  column. Dependent memory revisions and citations are physically redacted and
  linked room events receive tombstone/redaction records.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Repo

  @type result :: {:ok, map()} | {:error, :forbidden | :project_not_found | :invalid}

  @spec quarantine(term(), map()) :: result()
  def quarantine(credential, request) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, project_ids} <- project_scope(team_id, request["project_id"]),
         {:ok, turn_ids} <- resolve_targets(project_ids, request) do
      fn -> quarantine_tx(team_id, project_ids, turn_ids, request["reason"]) end
      |> Repo.transaction()
      |> case do
        {:ok, result} -> {:ok, result}
        {:error, reason} -> {:error, reason}
      end
    end
  end

  defp project_scope(team_id, nil), do: {:ok, Scope.project_ids(team_id)}

  defp project_scope(team_id, project_id) do
    if project_id in Scope.project_ids(team_id), do: {:ok, [project_id]}, else: {:error, :project_not_found}
  end

  defp resolve_targets(project_ids, request) do
    by_id =
      case request["turn_ids"] || [] do
        [] ->
          []

        ids ->
          Repo.all(
            from t in CollectedTurn,
              join: s in CollectedSession,
              on: s.id == t.session_id,
              where: t.id in ^ids and s.project_id in ^project_ids,
              select: t.id
          )
      end

    by_coordinate =
      Enum.flat_map(request["turns"] || [], fn selector ->
        session_id = selector["session_id"]
        turn_seq = selector["turn_seq"]

        base =
          from t in CollectedTurn,
            join: s in CollectedSession,
            on: s.id == t.session_id,
            where: t.session_id == ^session_id and t.turn_seq == ^turn_seq and s.project_id in ^project_ids,
            select: t.id

        query =
          cond do
            selector["all_incarnations"] == true -> base
            is_integer(selector["incarnation_seq"]) -> where(base, [t], t.incarnation_seq == ^selector["incarnation_seq"])
            true -> nil
          end

        if query, do: Repo.all(query), else: []
      end)

    ids = (by_id ++ by_coordinate) |> Enum.uniq() |> Enum.sort()
    if ids == [], do: {:error, :invalid}, else: {:ok, ids}
  end

  defp quarantine_tx(team_id, project_ids, turn_ids, reason) do
    locked =
      Repo.all(
        from t in CollectedTurn,
          where: t.id in ^turn_ids,
          order_by: [asc: t.id],
          lock: "FOR UPDATE"
      )

    ids = Enum.map(locked, & &1.id)

    :telemetry.execute(
      [:symmetry_control, :archive, :quarantine, :locked],
      %{count: length(ids)},
      %{turn_ids: ids}
    )

    sessions = locked |> Enum.map(& &1.session_id) |> Enum.uniq()

    {cleared, _} =
      Repo.update_all(
        from(t in CollectedTurn, where: t.id in ^ids),
        set: [
          is_quarantined: true,
          content_text: "",
          files_touched: [],
          files_touched_text: "",
          tool_name: nil,
          structured_payload: nil
        ]
      )

    recompute_sessions(sessions)
    redacted_revisions = redact_revisions(ids)
    affected_projects = affected_projects(sessions, project_ids)
    archive_notes(redacted_revisions)
    emit_room_events(ids, reason)
    flag_credentials(team_id, affected_projects)

    %{
      "quarantined_turns" => cleared,
      "turn_ids" => ids,
      "affected_sessions" => sessions,
      "redacted_revisions" => redacted_revisions,
      "rotation_flagged" => true
    }
  end

  defp recompute_sessions(sessions) do
    Repo.query!(
      """
      UPDATE collected_sessions s
      SET is_quarantined = NOT EXISTS (
        SELECT 1 FROM collected_turns t
        WHERE t.session_id = s.id AND NOT t.is_quarantined
      )
      WHERE s.id = ANY($1::uuid[])
      """,
      [Enum.map(sessions, &dump_uuid/1)]
    )
  end

  defp redact_revisions(turn_ids) do
    %{rows: rows} =
      Repo.query!(
        """
        WITH dependent AS (
          SELECT revision_id FROM memory_revision_inputs WHERE turn_id = ANY($1::uuid[])
          UNION
          SELECT revision_id FROM memory_citations WHERE turn_id = ANY($1::uuid[])
        )
        UPDATE memory_revisions r
        SET is_quarantined = true, title = '', summary_line = '', body_markdown = ''
        WHERE r.id IN (SELECT revision_id FROM dependent)
        RETURNING r.id::text
        """,
        [Enum.map(turn_ids, &dump_uuid/1)]
      )

    revision_ids = List.flatten(rows)

    Repo.query!(
      """
      UPDATE memory_citations
      SET is_quarantined = true, excerpt = ''
      WHERE turn_id = ANY($1::uuid[]) OR revision_id = ANY($2::uuid[])
      """,
      [Enum.map(turn_ids, &dump_uuid/1), Enum.map(revision_ids, &dump_uuid/1)]
    )

    revision_ids
  end

  defp archive_notes(revision_ids) do
    if revision_ids != [] do
      Repo.query!(
        """
        UPDATE memory_notes
        SET state = 'archived', updated_at = now()
        WHERE current_revision_id = ANY($1::uuid[])
        """,
        [Enum.map(revision_ids, &dump_uuid/1)]
      )
    end
  end

  defp affected_projects(sessions, fallback) do
    if sessions == [] do
      fallback
    else
      Repo.all(
        from s in CollectedSession,
          where: s.id in ^sessions,
          select: s.project_id,
          distinct: true
      )
    end
  end

  defp emit_room_events(turn_ids, reason) do
    %{rows: rows} =
      Repo.query!(
        """
        SELECT DISTINCT workroom_id::text
        FROM room_events
        WHERE archive_turn_id = ANY($1::uuid[])
        """,
        [Enum.map(turn_ids, &dump_uuid/1)]
      )

    Enum.each(List.flatten(rows), fn workroom_id ->
      lock_workroom!(workroom_id)
      base = next_seq(workroom_id)
      payload = Jason.encode!(%{"turn_ids" => turn_ids, "reason" => reason || "manual_quarantine"})

      insert_event(workroom_id, base + 1, "quarantined_tombstone", payload)
      insert_event(workroom_id, base + 2, "redaction_applied", payload)

      Repo.query!(
        "UPDATE workrooms SET room_seq = GREATEST(room_seq, $2), updated_at = now() WHERE id = $1::uuid",
        [dump_uuid(workroom_id), base + 2]
      )
    end)
  end

  defp lock_workroom!(workroom_id) do
    Repo.query!("SELECT id FROM workrooms WHERE id = $1::uuid FOR UPDATE", [dump_uuid(workroom_id)])
  end

  defp next_seq(workroom_id) do
    %{rows: [[seq]]} =
      Repo.query!("SELECT COALESCE(MAX(seq), 0) FROM room_events WHERE workroom_id = $1::uuid", [dump_uuid(workroom_id)])

    seq
  end

  defp insert_event(workroom_id, seq, kind, payload) do
    Repo.query!(
      """
      INSERT INTO room_events (workroom_id, seq, kind, author_kind, payload, occurred_at)
      VALUES ($1::uuid, $2, $3, 'system', $4::jsonb, now())
      """,
      [dump_uuid(workroom_id), seq, kind, payload]
    )
  end

  defp dump_uuid(<<_::128>> = value), do: value
  defp dump_uuid(value) when is_binary(value), do: Ecto.UUID.dump!(value)

  defp flag_credentials(team_id, project_ids) do
    Repo.query!(
      """
      UPDATE team_credentials
      SET rotation_required = true, lock_version = lock_version + 1, updated_at = now()
      WHERE team_id = $1::uuid AND (project_id IS NULL OR project_id = ANY($2::uuid[]))
      """,
      [dump_uuid(team_id), Enum.map(project_ids, &dump_uuid/1)]
    )
  end
end
