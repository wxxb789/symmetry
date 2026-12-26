defmodule SymmetryControl.Runs.ExpiryWorker do
  @moduledoc """
  Periodic Oban reaper that ends non-ended Runs strictly beyond
  `lease_expires_at + 8 minutes` without releasing writer occupancy.
  """

  use Oban.Worker, queue: :runs, max_attempts: 3

  alias SymmetryControl.Runs

  @impl Oban.Worker
  def perform(%Oban.Job{}) do
    _ = Runs.expire_overdue_runs()
    :ok
  end
end
