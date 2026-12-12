defmodule SymmetryControl.Health do
  @moduledoc false

  @readiness_query "SELECT 1"
  @readiness_timeout_ms 2_000

  @spec ready?() :: :ok | {:error, term()}
  def ready? do
    case Ecto.Adapters.SQL.query(SymmetryControl.Repo, @readiness_query, [], timeout: @readiness_timeout_ms) do
      {:ok, %{rows: [[1]]}} -> :ok
      {:ok, %{rows: rows}} -> {:error, {:unexpected_rows, rows}}
      {:error, reason} -> {:error, reason}
    end
  rescue
    error -> {:error, error}
  catch
    :exit, reason -> {:error, {:exit, reason}}
  end
end
