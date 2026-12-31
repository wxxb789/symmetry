defmodule SymmetryControl.Release do
  @moduledoc false

  alias SymmetryControl.SchemaIdentity

  require Logger

  @app :symmetry_control

  def migrate do
    load_app()

    for repo <- Application.fetch_env!(@app, :ecto_repos) do
      Logger.info(
        "running database migrations for #{inspect(repo)} (#{SymmetryControl.DatabaseConfig.describe(repo.config())})"
      )

      {:ok, _, _} =
        Ecto.Migrator.with_repo(repo, fn repo ->
          verify_schema!(repo)
          Ecto.Migrator.run(repo, :up, all: true)
        end)
    end
  end

  defp verify_schema!(repo) do
    case SchemaIdentity.check(repo) do
      {:error, :stale_schema} -> raise SchemaIdentity.message()
      {:error, reason} -> raise "cannot read the database schema identity: #{inspect(reason)}"
      _ok_or_empty -> :ok
    end
  end

  defp load_app do
    Application.load(@app)
  end
end
