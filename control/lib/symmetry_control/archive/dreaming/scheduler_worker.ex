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
    %{rows: rows} =
      Repo.query!("""
      SELECT DISTINCT s.project_id::text
      FROM collected_sessions s
      JOIN collected_turns t ON t.session_id = s.id
      WHERE NOT s.is_quarantined
        AND s.outcome IN ('succeeded', 'failed', 'aborted')
        AND t.dream_committed_at IS NULL
        AND NOT t.is_quarantined
        AND NOT t.is_imported_seed
        AND t.payload_expired_at IS NULL
      """)

    Enum.each(List.flatten(rows), fn project_id ->
      _ = Dreaming.enqueue(project_id)
    end)

    :ok
  end
end
