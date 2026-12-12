defmodule SymmetryControl.Release do
  @moduledoc false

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
          Ecto.Migrator.run(repo, :up, all: true)
        end)
    end
  end

  defp load_app do
    Application.load(@app)
  end
end
