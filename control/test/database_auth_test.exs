defmodule SymmetryControl.DatabaseAuthTest do
  use SymmetryControl.DataCase, async: false

  alias Ecto.Adapters.SQL
  alias SymmetryControl.DatabaseAuth
  alias SymmetryControl.DatabaseAuth.Aws
  alias SymmetryControl.DatabaseAuth.AwsSigV4
  alias SymmetryControl.DatabaseAuth.Azure
  alias SymmetryControl.DatabaseAuth.Error
  alias SymmetryControl.DatabaseAuth.Gcp
  alias SymmetryControl.DatabaseAuth.Http
  alias SymmetryControl.DatabaseAuth.TokenFile
  alias SymmetryControl.DatabaseConnection
  alias SymmetryControl.TestSupport.FakeTokenServer
  alias SymmetryControl.TestSupport.ReleaseProbeRepo

  @now_key {__MODULE__, :now}
  @aws_secret "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"

  setup do
    :persistent_term.put(@now_key, 0)
    :ok
  end

  defp clock, do: fn -> :persistent_term.get(@now_key, 0) end

  defp token_url(server), do: "http://127.0.0.1:#{server.port}/token"

  describe "token providers" do
    test "token_file reads rotated contents and derives JWT expiry" do
      path = Path.join(System.tmp_dir!(), "db-token-#{System.unique_integer([:positive])}")
      File.write!(path, "first-token\n")
      on_exit(fn -> File.rm(path) end)

      auth = %{provider: :token_file, path: path}
      assert {:ok, %{token: "first-token", expires_at: nil}} = TokenFile.fetch(auth, [])

      File.write!(path, jwt(2_000))
      assert {:ok, %{token: token, expires_at: 2_000_000}} = TokenFile.fetch(auth, [])
      assert token == String.trim(File.read!(path))

      File.write!(path, "   \n")
      assert {:error, "database token file is empty"} = TokenFile.fetch(auth, [])

      assert {:error, "database token file is unreadable"} =
               TokenFile.fetch(%{provider: :token_file, path: Path.join(Path.dirname(path), "absent")}, [])
    end

    test "HTTP tokens are cached until the refresh margin and then refreshed" do
      :persistent_term.put(@now_key, 1_000_000)
      server = FakeTokenServer.start(token: "http-token-1", expires_in: 60)

      auth = %{
        provider: :http,
        url: token_url(server),
        clock: clock(),
        refresh_margin_ms: 0
      }

      assert {:ok, "http-token-1"} = DatabaseAuth.token(:http, auth, [])
      assert {:ok, "http-token-1"} = DatabaseAuth.token(:http, auth, [])
      assert FakeTokenServer.state(server).hits == 1

      FakeTokenServer.update(server, &%{&1 | token: "http-token-2"})
      :persistent_term.put(@now_key, 1_060_001)

      assert {:ok, "http-token-2"} = DatabaseAuth.token(:http, auth, [])
      assert FakeTokenServer.state(server).hits == 2
    end

    test "concurrent misses on the same cache key invoke the provider only once" do
      :persistent_term.put(@now_key, 2_000_000)
      parent = self()
      token = "concurrent-token-#{System.unique_integer([:positive])}"

      server =
        FakeTokenServer.start(
          token: token,
          expires_in: 600,
          on_request: fn _state ->
            send(parent, {:provider_entered, self()})

            receive do
              :release_provider -> :ok
            after
              5_000 -> :ok
            end
          end
        )

      auth = %{
        provider: :http,
        url: token_url(server),
        clock: clock(),
        refresh_margin_ms: 0
      }

      connection = [hostname: "db.internal", port: 5432, username: "concurrent_user"]

      task_one = Task.async(fn -> DatabaseAuth.token(:http, auth, connection) end)
      assert_receive {:provider_entered, handler_pid}, 2_000

      task_two = Task.async(fn -> DatabaseAuth.token(:http, auth, connection) end)
      refute_receive {:provider_entered, _other_pid}, 150

      send(handler_pid, :release_provider)

      assert {:ok, ^token} = Task.await(task_one, 5_000)
      assert {:ok, ^token} = Task.await(task_two, 5_000)
      assert FakeTokenServer.state(server).hits == 1
    end

    test "expired provider tokens are never cached" do
      :persistent_term.put(@now_key, 1_700_000_000_000)
      token = "expired-#{System.unique_integer([:positive])}"
      server = FakeTokenServer.start(token: token, expires_in: nil, expires_on: 1)

      auth = %{
        provider: :http,
        url: token_url(server),
        clock: clock(),
        refresh_margin_ms: 0
      }

      assert {:ok, ^token} = DatabaseAuth.token(:http, auth, [])

      refute Enum.any?(:ets.tab2list(:symmetry_database_auth_cache), fn {_key, cached, _expires_at} ->
               cached == token
             end)

      assert {:ok, ^token} = DatabaseAuth.token(:http, auth, [])
      assert FakeTokenServer.state(server).hits == 2
    end

    test "the token cache is owned by the supervised cache process" do
      assert :ets.info(:symmetry_database_auth_cache, :owner) ==
               Process.whereis(SymmetryControl.DatabaseAuth.Cache)
    end

    test "HTTP failures fail closed without response bodies" do
      server = FakeTokenServer.start(status: 500)
      assert {:error, "token endpoint returned HTTP 500"} = Http.fetch(%{provider: :http, url: token_url(server)}, [])

      malformed = FakeTokenServer.start(token: "token", expires_in: "soon")

      assert {:error, "token endpoint expires_in is not a positive integer"} =
               Http.fetch(%{provider: :http, url: token_url(malformed), clock: clock()}, [])

      empty = FakeTokenServer.start(token: "")

      assert {:error, "token endpoint response has no bearer token"} =
               Http.fetch(%{provider: :http, url: token_url(empty)}, [])

      redirect_target = FakeTokenServer.start(token: "redirected-token", expires_in: 60)
      redirecting = FakeTokenServer.start(status: 302, redirect_to: token_url(redirect_target))

      assert {:error, "token endpoint returned HTTP 302"} =
               Http.fetch(%{provider: :http, url: token_url(redirecting)}, [])

      assert FakeTokenServer.state(redirect_target).hits == 0
    end

    test "Azure managed identity and workload identity acquire tokens with the expected requests" do
      server = FakeTokenServer.start(token: "azure-mi-token", expires_in: 120)
      base = "http://127.0.0.1:#{server.port}"

      auth = %{
        provider: :azure,
        tenant_id: "tenant-id",
        client_id: "client-id",
        federated_token_file: nil,
        authority_url: base,
        imds_url: base,
        clock: clock(),
        refresh_margin_ms: 0
      }

      assert {:ok, %{token: "azure-mi-token", expires_at: 120_000}} = Azure.fetch(auth, [])
      state = FakeTokenServer.state(server)
      assert state.last_path =~ "/metadata/identity/oauth2/token"
      query = URI.decode_query(state.last_query)
      assert query["api-version"] == "2018-02-01"
      assert query["resource"] == "https://ossrdbms-aad.database.windows.net"
      assert query["client_id"] == "client-id"
      assert {"metadata", "true"} in state.last_headers

      # System-assigned managed identity omits client_id from the IMDS query
      assert {:ok, %{token: "azure-mi-token"}} = Azure.fetch(%{auth | client_id: nil, tenant_id: nil}, [])
      system_query = URI.decode_query(FakeTokenServer.state(server).last_query)
      refute Map.has_key?(system_query, "client_id")

      # Trailing slash on imds_url does not produce double slashes
      assert {:ok, %{token: "azure-mi-token"}} = Azure.fetch(%{auth | imds_url: base <> "/"}, [])
      assert FakeTokenServer.state(server).last_path == "/metadata/identity/oauth2/token"

      assertion_file = Path.join(System.tmp_dir!(), "azure-assertion-#{System.unique_integer([:positive])}")
      File.write!(assertion_file, "assertion-token\n")
      on_exit(fn -> File.rm(assertion_file) end)

      workload = %{auth | federated_token_file: assertion_file}

      assert {:ok, %{token: "azure-mi-token"}} = Azure.fetch(workload, [])
      state = FakeTokenServer.state(server)
      assert state.last_path == "/tenant-id/oauth2/v2.0/token"
      assert Enum.count(state.last_headers, fn {name, _value} -> name == "content-type" end) == 1
      body = URI.decode_query(state.last_body)
      assert body["client_assertion"] == "assertion-token"
      assert body["grant_type"] == "client_credentials"
      assert body["scope"] == "https://ossrdbms-aad.database.windows.net/.default"

      assert {:error, "Azure federated token file is unreadable"} =
               Azure.fetch(%{workload | federated_token_file: "/nonexistent/assertion"}, [])

      assert {:error, "Azure tenant id contains unsupported characters"} =
               Azure.fetch(%{workload | tenant_id: "tenant/../escape"}, [])
    end

    test "GCP metadata tokens include the metadata flavor header" do
      server = FakeTokenServer.start(token: "gcp-token", expires_in: 30)
      base = "http://127.0.0.1:#{server.port}"

      auth = %{provider: :gcp, metadata_url: base, service_account: "default", clock: clock(), refresh_margin_ms: 0}

      assert {:ok, %{token: "gcp-token", expires_at: 30_000}} = Gcp.fetch(auth, [])
      state = FakeTokenServer.state(server)
      assert state.last_path == "/computeMetadata/v1/instance/service-accounts/default/token"
      assert {"metadata-flavor", "Google"} in state.last_headers
    end
  end

  describe "AWS RDS IAM tokens" do
    test "SigV4 presigning matches the AWS S3 documented example with UNSIGNED-PAYLOAD" do
      query =
        AwsSigV4.presign(%{
          host: "examplebucket.s3.amazonaws.com",
          path: "/test.txt",
          query: [],
          service: "s3",
          region: "us-east-1",
          access_key_id: "AKIAIOSFODNN7EXAMPLE",
          secret_access_key: @aws_secret,
          session_token: nil,
          datetime: ~U[2013-05-24 00:00:00Z],
          expires: 86_400,
          payload_hash: AwsSigV4.unsigned_payload()
        })

      assert query =~ "X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
    end

    test "RDS IAM auth token matches the official AWS CLI generate-db-auth-token test vector" do
      # Official vector from aws/aws-cli tests/functional/rds/test_generate_db_auth_token.py
      :persistent_term.put(@now_key, DateTime.to_unix(~U[2016-11-07 17:39:33Z], :millisecond))

      auth = %{
        provider: :aws,
        region: "us-east-1",
        access_key_id: "access_key",
        secret_access_key: "secret_key",
        session_token: nil,
        clock: clock()
      }

      connection = [hostname: "host.us-east-1.amazonaws.com", port: 3306, username: "mySQLUser"]
      assert {:ok, %{token: token}} = Aws.fetch(auth, connection)
      refute String.starts_with?(token, "https://")
      assert String.starts_with?(token, "host.us-east-1.amazonaws.com:3306/?")
      assert token =~ "X-Amz-Signature=87ab58107ef49f1c311a412f98b7f976b0b5152ffb559f0d36c6c9a0c5e0e362"
    end

    test "RDS tokens name the connect action, database user, port and 15 minute expiry" do
      :persistent_term.put(@now_key, 1_700_000_000_000)

      auth = %{
        provider: :aws,
        region: "eu-west-1",
        access_key_id: "AKIAEXAMPLE",
        secret_access_key: @aws_secret,
        session_token: "session-token",
        clock: clock()
      }

      connection = [hostname: "db.rds.amazonaws.com", port: 5432, username: "symmetry"]

      assert {:ok, %{token: token, expires_at: 1_700_000_900_000}} = Aws.fetch(auth, connection)
      assert String.starts_with?(token, "db.rds.amazonaws.com:5432/?Action=connect&DBUser=symmetry")
      refute String.starts_with?(token, "https://")
      assert token =~ "X-Amz-Expires=900"
      assert token =~ "X-Amz-Security-Token=session-token"
      refute token =~ @aws_secret
    end

    test "AWS cache entries are isolated per database endpoint and username" do
      :persistent_term.put(@now_key, 1_700_000_000_000)

      auth = %{
        provider: :aws,
        region: "us-east-1",
        access_key_id: "AKIAEXAMPLE",
        secret_access_key: @aws_secret,
        clock: clock()
      }

      assert {:ok, token_a} =
               DatabaseAuth.token(:aws, auth, hostname: "db-a.rds.amazonaws.com", port: 5432, username: "user_a")

      assert {:ok, token_b} =
               DatabaseAuth.token(:aws, auth, hostname: "db-b.rds.amazonaws.com", port: 5432, username: "user_b")

      assert String.starts_with?(token_a, "db-a.rds.amazonaws.com:5432/?")
      assert String.starts_with?(token_b, "db-b.rds.amazonaws.com:5432/?")
      assert token_a != token_b
    end

    test "AWS cache entries follow rotated environment credentials" do
      :persistent_term.put(@now_key, 1_700_000_000_000)
      names = ["AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"]
      previous = Enum.map(names, fn name -> {name, System.get_env(name)} end)

      on_exit(fn ->
        Enum.each(previous, fn
          {name, nil} -> System.delete_env(name)
          {name, value} -> System.put_env(name, value)
        end)
      end)

      System.put_env("AWS_ACCESS_KEY_ID", "AKIAONE")
      System.put_env("AWS_SECRET_ACCESS_KEY", "secret-one")
      System.delete_env("AWS_SESSION_TOKEN")

      auth = %{
        provider: :aws,
        region: "us-east-1",
        access_key_id: "",
        secret_access_key: "",
        clock: clock()
      }

      connection = [hostname: "db.rds.amazonaws.com", port: 5432, username: "symmetry"]

      assert {:ok, first} = DatabaseAuth.token(:aws, auth, connection)
      assert first =~ "AKIAONE"

      System.put_env("AWS_ACCESS_KEY_ID", "AKIATWO")
      System.put_env("AWS_SECRET_ACCESS_KEY", "secret-two")

      assert {:ok, second} = DatabaseAuth.token(:aws, auth, connection)
      assert second =~ "AKIATWO"
      refute first == second
    end

    test "missing credentials and unresolved hosts fail closed without secrets" do
      connection = [hostname: "db.rds.amazonaws.com", port: 5432, username: "symmetry"]
      missing_auth = %{provider: :aws, region: "us-east-1", access_key_id: "", secret_access_key: ""}

      previous = {System.get_env("AWS_ACCESS_KEY_ID"), System.get_env("AWS_SECRET_ACCESS_KEY")}
      System.delete_env("AWS_ACCESS_KEY_ID")
      System.delete_env("AWS_SECRET_ACCESS_KEY")

      on_exit(fn ->
        {access_key, secret_key} = previous
        if access_key, do: System.put_env("AWS_ACCESS_KEY_ID", access_key)
        if secret_key, do: System.put_env("AWS_SECRET_ACCESS_KEY", secret_key)
      end)

      assert {:error, message} = Aws.fetch(missing_auth, connection)
      assert message =~ "AWS_ACCESS_KEY_ID"

      with_credentials = %{missing_auth | access_key_id: "AKIAEXAMPLE", secret_access_key: @aws_secret}
      assert {:error, message} = Aws.fetch(with_credentials, hostname: "db.rds.amazonaws.com")
      refute message =~ @aws_secret
    end
  end

  describe "per-connection configuration" do
    test "every provider mode resolves an initial password through the shared hook" do
      server = FakeTokenServer.start(token: "hooked-token", expires_in: 600)
      base = "http://127.0.0.1:#{server.port}"
      token_path = Path.join(System.tmp_dir!(), "hook-token-#{System.unique_integer([:positive])}")
      File.write!(token_path, "file-token\n")
      on_exit(fn -> File.rm(token_path) end)

      options = [hostname: "db.internal", port: 5432, username: "symmetry"]

      providers = [
        {%{provider: :token_file, path: token_path}, "file-token"},
        {%{provider: :http, url: base <> "/token", clock: clock(), refresh_margin_ms: 0}, "hooked-token"},
        {%{
           provider: :azure,
           tenant_id: "tenant",
           client_id: "client",
           federated_token_file: nil,
           authority_url: base,
           imds_url: base,
           clock: clock(),
           refresh_margin_ms: 0
         }, "hooked-token"},
        {%{
           provider: :gcp,
           metadata_url: base,
           service_account: "default",
           clock: clock(),
           refresh_margin_ms: 0
         }, "hooked-token"},
        {%{
           provider: :aws,
           region: "us-east-1",
           access_key_id: "AKIAEXAMPLE",
           secret_access_key: @aws_secret,
           clock: clock()
         }, :aws}
      ]

      for {auth, expected} <- providers do
        configured = DatabaseConnection.configure(options, %{tls: nil, auth: auth})
        assert is_list(configured)

        case expected do
          :aws -> assert String.starts_with?(configured[:password], "db.internal:5432/?Action=connect")
          token -> assert configured[:password] == token
        end
      end
    end

    test "provider failures return an exception without the token or credentials" do
      failing = %{provider: :http, url: "http://127.0.0.1:1/token"}

      assert {:error, %Error{message: message}} = DatabaseConnection.configure([], %{tls: nil, auth: failing})
      assert message == "token endpoint request failed"
      refute message =~ "127.0.0.1"
    end
  end

  describe "live PostgreSQL credential acquisition" do
    test "every provider mode authenticates an initial connection with its resolved token" do
      config = SymmetryControl.Repo.config()

      admin_options =
        Keyword.take(config, [:hostname, :port, :username, :password, :database, :socket, :socket_dir]) ++
          [pool_size: 1, log: false]

      admin = start_admin!(admin_options)

      token_path = Path.join(System.tmp_dir!(), "provider-token-#{System.unique_integer([:positive])}")
      File.write!(token_path, "file-token\n")
      on_exit(fn -> File.rm(token_path) end)

      :persistent_term.put(@now_key, 1_700_000_000_000)
      http_server = FakeTokenServer.start(token: "http-token", expires_in: 3_600)
      azure_server = FakeTokenServer.start(token: "azure-token", expires_in: 3_600)
      gcp_server = FakeTokenServer.start(token: "gcp-token", expires_in: 3_600)
      base = fn server -> "http://127.0.0.1:#{server.port}" end

      aws_auth = %{
        provider: :aws,
        region: "us-east-1",
        access_key_id: "AKIAEXAMPLE",
        secret_access_key: @aws_secret,
        clock: clock()
      }

      providers = [
        {:token_file, %{provider: :token_file, path: token_path}, fn _connection -> "file-token" end},
        {:http, %{provider: :http, url: base.(http_server) <> "/token", clock: clock(), refresh_margin_ms: 0},
         fn _connection -> "http-token" end},
        {:azure,
         %{
           provider: :azure,
           tenant_id: "tenant",
           client_id: "client",
           federated_token_file: nil,
           authority_url: base.(azure_server),
           imds_url: base.(azure_server),
           clock: clock(),
           refresh_margin_ms: 0
         }, fn _connection -> "azure-token" end},
        {:gcp,
         %{
           provider: :gcp,
           metadata_url: base.(gcp_server),
           service_account: "default",
           clock: clock(),
           refresh_margin_ms: 0
         }, fn _connection -> "gcp-token" end},
        {:aws, aws_auth,
         fn connection ->
           {:ok, %{token: token}} = Aws.fetch(aws_auth, connection)
           token
         end}
      ]

      for {name, auth, token_fun} <- providers do
        role = "dyn_#{name}_#{System.unique_integer([:positive])}"

        connection = [
          hostname: config[:hostname],
          port: config[:port],
          database: config[:database],
          username: role
        ]

        token = token_fun.(connection)
        create_role!(admin, role, token)

        on_exit(fn ->
          {:ok, cleanup} = Postgrex.start_link(admin_options)
          Postgrex.query(cleanup, "DROP ROLE IF EXISTS #{role}", [])
          Supervisor.stop(cleanup)
        end)

        {:ok, pool} =
          Postgrex.start_link(
            connection ++
              [
                password: nil,
                pool_size: 1,
                log: false,
                configure: {DatabaseConnection, :configure, [%{tls: nil, auth: auth}]}
              ]
          )

        assert %{rows: [[^role]]} = Postgrex.query!(pool, "select current_user", [])
        Supervisor.stop(pool)
      end
    end
  end

  describe "live PostgreSQL credential rotation" do
    test "a rotated token re-authenticates new pool connections without restarting" do
      config = SymmetryControl.Repo.config()
      role = "dynauth_#{System.unique_integer([:positive])}"
      token_one = "token-one-#{System.unique_integer([:positive])}"
      token_two = "token-two-#{System.unique_integer([:positive])}"

      admin_options =
        Keyword.take(config, [:hostname, :port, :username, :password, :database, :socket, :socket_dir]) ++
          [pool_size: 1, log: false]

      admin = start_admin!(admin_options)
      create_role!(admin, role, token_one)

      on_exit(fn ->
        {:ok, cleanup} = Postgrex.start_link(admin_options)
        Postgrex.query(cleanup, "DROP ROLE IF EXISTS #{role}", [])
        Supervisor.stop(cleanup)
      end)

      :persistent_term.put(@now_key, 1_000_000)
      server = FakeTokenServer.start(token: token_one, expires_in: 60)

      auth = %{
        provider: :http,
        url: token_url(server),
        clock: clock(),
        refresh_margin_ms: 0
      }

      repo_options =
        Keyword.take(config, [:hostname, :port, :database]) ++
          [
            username: role,
            password: nil,
            pool_size: 2,
            log: false,
            configure: {DatabaseConnection, :configure, [%{tls: nil, auth: auth}]}
          ]

      Application.put_env(:symmetry_control, ReleaseProbeRepo, repo_options)
      on_exit(fn -> Application.delete_env(:symmetry_control, ReleaseProbeRepo) end)

      start_supervised!({ReleaseProbeRepo, []})

      assert [[^role]] = query!(ReleaseProbeRepo, "select current_user").rows
      assert FakeTokenServer.state(server).hits >= 1

      Postgrex.query!(admin, "ALTER ROLE #{role} PASSWORD '#{token_two}'", [])
      FakeTokenServer.update(server, &%{&1 | token: token_two})
      :persistent_term.put(@now_key, 1_060_001)

      assert {:ok, ^token_two} =
               DatabaseAuth.token(:http, auth, hostname: config[:hostname], port: config[:port], username: role)

      SQL.disconnect_all(ReleaseProbeRepo, 0)

      assert %{rows: [[^role]]} =
               eventually(fn ->
                 case SQL.query(ReleaseProbeRepo, "select current_user", []) do
                   {:ok, result} -> result
                   {:error, _reason} -> nil
                 end
               end)

      assert FakeTokenServer.state(server).hits >= 2
    end
  end

  defp start_admin!(options) do
    case Postgrex.start_link(options) do
      {:ok, admin} -> admin
      {:error, reason} -> flunk("could not open the admin database connection: #{inspect(reason)}")
    end
  end

  defp create_role!(admin, role, password) do
    Postgrex.query!(admin, "CREATE ROLE #{role} LOGIN PASSWORD '#{password}'", [])
  end

  defp query!(repo, sql) do
    SQL.query!(repo, sql, [])
  end

  defp eventually(fun, attempts \\ 100) do
    case fun.() do
      nil when attempts > 0 ->
        Process.sleep(100)
        eventually(fun, attempts - 1)

      nil ->
        flunk("the rotated credential never re-authenticated a new pool connection")

      result ->
        result
    end
  end

  defp jwt(exp) do
    header = Base.url_encode64(Jason.encode!(%{"alg" => "none"}), padding: false)
    payload = Base.url_encode64(Jason.encode!(%{"exp" => exp}), padding: false)
    header <> "." <> payload <> ".signature"
  end
end
