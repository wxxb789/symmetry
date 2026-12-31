defmodule SymmetryControl.Health do
  @moduledoc false

  alias SymmetryControl.SchemaIdentity

  require Logger

  @readiness_timeout_ms 2_000

  @spec ready?() :: :ok | {:error, term()}
  def ready? do
    case SchemaIdentity.check(SymmetryControl.Repo, timeout: @readiness_timeout_ms) do
      :ok ->
        :ok

      {:error, reason} when reason != :stale_schema ->
        {:error, reason}

      _stale_or_empty ->
        Logger.error(SchemaIdentity.message())
        {:error, :stale_schema}
    end
  rescue
    error -> {:error, error}
  catch
    :exit, reason -> {:error, {:exit, reason}}
  end
end
