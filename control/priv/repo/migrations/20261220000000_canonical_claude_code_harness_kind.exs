defmodule SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind do
  use Ecto.Migration

  # `claude` was retired as a HarnessKind alias in favour of `claude_code`. Rewrite every
  # stored harness identity so archived sessions, recall filters, workroom defaults, room
  # events, pending execution requests and switch handoffs agree with the closed contract
  # enum. Every statement is idempotent: once no row carries the alias it matches nothing.
  #
  # A legacy and a canonical session can coexist for one (instance, native session) identity,
  # because a daemon that resumed under the new kind re-ingested the transcript. Deleting the
  # legacy row would cascade into `collected_turns` and destroy archived turns plus every
  # memory/dream/room-event reference to them, so the merge below repoints each child onto the
  # canonical session first and drops only byte-identical duplicate turns.
  #
  # `execution_requests_cause_key` is unique on
  # (workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt), so a legacy row
  # whose canonical `claude_code` sibling already holds that attempt moves above the highest
  # attempt held by EITHER alias in the group: only then can it never collide with an
  # unmoved legacy sibling or with a canonical row.
  #
  # A source incarnation is only unique per session, so Control can allocate the same
  # `control_incarnation_seq` in both sessions for two different `source_incarnation_seq`
  # values. Those coordinates are reserved above the highest one either session used BEFORE
  # turns are deduplicated on (incarnation_seq, turn_seq); otherwise a legacy turn from
  # another source incarnation looks like a duplicate of a canonical turn and is dropped.
  # `room_events` carries its archive coordinates as a MATCH FULL key with ON DELETE SET NULL,
  # so events on a dropped duplicate turn are repointed at the surviving twin first.

  # `legacy` is every `claude` session that a canonical `claude_code` twin already owns.
  @twin """
  JOIN collected_sessions AS canonical
    ON canonical.instance_id = legacy.instance_id
   AND canonical.harness_kind = 'claude_code'
   AND canonical.native_session_id = legacy.native_session_id
   AND legacy.harness_kind = 'claude'
  """

  @up_statements [
    """
    WITH legacy AS (
      SELECT request.id,
             row_number() OVER (
               PARTITION BY request.workroom_id, request.cause_event_seq
               ORDER BY request.reconcile_attempt, request.id
             ) AS slot,
             GREATEST(
               (
                 SELECT COALESCE(max(canonical.reconcile_attempt), -1)
                 FROM execution_requests AS canonical
                 WHERE canonical.workroom_id = request.workroom_id
                   AND canonical.cause_event_seq = request.cause_event_seq
                   AND canonical.target_agent_profile = 'claude_code'
               ),
               (
                 SELECT COALESCE(max(alias.reconcile_attempt), -1)
                 FROM execution_requests AS alias
                 WHERE alias.workroom_id = request.workroom_id
                   AND alias.cause_event_seq = request.cause_event_seq
               )
             ) AS ceiling
      FROM execution_requests AS request
      WHERE request.target_agent_profile = 'claude'
        AND EXISTS (
          SELECT 1
          FROM execution_requests AS canonical
          WHERE canonical.workroom_id = request.workroom_id
            AND canonical.cause_event_seq = request.cause_event_seq
            AND canonical.target_agent_profile = 'claude_code'
            AND canonical.reconcile_attempt = request.reconcile_attempt
        )
    )
    UPDATE execution_requests AS request
    SET target_agent_profile = 'claude_code',
        reconcile_attempt = legacy.ceiling + legacy.slot,
        updated_at = now()
    FROM legacy
    WHERE request.id = legacy.id
    """,
    """
    UPDATE collected_sessions AS seeded
    SET seeded_from_session_id = canonical.id
    FROM collected_sessions AS legacy
    #{@twin}
    WHERE seeded.seeded_from_session_id = legacy.id
    """,
    # Turns, citations, archived events and run segments denormalize the control incarnation
    # coordinate, so the mapping row and every carrier move in one statement; PostgreSQL
    # settles the composite foreign keys at the end of it.
    """
    WITH reserved AS (
      SELECT incarnation.session_id AS legacy_id,
             incarnation.source_incarnation_seq,
             incarnation.control_incarnation_seq AS old_control,
             (
               SELECT GREATEST(
                        COALESCE(max(kept.control_incarnation_seq), 0),
                        COALESCE((
                          SELECT max(turn.incarnation_seq)
                          FROM collected_turns AS turn
                          WHERE turn.session_id IN (legacy.id, canonical.id)
                        ), 0)
                      )
               FROM collected_session_incarnations AS kept
               WHERE kept.session_id IN (legacy.id, canonical.id)
             ) + row_number() OVER (
               PARTITION BY canonical.id
               ORDER BY incarnation.source_incarnation_seq
             ) AS new_control
      FROM collected_session_incarnations AS incarnation
      JOIN collected_sessions AS legacy ON legacy.id = incarnation.session_id
      #{@twin}
      WHERE EXISTS (
        SELECT 1
        FROM collected_session_incarnations AS kept
        WHERE kept.session_id = canonical.id
          AND kept.control_incarnation_seq = incarnation.control_incarnation_seq
          AND kept.source_incarnation_seq <> incarnation.source_incarnation_seq
      )
    ), incarnations AS (
      UPDATE collected_session_incarnations AS incarnation
      SET control_incarnation_seq = reserved.new_control
      FROM reserved
      WHERE incarnation.session_id = reserved.legacy_id
        AND incarnation.source_incarnation_seq = reserved.source_incarnation_seq
      RETURNING 1
    ), turns AS (
      UPDATE collected_turns AS turn
      SET incarnation_seq = reserved.new_control
      FROM reserved
      WHERE turn.session_id = reserved.legacy_id
        AND turn.incarnation_seq = reserved.old_control
      RETURNING 1
    ), citations AS (
      UPDATE memory_citations AS citation
      SET incarnation_seq = reserved.new_control
      FROM reserved
      WHERE citation.session_id = reserved.legacy_id
        AND citation.incarnation_seq = reserved.old_control
      RETURNING 1
    ), events AS (
      UPDATE room_events AS event
      SET archive_incarnation_seq = reserved.new_control
      FROM reserved
      WHERE event.archive_session_id = reserved.legacy_id
        AND event.archive_incarnation_seq = reserved.old_control
      RETURNING 1
    ), segments AS (
      UPDATE run_session_segments AS segment
      SET incarnation_seq = reserved.new_control
      FROM reserved
      WHERE segment.session_id = reserved.legacy_id
        AND segment.incarnation_seq = reserved.old_control
      RETURNING 1
    )
    SELECT count(*) FROM reserved
    """,
    """
    DELETE FROM dream_attempt_inputs AS input
    USING collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE input.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
      AND EXISTS (
        SELECT 1
        FROM dream_attempt_inputs AS kept
        WHERE kept.claim_attempt_id = input.claim_attempt_id AND kept.turn_id = twin.id
      )
    """,
    """
    UPDATE dream_attempt_inputs AS input
    SET turn_id = twin.id,
        session_id = canonical.id
    FROM collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE input.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
    """,
    """
    DELETE FROM memory_revision_inputs AS input
    USING collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE input.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
      AND EXISTS (
        SELECT 1
        FROM memory_revision_inputs AS kept
        WHERE kept.revision_id = input.revision_id AND kept.turn_id = twin.id
      )
    """,
    """
    UPDATE memory_revision_inputs AS input
    SET turn_id = twin.id
    FROM collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE input.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
    """,
    """
    DELETE FROM memory_citations AS citation
    USING collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE citation.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
      AND EXISTS (
        SELECT 1
        FROM memory_citations AS kept
        WHERE kept.revision_id = citation.revision_id AND kept.turn_id = twin.id
      )
    """,
    """
    UPDATE memory_citations AS citation
    SET turn_id = twin.id,
        session_id = canonical.id,
        incarnation_seq = twin.incarnation_seq,
        turn_seq = twin.turn_seq
    FROM collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE citation.turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
    """,
    """
    UPDATE room_events AS event
    SET archive_turn_id = twin.id,
        archive_session_id = canonical.id,
        archive_incarnation_seq = twin.incarnation_seq,
        archive_turn_seq = twin.turn_seq
    FROM collected_sessions AS legacy
          #{@twin},
          collected_turns AS legacy_turn,
          collected_turns AS twin
    WHERE event.archive_turn_id = legacy_turn.id
      AND legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
    """,
    """
    DELETE FROM collected_turns AS legacy_turn
    USING collected_sessions AS legacy
          #{@twin},
          collected_turns AS twin
    WHERE legacy_turn.session_id = legacy.id
      AND twin.session_id = canonical.id
      AND twin.incarnation_seq = legacy_turn.incarnation_seq
      AND twin.turn_seq = legacy_turn.turn_seq
    """,
    # A moved turn keeps its id, so only the denormalized session coordinate of the composite
    # foreign keys has to follow it in the same statement: `room_events` and `memory_citations`
    # both match on (id, session_id, incarnation_seq, turn_seq).
    """
    WITH moved AS (
      UPDATE collected_turns AS turn
      SET session_id = canonical.id
      FROM collected_sessions AS legacy
      #{@twin}
      WHERE turn.session_id = legacy.id
      RETURNING turn.id, turn.session_id
    ), citations AS (
      UPDATE memory_citations AS citation
      SET session_id = moved.session_id
      FROM moved
      WHERE citation.turn_id = moved.id AND citation.session_id <> moved.session_id
      RETURNING 1
    ), events AS (
      UPDATE room_events AS event
      SET archive_session_id = moved.session_id
      FROM moved
      WHERE event.archive_turn_id = moved.id AND event.archive_session_id <> moved.session_id
      RETURNING 1
    )
    SELECT count(*) FROM moved
    """,
    """
    UPDATE dream_attempt_inputs AS input
    SET session_id = canonical.id
    FROM collected_sessions AS legacy
    #{@twin}
    WHERE input.session_id = legacy.id
    """,
    """
    UPDATE collected_session_incarnations AS incarnation
    SET session_id = canonical.id
    FROM collected_sessions AS legacy
    #{@twin}
    WHERE incarnation.session_id = legacy.id
      AND NOT EXISTS (
        SELECT 1
        FROM collected_session_incarnations AS kept
        WHERE kept.session_id = canonical.id
          AND (
            kept.source_incarnation_seq = incarnation.source_incarnation_seq
            OR kept.control_incarnation_seq = incarnation.control_incarnation_seq
          )
      )
    """,
    """
    UPDATE run_session_segments AS segment
    SET session_id = canonical.id
    FROM collected_sessions AS legacy
    #{@twin}
    WHERE segment.session_id = legacy.id
      AND NOT EXISTS (
        SELECT 1
        FROM run_session_segments AS kept
        WHERE kept.run_id = segment.run_id
          AND kept.session_id = canonical.id
          AND kept.incarnation_seq = segment.incarnation_seq
      )
    """,
    """
    UPDATE run_session_segments AS kept
    SET from_turn_seq = LEAST(kept.from_turn_seq, segment.from_turn_seq),
        to_turn_seq = GREATEST(kept.to_turn_seq, segment.to_turn_seq)
    FROM run_session_segments AS segment, collected_sessions AS legacy
    #{@twin}
    WHERE segment.session_id = legacy.id
      AND kept.run_id = segment.run_id
      AND kept.session_id = canonical.id
      AND kept.incarnation_seq = segment.incarnation_seq
    """,
    # Aggregates are recomputed from the merged turns; token and cost totals have no per-turn
    # column to re-derive them from, so the legacy totals carry over.
    """
    UPDATE collected_sessions AS canonical
    SET turn_count = (
          SELECT count(*)
          FROM collected_turns AS turn
          WHERE turn.session_id = canonical.id AND NOT turn.is_imported_seed
        ),
        max_committed_turn_seq = (
          SELECT COALESCE(max(turn.turn_seq), 0)
          FROM collected_turns AS turn
          WHERE turn.session_id = canonical.id
        ),
        current_incarnation_seq = GREATEST(
          canonical.current_incarnation_seq,
          legacy.current_incarnation_seq,
          (
            SELECT COALESCE(max(turn.incarnation_seq), 0)
            FROM collected_turns AS turn
            WHERE turn.session_id = canonical.id
          )
        ),
        started_at = LEAST(canonical.started_at, legacy.started_at),
        last_activity_at = GREATEST(canonical.last_activity_at, legacy.last_activity_at),
        total_input_tokens = canonical.total_input_tokens + legacy.total_input_tokens,
        total_output_tokens = canonical.total_output_tokens + legacy.total_output_tokens,
        cost_microusd = canonical.cost_microusd + legacy.cost_microusd
    FROM collected_sessions AS legacy
    WHERE legacy.harness_kind = 'claude'
      AND canonical.instance_id = legacy.instance_id
      AND canonical.harness_kind = 'claude_code'
      AND canonical.native_session_id = legacy.native_session_id
    """,
    """
    DELETE FROM collected_sessions AS legacy
    USING collected_sessions AS canonical
    WHERE legacy.harness_kind = 'claude'
      AND canonical.instance_id = legacy.instance_id
      AND canonical.harness_kind = 'claude_code'
      AND canonical.native_session_id = legacy.native_session_id
    """,
    """
    UPDATE collected_sessions
    SET harness_kind = 'claude_code'
    WHERE harness_kind = 'claude'
    """,
    """
    UPDATE instance_harness_status
    SET harnesses = jsonb_set(
      harnesses,
      '{reports}',
      COALESCE((
        SELECT jsonb_agg(
          CASE
            WHEN report->>'kind' = 'claude' THEN jsonb_set(report, '{kind}', '"claude_code"')
            ELSE report
          END
        )
        FROM jsonb_array_elements(harnesses->'reports') AS report
      ), '[]'::jsonb)
    )
    WHERE harnesses ? 'reports'
      AND EXISTS (
        SELECT 1
        FROM jsonb_array_elements(harnesses->'reports') AS report
        WHERE report->>'kind' = 'claude'
      )
    """,
    """
    UPDATE workrooms
    SET default_agent_profile = 'claude_code'
    WHERE default_agent_profile = 'claude'
    """,
    """
    UPDATE room_events
    SET author_agent_profile = 'claude_code'
    WHERE author_agent_profile = 'claude'
    """,
    """
    UPDATE execution_requests
    SET target_agent_profile = 'claude_code',
        updated_at = now()
    WHERE target_agent_profile = 'claude'
    """,
    """
    UPDATE agent_switch_handoffs
    SET to_agent_profile = 'claude_code',
        updated_at = now()
    WHERE to_agent_profile = 'claude'
    """
  ]

  @doc "The exact statements `up/0` executes, in order."
  def statements, do: @up_statements

  def up do
    Enum.each(@up_statements, &execute/1)
  end

  def down do
    :ok
  end
end
