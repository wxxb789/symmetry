defmodule SymmetryControl.Repo.Migrations.CanonicalClaudeCodeHarnessKind do
  use Ecto.Migration

  # `claude` was retired as a HarnessKind alias in favour of `claude_code`. Rewrite every
  # stored harness identity so archived sessions, recall filters and fleet reports agree
  # with the closed contract enum. Both statements are idempotent: once no row carries the
  # alias the UPDATE matches nothing and the guard DELETE for the unique index is empty.
  def up do
    # The unique index covers (instance_id, harness_kind, native_session_id), so a legacy row
    # that already has a canonical twin is dropped in favour of the canonical session.
    execute("""
    DELETE FROM collected_sessions AS legacy
    USING collected_sessions AS canonical
    WHERE legacy.harness_kind = 'claude'
      AND canonical.harness_kind = 'claude_code'
      AND legacy.instance_id = canonical.instance_id
      AND legacy.native_session_id = canonical.native_session_id
    """)

    execute("""
    UPDATE collected_sessions
    SET harness_kind = 'claude_code'
    WHERE harness_kind = 'claude'
    """)

    execute("""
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
    """)
  end

  def down do
    :ok
  end
end
