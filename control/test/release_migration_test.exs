defmodule SymmetryControl.ReleaseMigrationTest do
  use SymmetryControl.DataCase, async: false

  import ExUnit.CaptureLog

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.Release
  alias SymmetryControl.Repo
  alias SymmetryControl.TestSupport.ReleaseProbeRepo

  test "Release.migrate runs every migration through the resolved dynamic-auth configuration" do
    config = Repo.config()
    password = config[:password] || "postgres"
    token_path = Path.join(System.tmp_dir!(), "migrate-token-#{System.unique_integer([:positive])}")
    File.write!(token_path, password <> "\n")
    on_exit(fn -> File.rm(token_path) end)

    options =
      DatabaseConfig.repo_options(%{
        "DATABASE_URL" => "postgresql://#{config[:username]}@#{config[:hostname]}:#{config[:port]}/#{config[:database]}",
        "PGSSLMODE" => "disable",
        "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
        "SYMMETRY_DB_TOKEN_FILE" => token_path
      })

    previous_repos = Application.fetch_env!(:symmetry_control, :ecto_repos)
    Application.put_env(:symmetry_control, ReleaseProbeRepo, options)
    Application.put_env(:symmetry_control, :ecto_repos, [ReleaseProbeRepo])

    on_exit(fn ->
      Application.put_env(:symmetry_control, :ecto_repos, previous_repos)
      Application.delete_env(:symmetry_control, ReleaseProbeRepo)
    end)

    log =
      capture_log(fn ->
        Release.migrate()
      end)

    refute log =~ password
    assert ReleaseProbeRepo.config()[:configure] == options[:configure]
    refute Keyword.has_key?(ReleaseProbeRepo.config(), :ssl)

    assert %{rows: [[applied]]} = Ecto.Adapters.SQL.query!(Repo, "select count(*) from schema_migrations", [])
    expected = length(Path.wildcard(Application.app_dir(:symmetry_control, "priv/repo/migrations/*.exs")))
    assert applied == expected
    assert expected > 0
  end
end
