defmodule SymmetryControl.Archive.Retention.Worker do
  @moduledoc """
  Periodic Oban worker that enforces payload retention across all projects.
  """

  use Oban.Worker, queue: :archive, max_attempts: 3

  alias SymmetryControl.Archive.Retention

  @impl Oban.Worker
  def perform(%Oban.Job{args: args}) do
    case Retention.run_all(args || %{}) do
      {:ok, _result} -> :ok
      {:error, reason} -> {:error, reason}
    end
  end
end
