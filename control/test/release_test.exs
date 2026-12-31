defmodule SymmetryControl.ReleaseTest do
  # async: false - swaps :ecto_repos and the global Logger level.
  use ExUnit.Case, async: false

  import ExUnit.CaptureLog
  import SymmetryControl.TestEnv

  alias Ecto.Adapters.Postgres
  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.ProbeRepo
  alias SymmetryControl.Release

  @tag :tmp_dir
  test "migrate applies the baseline to an empty database through dynamic auth, without logging the password",
       %{tmp_dir: dir} do
    config = SymmetryControl.Repo.config()
    database = "#{config[:database]}_release"
    server = Keyword.take(config, [:username, :password, :hostname, :port]) ++ [database: database]
    _ = Postgres.storage_down(server)
    :ok = Postgres.storage_up(server)
    on_exit(fn -> :ok = Postgres.storage_down(server) end)

    token_file = Path.join(dir, "token")
    File.write!(token_file, config[:password] <> "\n")

    options =
      DatabaseConfig.repo_options(%{
        "DATABASE_URL" => "postgresql://#{config[:username]}@#{config[:hostname]}:#{config[:port]}/#{database}",
        "PGSSLMODE" => "disable",
        "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
        "SYMMETRY_DB_TOKEN_FILE" => token_file
      })

    put_env(ProbeRepo, Keyword.put(options, :priv, "priv/repo"))
    put_env(:ecto_repos, [ProbeRepo])
    level = Logger.level()
    Logger.configure(level: :info)
    on_exit(fn -> Logger.configure(level: level) end)

    # The `mix test` alias may already have loaded the migration modules into this VM.
    conflicts = Code.get_compiler_option(:ignore_module_conflict)
    Code.put_compiler_option(:ignore_module_conflict, true)
    on_exit(fn -> Code.put_compiler_option(:ignore_module_conflict, conflicts) end)

    log = capture_log(fn -> Release.migrate() end)

    assert log =~ "running database migrations"
    refute log =~ config[:password]
    assert ProbeRepo.config()[:configure] == options[:configure]
    refute Keyword.has_key?(ProbeRepo.config(), :ssl)

    {:ok, %{rows: [[applied]]}, _} =
      Ecto.Migrator.with_repo(ProbeRepo, & &1.query!("SELECT count(*) FROM schema_migrations"))

    assert applied == length(Path.wildcard(Application.app_dir(:symmetry_control, "priv/repo/migrations/*.exs")))
    assert applied > 0

    # The same baseline migrates again; any other one is refused instead of silently skipped.
    capture_log(fn -> Release.migrate() end)

    stale = [
      "UPDATE schema_identity SET fingerprint = 'another-baseline'",
      "DROP TABLE schema_identity"
    ]

    for change <- stale do
      {:ok, _, _} = Ecto.Migrator.with_repo(ProbeRepo, & &1.query!(change))

      capture_log(fn ->
        assert_raise RuntimeError, ~r/drop and re-create the database/, fn -> Release.migrate() end
      end)
    end
  end
end
