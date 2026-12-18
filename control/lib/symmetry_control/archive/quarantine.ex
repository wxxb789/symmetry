defmodule SymmetryControl.Archive.Quarantine do
  @moduledoc """
  Full read-path quarantine for archived turns.

  Targets are resolved to immutable `turn_id`s and locked `FOR UPDATE` in
  ascending UUID order. Clearing `content_text`, `files_touched`,
  `files_touched_text`, `tool_name`, and `structured_payload` regenerates
  PostgreSQL's `search_tsv` as empty without ever updating the GENERATED
  column. Dependent memory revisions and citations are physically redacted,
  linked `room_events` are tombstoned in place with incremented workroom
  `redaction_version` plus content-free `redaction_applied` events, and matched
  team credentials are flagged for rotation with active leases revoked and an
  operator alert emitted.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.QuarantineRemediationWorker
  alias SymmetryControl.Archive.Scope
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Notify

  @type result :: {:ok, map()} | {:error, :forbidden | :project_not_found | :invalid}

  @spec quarantine(term(), map()) :: result()
  def quarantine(credential, request) do
    with {:ok, team_id} <- Scope.team_id(credential),
         {:ok, project_ids} <- project_scope(team_id, request["project_id"]),
         {:ok, turn_ids} <- resolve_targets(project_ids, request) do
      # Split incident remediation into two deadlock-free durable transactions:
      # 1. Core quarantine (`turns -> sessions -> attempts -> notes -> revisions -> workrooms`)
      #    computes matched credential IDs AND durably persists a `quarantine_remediations`
      #    record + Oban recovery job inside the SAME redaction transaction without acquiring
      #    credential/lease locks while holding session locks.
      # 2. Post-commit, run `apply_remediation/1` immediately and idempotently in global
      #    `run -> credential -> lease` order matching `Credentials.fetch`; if this process
      #    crashes after redaction commit, Oban drains the durable pending remediation record.
      with {:ok, {core, remediation_plan}} <-
             Repo.transaction(fn -> quarantine_core_tx(team_id, project_ids, turn_ids, request["credential_names"]) end) do
        notify_previews_for_turns(turn_ids)

        with {:ok, remediation} <- apply_remediation(remediation_plan.remediation_id) do
          {:ok,
           Map.merge(core, %{
             "rotation_flagged" => remediation.flagged_count > 0,
             "flagged_credential_ids" => remediation.credential_ids,
             "revoked_lease_count" => remediation.revoked_lease_count
           })}
        end
      end
    end
  end

  @doc """
  Executes (or idempotently completes) a durable `quarantine_remediations` plan
  recorded inside a Quarantine redaction transaction. Safe to invoke from both
  the immediate post-commit path and the durable `QuarantineRemediationWorker`.
  """
  @spec apply_remediation(binary() | nil) :: {:ok, map()} | {:error, atom()}
  def apply_remediation(nil) do
    {:ok, %{flagged_count: 0, credential_ids: [], revoked_lease_count: 0}}
  end

  def apply_remediation(remediation_id) when is_binary(remediation_id) do
    case Repo.transaction(fn ->
           case Repo.query!(
                  """
                  SELECT id::text, team_id::text, affected_project_ids, turn_ids, credential_ids, status,
                         flagged_credential_ids, revoked_lease_count
                  FROM quarantine_remediations
                  WHERE id = $1::uuid
                  FOR UPDATE
                  """,
                  [SymmetryControl.UUID.dump(remediation_id)]
                ) do
             %{rows: [[_id, _team_id, _proj_uuids, _turn_uuids, _cred_uuids, "completed", flagged_uuids, revoked_count]]} ->
               # Replay the exact recorded remediation outcome faithfully —
               # including a legitimate empty list `[]` when credentials were
               # deleted between the redaction and remediation transactions.
               recorded_ids = Enum.map(flagged_uuids || [], &Ecto.UUID.load!/1)

               %{
                 flagged_count: length(recorded_ids),
                 credential_ids: recorded_ids,
                 revoked_lease_count: revoked_count || 0
               }

             %{rows: [[_id, team_id, proj_uuids, turn_uuids, cred_uuids, "pending", _flagged, _revoked]]} ->
               affected_projects = Enum.map(proj_uuids || [], &Ecto.UUID.load!/1)
               turn_ids = Enum.map(turn_uuids || [], &Ecto.UUID.load!/1)
               matched_ids = Enum.map(cred_uuids || [], &Ecto.UUID.load!/1)

               result = remediate_credentials_tx(team_id, affected_projects, turn_ids, matched_ids)

               Repo.query!(
                 """
                 UPDATE quarantine_remediations
                 SET status = 'completed',
                     flagged_credential_ids = $2::uuid[],
                     revoked_lease_count = $3,
                     completed_at = now()
                 WHERE id = $1::uuid
                 """,
                 [
                   SymmetryControl.UUID.dump(remediation_id),
                   UUID.dump_all(result.credential_ids),
                   result.revoked_lease_count
                 ]
               )

               result

             %{rows: []} ->
               Repo.rollback(:not_found)
           end
         end) do
      {:ok, result} ->
        notify_previews_for_credentials(result.credential_ids)
        {:ok, result}

      {:error, reason} -> {:error, reason}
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

  defp quarantine_core_tx(team_id, project_ids, turn_ids, credential_names) do
    locked =
      Repo.all(
        from t in CollectedTurn,
          where: t.id in ^turn_ids,
          order_by: [asc: t.id],
          lock: "FOR UPDATE"
      )

    ids = Enum.map(locked, & &1.id)
    sessions = locked |> Enum.map(& &1.session_id) |> Enum.uniq() |> Enum.sort()

    # Lock parent sessions in ascending UUID order to match Dream commit's FOR SHARE lock order.
    _locked_sessions =
      Repo.all(
        from s in CollectedSession,
          where: s.id in ^sessions,
          order_by: [asc: s.id],
          lock: "FOR UPDATE"
      )

    :telemetry.execute(
      [:symmetry_control, :archive, :quarantine, :locked],
      %{count: length(ids)},
      %{turn_ids: ids}
    )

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
    revoke_dream_attempts(ids)
    redacted_revisions = redact_revisions(ids)
    affected_projects = affected_projects(sessions, project_ids)
    tombstone_room_events(ids)
    matched_ids = matched_credential_ids(team_id, affected_projects, locked, credential_names)
    remediation_id = persist_durable_remediation!(team_id, affected_projects, ids, matched_ids)

    core = %{
      "quarantined_turns" => cleared,
      "turn_ids" => ids,
      "affected_sessions" => sessions,
      "redacted_revisions" => redacted_revisions
    }

    plan = %{
      remediation_id: remediation_id,
      affected_projects: affected_projects,
      turn_ids: ids,
      matched_ids: matched_ids
    }

    {core, plan}
  end

  defp persist_durable_remediation!(_team_id, _affected_projects, _turn_ids, []), do: nil

  defp persist_durable_remediation!(team_id, affected_projects, turn_ids, matched_ids) do
    remediation_id = UUID.generate()

    Repo.query!(
      """
      INSERT INTO quarantine_remediations (id, team_id, affected_project_ids, turn_ids, credential_ids, status, inserted_at)
      VALUES ($1::uuid, $2::uuid, $3::uuid[], $4::uuid[], $5::uuid[], 'pending', now())
      """,
      [
        SymmetryControl.UUID.dump(remediation_id),
        SymmetryControl.UUID.dump(team_id),
        UUID.dump_all(affected_projects),
        UUID.dump_all(turn_ids),
        UUID.dump_all(matched_ids)
      ]
    )

    case %{"remediation_id" => remediation_id}
         |> QuarantineRemediationWorker.new()
         |> Oban.insert() do
      {:ok, _job} ->
        remediation_id

      {:error, reason} ->
        Repo.rollback({:remediation_enqueue_failed, reason})
    end
  end

  # P1-5: Atomically transition active Dream attempts referencing a quarantined turn:
  # - `claimed` or `dispatching` (not yet admitted to egress) -> `revoked` so
  #   `Dreaming.admit_dispatch_egress/4` rejects pre-egress and NEVER calls the model.
  # - `in_flight` (already past the atomic point-of-no-return admission) ->
  #   `quarantine_pending_abort` so `Commit` unconditionally rejects its output
  #   without falsely claiming the call was revoked pre-egress.
  defp revoke_dream_attempts(turn_ids) do
    Repo.query!(
      """
      WITH target_attempts AS (
        SELECT DISTINCT a.claim_attempt_id
        FROM dream_claim_attempts a
        JOIN dream_attempt_inputs i ON i.claim_attempt_id = a.claim_attempt_id
        WHERE i.turn_id = ANY($1::uuid[])
          AND a.dispatch_state IN ('claimed', 'dispatching', 'in_flight')
        ORDER BY a.claim_attempt_id ASC
      ),
      locked_attempts AS (
        SELECT a.claim_attempt_id
        FROM dream_claim_attempts a
        JOIN target_attempts ta ON ta.claim_attempt_id = a.claim_attempt_id
        ORDER BY a.claim_attempt_id ASC
        FOR UPDATE
      )
      UPDATE dream_claim_attempts a
      SET dispatch_state = CASE
        WHEN a.dispatch_state = 'in_flight' THEN 'quarantine_pending_abort'
        ELSE 'revoked'
      END
      FROM locked_attempts la
      WHERE a.claim_attempt_id = la.claim_attempt_id
      """,
      [UUID.dump_all(turn_ids)]
    )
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
      [UUID.dump_all(sessions)]
    )
  end

  defp redact_revisions(turn_ids) do
    dumped_turns = UUID.dump_all(turn_ids)

    %{rows: dep_rows} =
      Repo.query!(
        """
        WITH dependent AS (
          SELECT revision_id FROM memory_revision_inputs WHERE turn_id = ANY($1::uuid[])
          UNION
          SELECT revision_id FROM memory_citations WHERE turn_id = ANY($1::uuid[])
        )
        SELECT r.id::text, r.note_id::text
        FROM memory_revisions r
        JOIN dependent d ON d.revision_id = r.id
        ORDER BY r.note_id ASC, r.id ASC
        """,
        [dumped_turns]
      )

    note_ids = dep_rows |> Enum.map(&Enum.at(&1, 1)) |> Enum.uniq() |> Enum.sort()

    # Global lock order across ALL memory writers (`Lifecycle`, `Commit`, `Quarantine`):
    # ALWAYS lock `memory_notes` (ascending UUID) BEFORE `memory_revisions` (ascending UUID).
    if note_ids != [] do
      Repo.query!(
        """
        SELECT id
        FROM memory_notes
        WHERE id = ANY($1::uuid[])
        ORDER BY id ASC
        FOR UPDATE
        """,
        [UUID.dump_all(note_ids)]
      )
    end

    # Re-query dependent revisions AFTER acquiring memory_notes FOR UPDATE so any
    # concurrent Lifecycle.edit that committed just before our note lock (copying
    # forward memory_revision_inputs/memory_citations) is also captured and redacted.
    %{rows: locked_dep_rows} =
      Repo.query!(
        """
        WITH dependent AS (
          SELECT revision_id FROM memory_revision_inputs WHERE turn_id = ANY($1::uuid[])
          UNION
          SELECT revision_id FROM memory_citations WHERE turn_id = ANY($1::uuid[])
        )
        SELECT r.id::text
        FROM memory_revisions r
        JOIN dependent d ON d.revision_id = r.id
        ORDER BY r.id ASC
        """,
        [dumped_turns]
      )

    revision_ids = locked_dep_rows |> Enum.map(&hd/1) |> Enum.uniq() |> Enum.sort()

    if revision_ids != [] do
      dumped_revs = UUID.dump_all(revision_ids)

      Repo.query!(
        """
        WITH locked_revs AS (
          SELECT id
          FROM memory_revisions
          WHERE id = ANY($1::uuid[])
          ORDER BY id ASC
          FOR UPDATE
        )
        UPDATE memory_revisions r
        SET is_quarantined = true,
            title = '',
            summary_line = '',
            body_markdown = ''
        FROM locked_revs lr
        WHERE r.id = lr.id
        """,
        [dumped_revs]
      )

      Repo.query!(
        """
        UPDATE memory_notes
        SET state = 'archived', updated_at = now()
        WHERE current_revision_id = ANY($1::uuid[])
        """,
        [dumped_revs]
      )
    end

    Repo.query!(
      """
      UPDATE memory_citations
      SET is_quarantined = true, excerpt = ''
      WHERE turn_id = ANY($1::uuid[]) OR revision_id = ANY($2::uuid[])
      """,
      [dumped_turns, UUID.dump_all(revision_ids)]
    )

    revision_ids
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

  defp tombstone_room_events(turn_ids) do
    %{rows: target_rows} =
      Repo.query!(
        """
        SELECT workroom_id::text, seq, id::text
        FROM room_events
        WHERE archive_turn_id = ANY($1::uuid[])
        ORDER BY workroom_id, seq
        """,
        [UUID.dump_all(turn_ids)]
      )

    target_rows
    |> Enum.group_by(fn [workroom_id, _seq, _event_id] -> workroom_id end)
    |> Enum.sort_by(fn {workroom_id, _} -> workroom_id end)
    |> Enum.each(fn {workroom_id, events} ->
      workroom_uuid = SymmetryControl.UUID.dump(workroom_id)
      %{rows: [[current_redaction_version]]} = lock_workroom!(workroom_uuid)
      base_seq = next_seq(workroom_uuid)

      {final_seq, final_redaction_version} =
        Enum.reduce(events, {base_seq, current_redaction_version}, fn [_wid, target_seq, target_event_id],
                                                                      {seq_acc, red_ver} ->
          next_red_ver = red_ver + 1

          # Redact the original row IN PLACE so retention hard-delete (which sets
          # archive_turn_id = NULL) can never re-expose its payload, and contiguous
          # replay sees a content-free sequence tombstone at seq = target_seq.
          Repo.query!(
            """
            UPDATE room_events
            SET is_quarantined = true,
                kind = 'quarantined_tombstone',
                payload = '{}'::jsonb
            WHERE workroom_id = $1::uuid AND seq = $2
            """,
            [workroom_uuid, target_seq]
          )

          redaction_seq = seq_acc + 1

          redaction_payload =
            %{
              "target_event_id" => target_event_id,
              "target_seq" => target_seq,
              "redaction_version" => next_red_ver
            }

          insert_event(workroom_uuid, redaction_seq, "redaction_applied", redaction_payload)
          {redaction_seq, next_red_ver}
        end)

      Repo.query!(
        """
        UPDATE workrooms
        SET room_seq = GREATEST(room_seq, $2),
            redaction_version = $3,
            state_version = state_version + 1,
            updated_at = now()
        WHERE id = $1::uuid
        """,
        [workroom_uuid, final_seq, final_redaction_version]
      )
    end)
  end

  defp lock_workroom!(workroom_uuid) do
    Repo.query!(
      "SELECT redaction_version FROM workrooms WHERE id = $1::uuid FOR UPDATE",
      [workroom_uuid]
    )
  end

  defp next_seq(workroom_uuid) do
    %{rows: [[seq]]} =
      Repo.query!("SELECT COALESCE(MAX(seq), 0) FROM room_events WHERE workroom_id = $1::uuid", [workroom_uuid])

    seq
  end

  defp insert_event(workroom_uuid, seq, kind, payload) do
    Repo.query!(
      """
      INSERT INTO room_events (workroom_id, seq, kind, author_kind, payload, occurred_at)
      VALUES ($1::uuid, $2, $3, 'system', $4::jsonb, now())
      """,
      [workroom_uuid, seq, kind, payload]
    )
  end

  defp notify_previews_for_turns(turn_ids) do
    case Repo.query!(
           "SELECT DISTINCT workroom_id::text FROM room_events WHERE archive_turn_id = ANY($1::uuid[])",
           [UUID.dump_all(turn_ids)]
         ) do
      %{rows: rows} ->
        Enum.each(rows, fn [room_id] ->
          Notify.room_state(room_id)
          Notify.invalidate_previews(room_id, %{})
        end)
    end

    :ok
  end

  defp notify_previews_for_credentials([]), do: :ok

  defp notify_previews_for_credentials(credential_ids) do
    dumped = Enum.map(credential_ids, &SymmetryControl.UUID.dump/1)

    %{rows: rows} =
      Repo.query!(
        """
        SELECT DISTINCT e.workroom_id::text
        FROM runs r
        JOIN execution_requests e ON e.id = r.execution_request_id
        JOIN team_credential_grants g ON g.run_id = r.id
        WHERE g.team_credential_id = ANY($1::uuid[])
        """,
        [dumped]
      )

    Enum.each(rows, fn [room_id] -> Notify.invalidate_previews(room_id, %{}) end)
    :ok
  end

  defp remediate_credentials_tx(team_id, affected_projects, turn_ids, matched_ids) do
    if matched_ids == [] do
      %{flagged_count: 0, credential_ids: [], revoked_lease_count: 0}
    else
      dumped_ids = UUID.dump_all(matched_ids)

      # Acquire locks in global `run -> credential -> lease` order so concurrent
      # `Credentials.fetch/4`, `Runs.settle_terminal/4`, `Ingest`, and `Quarantine`
      # form a strict DAG with zero deadlock cycles.
      %{rows: run_rows} =
        Repo.query!(
          """
          SELECT DISTINCT run_id
          FROM team_credential_grants
          WHERE team_credential_id = ANY($1::uuid[])
          ORDER BY run_id ASC
          """,
          [dumped_ids]
        )

      run_uuids = List.flatten(run_rows)

      if run_uuids != [] do
        Repo.query!(
          """
          SELECT id
          FROM runs
          WHERE id = ANY($1::uuid[])
          ORDER BY id ASC
          FOR SHARE
          """,
          [run_uuids]
        )
      end

      %{rows: flagged_rows} =
        Repo.query!(
          """
          WITH locked_creds AS (
            SELECT id
            FROM team_credentials
            WHERE team_id = $1::uuid AND id = ANY($2::uuid[])
            ORDER BY id ASC
            FOR UPDATE
          )
          UPDATE team_credentials tc
          SET rotation_required = true,
              lock_version = lock_version + 1,
              updated_at = now()
          FROM locked_creds lc
          WHERE tc.id = lc.id
          RETURNING tc.id::text, tc.name
          """,
          [SymmetryControl.UUID.dump(team_id), dumped_ids]
        )

      flagged_ids = Enum.map(flagged_rows, &hd/1)
      flagged_names = Enum.map(flagged_rows, &Enum.at(&1, 1))
      revoked_leases = revoke_credential_leases!(dumped_ids, run_uuids)

      emit_operator_alerts!(team_id, affected_projects, flagged_ids, flagged_names, turn_ids, revoked_leases)

      %{
        flagged_count: length(flagged_ids),
        credential_ids: flagged_ids,
        revoked_lease_count: revoked_leases
      }
    end
  end

  defp matched_credential_ids(team_id, affected_projects, locked_turns, credential_names) do
    team_uuid = SymmetryControl.UUID.dump(team_id)

    # 1. Explicit operator-supplied credential names scoped to the team and affected projects (or global).
    by_name =
      case credential_names do
        names when is_list(names) and names != [] ->
          %{rows: rows} =
            Repo.query!(
              """
              SELECT id::text
              FROM team_credentials
              WHERE team_id = $1::uuid
                AND name = ANY($2::text[])
                AND (project_id IS NULL OR project_id = ANY($3::uuid[]))
              """,
              [team_uuid, names, UUID.dump_all(affected_projects)]
            )

          List.flatten(rows)

        _ ->
          []
      end

    # 2. Trusted runtime evidence: credentials granted ONLY to runs whose
    # `run_session_segments` coordinate range overlaps a quarantined
    # `(session_id, incarnation_seq, turn_seq)`.
    by_grant =
      if locked_turns == [] do
        []
      else
        sess_uuids = Enum.map(locked_turns, &SymmetryControl.UUID.dump(&1.session_id))
        incs = Enum.map(locked_turns, & &1.incarnation_seq)
        seqs = Enum.map(locked_turns, & &1.turn_seq)

        %{rows: rows} =
          Repo.query!(
            """
            SELECT DISTINCT g.team_credential_id::text
            FROM team_credential_grants g
            JOIN run_session_segments rss ON rss.run_id = g.run_id
            JOIN team_credentials tc ON tc.id = g.team_credential_id
            JOIN unnest($1::uuid[], $2::int4[], $3::int4[]) AS q(sess_id, inc_seq, t_seq)
              ON rss.session_id = q.sess_id
             AND rss.incarnation_seq = q.inc_seq
             AND q.t_seq BETWEEN rss.from_turn_seq AND rss.to_turn_seq
            WHERE tc.team_id = $4::uuid
            """,
            [sess_uuids, incs, seqs, team_uuid]
          )

        List.flatten(rows)
      end

    (by_name ++ by_grant) |> Enum.uniq() |> Enum.sort()
  end

  defp revoke_credential_leases!(credential_uuids, already_locked_runs) do
    now = DateTime.truncate(DateTime.utc_now(), :microsecond)

    %{rows: run_rows} =
      Repo.query!(
        """
        SELECT DISTINCT run_id
        FROM team_credential_grants
        WHERE team_credential_id = ANY($1::uuid[])
        ORDER BY run_id ASC
        """,
        [credential_uuids]
      )

    run_uuids = (already_locked_runs ++ List.flatten(run_rows)) |> Enum.uniq() |> Enum.sort()

    if run_uuids == [] do
      0
    else
      %{rows: [[count]]} =
        Repo.query!(
          """
          WITH locked_leases AS (
            SELECT run_id
            FROM leases
            WHERE run_id = ANY($1::uuid[]) AND expires_at > $2
            ORDER BY run_id ASC
            FOR UPDATE
          ),
          updated AS (
            UPDATE leases l
            SET lease_token_sha256 = $3,
                expires_at = LEAST(l.expires_at, $2)
            FROM locked_leases ll
            WHERE l.run_id = ll.run_id
            RETURNING l.run_id
          )
          SELECT count(*) FROM updated
          """,
          [run_uuids, now, Token.hash(Token.random("sym_rotated_", 32))]
        )

      count
    end
  end

  defp emit_operator_alerts!(team_id, affected_projects, credential_ids, credential_names, turn_ids, revoked_leases) do
    project_id = List.first(affected_projects)

    payload = %{
      "credential_ids" => credential_ids,
      "credential_names" => credential_names,
      "turn_ids" => turn_ids,
      "revoked_lease_count" => revoked_leases
    }

    Repo.query!(
      """
      INSERT INTO operator_alerts (id, team_id, project_id, kind, payload, inserted_at)
      VALUES ($1::uuid, $2::uuid, $3::uuid, 'credential_rotation_required', $4::jsonb, now())
      """,
      [
        SymmetryControl.UUID.dump(UUID.generate()),
        SymmetryControl.UUID.dump(team_id),
        SymmetryControl.UUID.dump(project_id),
        payload
      ]
    )

    :telemetry.execute(
      [:symmetry_control, :archive, :quarantine, :credential_rotation_alert],
      %{flagged_count: length(credential_ids), revoked_lease_count: revoked_leases},
      %{team_id: team_id, project_id: project_id, credential_ids: credential_ids}
    )
  end
end
