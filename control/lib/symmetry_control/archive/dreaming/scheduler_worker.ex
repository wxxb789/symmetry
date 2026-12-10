defmodule SymmetryControl.Archive.Dreaming.SchedulerWorker do
  @moduledoc """
  Periodic Oban cron worker that enqueues project-scoped Dreaming runs for
  projects with eligible uncommitted turns.
  """

  use Oban.Worker, queue: :dreaming, max_attempts: 1

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Repo

  @impl Oban.Worker
  def perform(%Oban.Job{}) do
    idle_cutoff = Dreaming.adhoc_idle_cutoff()

    %{rows: rows} =
      Repo.query!(
        """
        SELECT DISTINCT s.project_id::text
        FROM collected_sessions s
        JOIN collected_turns t ON t.session_id = s.id
        WHERE NOT s.is_quarantined
          AND s.origin_kind = 'human'
          AND (
            s.outcome IN ('succeeded', 'failed', 'aborted')
            OR (s.origin = 'local_adhoc' AND s.outcome IS NULL AND s.last_activity_at <= $1)
          )
          AND t.dream_committed_at IS NULL
          AND NOT t.is_quarantined
          AND NOT t.is_imported_seed
          AND t.payload_expired_at IS NULL
        """,
        [idle_cutoff]
      )

    Enum.each(List.flatten(rows), fn project_id ->
      _ = Dreaming.enqueue(project_id)
    end)

    :ok
  end
end
