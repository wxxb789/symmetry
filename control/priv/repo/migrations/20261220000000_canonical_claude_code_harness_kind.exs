defmodule SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind do
  use Ecto.Migration

  # `claude` was retired as a HarnessKind alias in favour of `claude_code`. Rewrite every
  # stored harness identity so archived sessions, recall filters, workroom defaults, room
  # events, pending execution requests and switch handoffs agree with the closed contract
  # enum. Every statement is idempotent: once no row carries the alias it matches nothing.
  #
  # `execution_requests_cause_key` is unique on
  # (workroom_id, cause_event_seq, target_agent_profile, reconcile_attempt), so a legacy row
  # whose canonical `claude_code` sibling already holds that attempt moves to the next free
  # attempt slot instead of colliding or deleting dispatch history.
  @up_statements [
    # The unique index covers (instance_id, harness_kind, native_session_id), so a legacy row
    # that already has a canonical twin is dropped in favour of the canonical session.
    """
    DELETE FROM collected_sessions AS legacy
    USING collected_sessions AS canonical
    WHERE legacy.harness_kind = 'claude'
      AND canonical.harness_kind = 'claude_code'
      AND legacy.instance_id = canonical.instance_id
      AND legacy.native_session_id = canonical.native_session_id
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
    WITH legacy AS (
      SELECT e.id,
             row_number() OVER (
               PARTITION BY e.workroom_id, e.cause_event_seq
               ORDER BY e.reconcile_attempt
             ) AS slot,
             (
               SELECT max(c.reconcile_attempt)
               FROM execution_requests c
               WHERE c.workroom_id = e.workroom_id
                 AND c.cause_event_seq = e.cause_event_seq
                 AND c.target_agent_profile = 'claude_code'
             ) AS max_attempt
      FROM execution_requests e
      WHERE e.target_agent_profile = 'claude'
        AND EXISTS (
          SELECT 1
          FROM execution_requests c
          WHERE c.workroom_id = e.workroom_id
            AND c.cause_event_seq = e.cause_event_seq
            AND c.target_agent_profile = 'claude_code'
            AND c.reconcile_attempt = e.reconcile_attempt
        )
    )
    UPDATE execution_requests e
    SET target_agent_profile = 'claude_code',
        reconcile_attempt = legacy.max_attempt + legacy.slot,
        updated_at = now()
    FROM legacy
    WHERE e.id = legacy.id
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
