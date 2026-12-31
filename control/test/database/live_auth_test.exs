defmodule SymmetryControl.DatabaseLiveAuthTest do
  @moduledoc """
  Provider passwords against the real PostgreSQL.

  async: false: creates cluster roles and starts `ProbeRepo`, outside any sandbox.
  """
  use ExUnit.Case, async: false

  alias Ecto.Adapters.SQL
  alias SymmetryControl.DatabaseAuth.Aws
  alias SymmetryControl.DatabaseConnection
  alias SymmetryControl.ProbeRepo
  alias SymmetryControl.Repo

  setup do
    server = Keyword.take(Repo.config(), [:hostname, :port, :database])
    admin_options = server ++ Keyword.take(Repo.config(), [:username, :password]) ++ [pool_size: 1]
    admin = start_supervised!({Postgrex, admin_options})
    role = "dyn_auth_#{System.os_time()}_#{System.unique_integer([:positive])}"
    file = Path.join(System.tmp_dir!(), role)

    on_exit(fn ->
      File.rm(file)
      {:ok, cleanup} = Postgrex.start_link(admin_options)
      Postgrex.query!(cleanup, "DROP ROLE IF EXISTS #{role}", [])
      GenServer.stop(cleanup)
    end)

    %{admin: admin, role: role, token_file: file, connection: server ++ [username: role]}
  end

  defp password!(context, verb, password),
    do: Postgrex.query!(context.admin, "#{verb} ROLE #{context.role} LOGIN PASSWORD '#{password}'", [])

  defp hooked(context, auth) do
    context.connection ++ [pool_size: 1, configure: {DatabaseConnection, :configure, [%{tls: nil, auth: auth}]}]
  end

  # The RDS token is the one token shape that is not an opaque word.
  test "an RDS IAM token authenticates a connection", context do
    now = System.system_time(:millisecond)
    auth = %{provider: :aws, region: "us-east-1", access_key_id: "AKIA", secret_access_key: "s", clock: fn -> now end}
    {:ok, %{token: token}} = Aws.fetch(auth, context.connection)
    password!(context, "CREATE", token)

    pool = start_supervised!({Postgrex, hooked(context, auth)}, id: :hooked)
    assert %{rows: [[role]]} = Postgrex.query!(pool, "SELECT current_user", [])
    assert role == context.role
  end

  test "new pool connections pick up a rotated token without a restart", context do
    File.write!(context.token_file, "token-one")
    password!(context, "CREATE", "token-one")

    auth = %{provider: :token_file, path: context.token_file}
    start_supervised!({ProbeRepo, hooked(context, auth) ++ [connection_listeners: {[self()], :probe}]})
    assert_receive {:connected, _, :probe}, 5_000

    password!(context, "ALTER", "token-two")
    File.write!(context.token_file, "token-two")
    SQL.disconnect_all(ProbeRepo, 0)
    SQL.query(ProbeRepo, "SELECT 1", [])

    assert_receive {:connected, _, :probe}, 5_000
    assert %{rows: [[role]]} = SQL.query!(ProbeRepo, "SELECT current_user", [])
    assert role == context.role
  end
end
