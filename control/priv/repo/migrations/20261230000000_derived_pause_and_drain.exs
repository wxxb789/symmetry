defmodule SymmetryControl.Repo.Migrations.DerivedPauseAndDrain do
  use Ecto.Migration

  @unresolved_intent_states "'dispatch_admitted', 'running', 'potentially_issued', 'unknown_needs_readback'"
  @unresolved_pr_states "'dispatch_admitted', 'potentially_issued', 'unknown_needs_readback'"

  def up do
    create table(:run_legacy_retirements, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :restrict), primary_key: true
      add :worktree_id, :uuid
      add :task_id, :uuid
      add :source, :text, null: false, default: "legacy_retired"
      add :retired_at, :timestamptz, null: false
    end

    create constraint(:run_legacy_retirements, :run_legacy_retirements_source_check,
             check: "source = 'legacy_retired'"
           )

    create table(:worktree_reconcile_requests, primary_key: false) do
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :worktree_id, references(:worktrees, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :local_worktree_id, :text, null: false
      add :reason, :text, null: false
      add :reported_owner_run_id, :uuid
      add :authoritative_owner_run_id, :uuid
      add :requested_at, :timestamptz, null: false
      add :resolved_at, :timestamptz
    end

    create constraint(:worktree_reconcile_requests, :worktree_reconcile_requests_reason_check,
             check:
               "reason IN ('control_occupied_daemon_unclaimed', 'daemon_claimed_control_unoccupied', 'owner_mismatch')"
           )

    create index(:worktree_reconcile_requests, [:instance_id, :resolved_at])

    flush()

    execute("""
    INSERT INTO run_legacy_retirements (run_id, worktree_id, task_id, source, retired_at)
    SELECT r.id,
           COALESCE(
             r.admission_worktree_id,
             (SELECT c.worktree_id FROM worktree_claims c
               WHERE c.owner_run_id = r.id OR c.fenced_until_stop_of_run_id = r.id
               ORDER BY c.updated_at DESC LIMIT 1),
             t.worktree_id
           ),
           t.id,
           'legacy_retired',
           now()
      FROM runs r
      LEFT JOIN execution_requests e ON e.id = r.execution_request_id
      LEFT JOIN workrooms wr ON wr.id = e.workroom_id
      LEFT JOIN tasks t ON t.id = COALESCE(e.task_id, wr.task_id)
     WHERE r.access_mode = 'writer'
       AND r.admission_worktree_id IS NULL
       AND r.state NOT IN ('claimed', 'running', 'stopping')
       AND NOT EXISTS (SELECT 1 FROM leases l WHERE l.run_id = r.id AND l.expires_at >= now())
       AND NOT EXISTS (
         SELECT 1 FROM worktree_claims c
          WHERE c.owner_run_id = r.id OR c.fenced_until_stop_of_run_id = r.id
       )
       AND NOT EXISTS (
         SELECT 1 FROM agent_switch_handoffs h
          WHERE (h.from_run_id = r.id OR h.task_id = t.id)
            AND h.state NOT IN ('completed', 'aborted', 'superseded')
       )
       AND NOT EXISTS (
         SELECT 1 FROM worktree_relay_transfers tr
          WHERE tr.task_id = t.id AND tr.state IN ('reserved', 'rolling_back')
       )
       AND NOT EXISTS (
         SELECT 1 FROM gdd_stage_intents g
          WHERE (g.admitted_run_id = r.id OR g.task_id = t.id)
            AND g.state IN (#{@unresolved_intent_states})
       )
       AND NOT EXISTS (
         SELECT 1 FROM pr_review_requests p
          WHERE p.task_id = t.id AND p.state IN (#{@unresolved_pr_states})
       )
       AND NOT EXISTS (SELECT 1 FROM run_stops s WHERE s.run_id = r.id)
       AND NOT EXISTS (SELECT 1 FROM run_stops_legacy sl WHERE sl.run_id = r.id)
       AND NOT EXISTS (SELECT 1 FROM run_no_launch_stops n WHERE n.run_id = r.id)
       AND NOT EXISTS (SELECT 1 FROM run_admin_stops a WHERE a.run_id = r.id)
       AND NOT EXISTS (SELECT 1 FROM run_legacy_retirements lr WHERE lr.run_id = r.id)
    """)

    flush()

    execute("""
    CREATE VIEW protocol_run_resolutions AS
    SELECT run_id FROM run_stops
    UNION
    SELECT run_id FROM run_stops_legacy
    UNION
    SELECT run_id FROM run_no_launch_stops
    UNION
    SELECT run_id FROM run_admin_stops
    UNION
    SELECT run_id FROM run_legacy_retirements
    """)

    execute("""
    CREATE VIEW protocol_unstopped_writer_runs AS
    SELECT r.id AS run_id,
           COALESCE(e.task_id, wr.task_id) AS task_id,
           r.instance_id,
           r.state,
           l.expires_at,
           r.admission_worktree_id,
           t.worktree_id AS task_worktree_id,
           t.host_instance_id AS task_host_instance_id
      FROM runs r
      LEFT JOIN execution_requests e ON e.id = r.execution_request_id
      LEFT JOIN workrooms wr ON wr.id = e.workroom_id
      LEFT JOIN tasks t ON t.id = COALESCE(e.task_id, wr.task_id)
      LEFT JOIN leases l ON l.run_id = r.id
     WHERE r.access_mode = 'writer'
       AND NOT EXISTS (
         SELECT 1 FROM protocol_run_resolutions res WHERE res.run_id = r.id
       )
    """)

    execute("""
    CREATE VIEW protocol_live_runs AS
    SELECT r.id AS run_id,
           r.execution_request_id,
           COALESCE(e.task_id, wr.task_id) AS task_id,
           r.instance_id,
           r.state,
           r.generation,
           r.access_mode,
           l.expires_at AS lease_expires_at
      FROM runs r
      LEFT JOIN execution_requests e ON e.id = r.execution_request_id
      LEFT JOIN workrooms wr ON wr.id = e.workroom_id
      JOIN leases l ON l.run_id = r.id
     WHERE r.state IN ('claimed', 'running', 'stopping')
       AND l.expires_at >= now()
    """)

    execute("""
    CREATE VIEW protocol_pause_satisfied_tasks AS
    SELECT t.id AS task_id, t.host_instance_id, t.worktree_id
      FROM tasks t
     WHERE NOT EXISTS (
       SELECT 1 FROM protocol_unstopped_writer_runs u WHERE u.task_id = t.id
     )
    """)

    execute("""
    CREATE VIEW protocol_occupied_worktrees AS
    WITH candidates AS (
      SELECT u.instance_id, u.admission_worktree_id AS worktree_id, u.run_id, u.task_id
        FROM protocol_unstopped_writer_runs u
       WHERE u.admission_worktree_id IS NOT NULL
      UNION
      SELECT c.instance_id, c.worktree_id, u.run_id, u.task_id
        FROM protocol_unstopped_writer_runs u
        JOIN worktree_claims c
          ON c.owner_run_id = u.run_id OR c.fenced_until_stop_of_run_id = u.run_id
      UNION
      SELECT u.instance_id, u.task_worktree_id, u.run_id, u.task_id
        FROM protocol_unstopped_writer_runs u
       WHERE u.admission_worktree_id IS NULL
         AND u.task_worktree_id IS NOT NULL
         AND u.task_host_instance_id = u.instance_id
         AND NOT EXISTS (
           SELECT 1 FROM worktree_claims c2
            WHERE c2.owner_run_id = u.run_id OR c2.fenced_until_stop_of_run_id = u.run_id
         )
    )
    SELECT DISTINCT instance_id, worktree_id, run_id AS owner_run_id, task_id
      FROM candidates
    """)

    execute("""
    CREATE VIEW protocol_resume_allowed_tasks AS
    SELECT t.id AS task_id, t.host_instance_id, t.worktree_id
      FROM tasks t
     WHERE NOT EXISTS (
             SELECT 1 FROM protocol_unstopped_writer_runs u WHERE u.task_id = t.id
           )
       AND NOT EXISTS (
             SELECT 1 FROM protocol_live_runs l
              WHERE l.task_id = t.id AND l.access_mode = 'writer'
           )
       AND (
             t.worktree_id IS NULL OR NOT EXISTS (
               SELECT 1 FROM protocol_occupied_worktrees o WHERE o.worktree_id = t.worktree_id
             )
           )
       AND NOT EXISTS (
             SELECT 1 FROM gdd_stage_intents g
              WHERE g.task_id = t.id AND g.state IN (#{@unresolved_intent_states})
           )
       AND NOT EXISTS (
             SELECT 1 FROM pr_review_requests p
              WHERE p.task_id = t.id AND p.state IN (#{@unresolved_pr_states})
           )
    """)

    execute("""
    CREATE VIEW protocol_drain_residuals AS
    WITH counts AS (
      SELECT
        (SELECT count(*) FROM protocol_live_runs) AS live_runs,
        (SELECT count(*) FROM (
           SELECT DISTINCT instance_id, worktree_id FROM protocol_occupied_worktrees
         ) occupied) AS occupied_worktrees,
        (SELECT count(*) FROM worktree_claims
          WHERE owner_run_id IS NOT NULL
             OR fenced_until_stop_of_run_id IS NOT NULL
             OR active_switch_id IS NOT NULL) AS open_claims,
        (SELECT count(*) FROM tasks t
          WHERE NOT EXISTS (
            SELECT 1 FROM protocol_pause_satisfied_tasks p WHERE p.task_id = t.id
          )) AS pausing_tasks,
        (SELECT count(*) FROM agent_switch_handoffs
          WHERE state NOT IN ('completed', 'aborted', 'superseded')) AS active_switch_handoffs,
        (SELECT count(*) FROM worktree_relay_transfers
          WHERE state IN ('reserved', 'rolling_back')) AS active_relay_transfers,
        (SELECT count(*) FROM gdd_stage_intents
          WHERE state IN (#{@unresolved_intent_states})) AS unsettled_gdd_intents,
        (SELECT count(*) FROM pr_review_requests
          WHERE state IN (#{@unresolved_pr_states})) AS unsettled_pr_reviews
    )
    SELECT live_runs,
           occupied_worktrees,
           open_claims,
           pausing_tasks,
           active_switch_handoffs,
           active_relay_transfers,
           unsettled_gdd_intents,
           unsettled_pr_reviews,
           (live_runs = 0 AND occupied_worktrees = 0 AND open_claims = 0 AND pausing_tasks = 0 AND
            active_switch_handoffs = 0 AND active_relay_transfers = 0 AND
            unsettled_gdd_intents = 0 AND unsettled_pr_reviews = 0) AS control_drained
      FROM counts
    """)

    alter table(:tasks) do
      remove :pausing_until_stop_of_run_id
      remove :pausing_until_stop_of_launch_id
    end
  end

  def down do
    raise "derived pause/drain retirement and pause-target removal cannot be rolled back without discarding facts"
  end
end
