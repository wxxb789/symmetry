defmodule SymmetryControl.DatabaseConfigTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.DatabaseConfig.Error

  @password "db-config-password"
  @secret "db-config-secret-value"

  setup do
    directory = Path.join(System.tmp_dir!(), "db-config-#{System.unique_integer([:positive])}")
    File.mkdir_p!(directory)
    ca = Path.join(directory, "ca.pem")
    File.write!(ca, "-----BEGIN CERTIFICATE-----\nZHVtbXk=\n-----END CERTIFICATE-----\n")
    empty = Path.join(directory, "empty.pem")
    File.write!(empty, "")
    not_pem = Path.join(directory, "not-a-cert.pem")
    File.write!(not_pem, "not a certificate\n")
    token_file = Path.join(directory, "token")
    File.write!(token_file, "token-value\n")
    on_exit(fn -> File.rm_rf(directory) end)
    {:ok, ca: ca, empty_ca: empty, not_pem_ca: not_pem, token_file: token_file, directory: directory}
  end

  defp resolve(environment, config_env \\ :prod), do: DatabaseConfig.repo_options(environment, config_env)

  defp url_options(url, extra \\ %{}) do
    Map.merge(%{"DATABASE_URL" => url}, extra)
  end

  describe "connection sources" do
    test "production requires an explicit connection source" do
      assert_raise Error, ~r/set DATABASE_URL or the split PGHOST, PGDATABASE and PGUSER/, fn ->
        resolve(%{})
      end
    end

    test "DATABASE_URL supplies the full connection and Ecto query options" do
      options =
        resolve(
          url_options(
            "postgresql://symmetry:#{@password}@db.internal:6543/symmetry_control" <>
              "?sslmode=disable&timeout=9000&pool_size=7&idle_interval=2500"
          )
        )

      assert options[:hostname] == "db.internal"
      assert options[:port] == 6543
      assert options[:database] == "symmetry_control"
      assert options[:username] == "symmetry"
      assert options[:password] == @password
      assert options[:timeout] == 9_000
      assert options[:pool_size] == 7
      assert options[:idle_interval] == 2_500
      assert options[:show_sensitive_data_on_connection_error] == false
      refute Keyword.has_key?(options, :ssl)
      refute Keyword.has_key?(options, :configure)
    end

    test "DATABASE_URL decodes userinfo and database names" do
      options = resolve(url_options("postgresql://us%40er:p%40ss@db.internal/sym%2Dmetry?sslmode=disable"))
      assert options[:username] == "us@er"
      assert options[:password] == "p@ss"
      assert options[:database] == "sym-metry"
    end

    test "split PG* variables resolve with the default port" do
      options =
        resolve(%{
          "PGHOST" => "db.internal",
          "PGDATABASE" => "symmetry_control",
          "PGUSER" => "symmetry",
          "PGPASSWORD" => @password,
          "PGSSLMODE" => "disable"
        })

      assert options[:hostname] == "db.internal"
      assert options[:port] == 5432
      assert options[:database] == "symmetry_control"
      assert options[:username] == "symmetry"
      assert options[:password] == @password
    end

    test "split PG* variables require host, database and user" do
      assert_raise Error, ~r/set PGDATABASE, PGUSER for split PostgreSQL configuration/, fn ->
        resolve(%{"PGHOST" => "db.internal"})
      end
    end

    test "PGPORT must be an integer in range" do
      for port <- ["nope", "0", "70000"] do
        assert_raise Error, ~r/PGPORT must be an integer between 1 and 65535/, fn ->
          resolve(%{
            "PGHOST" => "db",
            "PGDATABASE" => "db",
            "PGUSER" => "user",
            "PGPASSWORD" => @password,
            "PGPORT" => port,
            "PGSSLMODE" => "disable"
          })
        end
      end
    end

    test "DATABASE_URL cannot be combined with split variables" do
      assert_raise Error, ~r/DATABASE_URL cannot be combined with PGHOST, PGUSER/, fn ->
        resolve(
          url_options("postgresql://user:#{@password}@db/db?sslmode=disable", %{
            "PGHOST" => "other",
            "PGUSER" => "other"
          })
        )
      end
    end

    test "malformed URLs fail without echoing the URL or its password" do
      bad_urls = [
        "mysql://user:#{@password}@db/internal",
        "postgresql://#{@password}@db/internal",
        "postgresql://user:#{@password}@db",
        "postgresql://user:#{@password}@/internal",
        "postgresql://user:#{@password}@db/two/segments",
        "postgresql://user:#{@password}@db:0/internal",
        "postgresql://user:#{@password}@db/internal?ssl=true",
        "postgresql://user:%ZZ@db/internal",
        "postgresql://[::1/internal"
      ]

      for url <- bad_urls do
        error =
          assert_raise Error, fn ->
            resolve(url_options(url))
          end

        refute error.message =~ @password
        refute error.message =~ "user:"
      end
    end

    test "unsupported and repeated URL query parameters fail closed" do
      error =
        assert_raise Error, ~r/unsupported query parameter: application_name/, fn ->
          resolve(url_options("postgresql://user:#{@password}@db/db?sslmode=disable&application_name=#{@secret}"))
        end

      refute error.message =~ @secret

      assert_raise Error, ~r/repeats the query parameter sslmode/, fn ->
        resolve(url_options("postgresql://user:#{@password}@db/db?sslmode=disable&sslmode=require"))
      end
    end

    test "integer URL query parameters are validated" do
      assert_raise Error, ~r/timeout must be a positive integer/, fn ->
        resolve(url_options("postgresql://user:#{@password}@db/db?sslmode=disable&timeout=-1"))
      end
    end
  end

  describe "TLS modes" do
    test "production defaults to verify-full and requires a CA bundle", %{ca: _ca} do
      assert_raise Error, ~r/PGSSLMODE verify-full requires PGSSLROOTCERT/, fn ->
        resolve(url_options("postgresql://user:#{@password}@db.internal/db"))
      end
    end

    test "a non-production configuration defaults to disable" do
      options = resolve(url_options("postgresql://user:#{@password}@db.internal/db"), :dev)
      refute Keyword.has_key?(options, :ssl)
    end

    test "verify-full sets peer verification, CA, SNI and HTTPS hostname matching", %{ca: ca} do
      options =
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db", %{
            "PGSSLMODE" => "verify-full",
            "PGSSLROOTCERT" => ca
          })
        )

      ssl = options[:ssl]
      assert ssl[:verify] == :verify_peer
      assert ssl[:cacertfile] == ca
      assert ssl[:server_name_indication] == ~c"db.internal"
      assert [match_fun: fun] = ssl[:customize_hostname_check]
      assert is_function(fun, 2)
      assert options[:configure] == nil
    end

    test "verify-ca verifies the chain and disables hostname verification", %{ca: ca} do
      options =
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db", %{
            "PGSSLMODE" => "verify-ca",
            "PGSSLROOTCERT" => ca
          })
        )

      ssl = options[:ssl]
      assert ssl[:verify] == :verify_peer
      assert ssl[:cacertfile] == ca
      assert ssl[:server_name_indication] == :disable
      refute Keyword.has_key?(ssl, :customize_hostname_check)
    end

    test "require and prefer do not verify certificates, and prefer always installs the probe", %{ca: _ca} do
      require_options = resolve(url_options("postgresql://user:#{@password}@db.internal/db?sslmode=require"))
      assert require_options[:ssl] == [verify: :verify_none]
      assert require_options[:configure] == nil

      prefer_options = resolve(url_options("postgresql://user:#{@password}@db.internal/db?sslmode=prefer"))
      assert prefer_options[:ssl] == [verify: :verify_none]

      assert {SymmetryControl.DatabaseConnection, :configure, [%{tls: %{mode: :prefer}}]} =
               Keyword.fetch!(prefer_options, :configure)
    end

    test "invalid modes list every supported mode" do
      error =
        assert_raise Error, fn ->
          resolve(url_options("postgresql://user:#{@password}@db.internal/db?sslmode=verify-none"))
        end

      assert error.message =~ "disable, prefer, require, verify-ca or verify-full"
      refute error.message =~ @password
    end

    test "a CA bundle that is missing, empty, non-PEM, or set on a non-verifying mode fails fast", %{
      ca: ca,
      empty_ca: empty_ca,
      not_pem_ca: not_pem_ca,
      directory: directory
    } do
      missing = Path.join(directory, "missing.pem")

      for {mode, path, message} <- [
            {"verify-ca", missing, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", missing, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", empty_ca, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", not_pem_ca, ~r/does not contain any PEM-encoded X\.509 certificates/},
            {"require", ca, ~r/PGSSLROOTCERT is only valid with PGSSLMODE verify-ca or verify-full/}
          ] do
        assert_raise Error, message, fn ->
          resolve(
            url_options("postgresql://user:#{@password}@db.internal/db", %{
              "PGSSLMODE" => mode,
              "PGSSLROOTCERT" => path
            })
          )
        end
      end
    end

    test "PGSSLMODE and URL sslmode must agree", %{ca: ca} do
      assert_raise Error, ~r/PGSSLMODE and the DATABASE_URL sslmode disagree/, fn ->
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db?sslmode=verify-full", %{
            "PGSSLMODE" => "require",
            "PGSSLROOTCERT" => ca
          })
        )
      end

      options =
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db?sslmode=disable", %{
            "PGSSLMODE" => "disable"
          })
        )

      refute Keyword.has_key?(options, :ssl)
    end

    test "two different CA paths are rejected", %{ca: ca, empty_ca: empty_ca} do
      assert_raise Error, ~r/PGSSLROOTCERT and the DATABASE_URL sslrootcert query parameter disagree/, fn ->
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db?sslmode=verify-full&sslrootcert=#{ca}", %{
            "PGSSLROOTCERT" => empty_ca
          })
        )
      end
    end
  end

  describe "dynamic authentication providers" do
    test "static authentication requires a password" do
      assert_raise Error, ~r/a static database password is required/, fn ->
        resolve(url_options("postgresql://user@db.internal/db?sslmode=disable"))
      end
    end

    test "a token file provider rejects a URL password and installs the per-connection hook", %{
      token_file: token_file
    } do
      assert_raise Error,
                   ~r/DATABASE_URL must not supply a static password when SYMMETRY_DB_AUTH_PROVIDER=token_file/,
                   fn ->
                     resolve(
                       url_options("postgresql://user:#{@password}@db.internal/db?sslmode=disable", %{
                         "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
                         "SYMMETRY_DB_TOKEN_FILE" => token_file
                       })
                     )
                   end

      assert_raise Error,
                   ~r/PGPASSWORD must not supply a static password when SYMMETRY_DB_AUTH_PROVIDER=token_file/,
                   fn ->
                     resolve(%{
                       "PGHOST" => "db.internal",
                       "PGDATABASE" => "db",
                       "PGUSER" => "user",
                       "PGPASSWORD" => @password,
                       "PGSSLMODE" => "disable",
                       "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
                       "SYMMETRY_DB_TOKEN_FILE" => token_file
                     })
                   end

      options =
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
            "SYMMETRY_DB_TOKEN_FILE" => token_file
          })
        )

      refute Keyword.has_key?(options, :password)
      assert {SymmetryControl.DatabaseConnection, :configure, [config]} = Keyword.fetch!(options, :configure)
      assert config.auth == %{provider: :token_file, path: token_file}
      assert config.tls.mode == :disable
    end

    test "a provider variable from another provider is rejected", %{token_file: token_file} do
      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_FILE requires SYMMETRY_DB_AUTH_PROVIDER=token_file/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "http",
            "SYMMETRY_DB_TOKEN_URL" => "http://127.0.0.1:8080/token",
            "SYMMETRY_DB_TOKEN_FILE" => token_file
          })
        )
      end
    end

    test "unknown providers fail closed" do
      assert_raise Error, ~r/SYMMETRY_DB_AUTH_PROVIDER "vault" is invalid/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "vault"
          })
        )
      end
    end

    test "token file and HTTP resources are validated" do
      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_FILE is not a readable file/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
            "SYMMETRY_DB_TOKEN_FILE" => "/nonexistent/token"
          })
        )
      end

      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_URL must be an http or https URL/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "http",
            "SYMMETRY_DB_TOKEN_URL" => "ftp://tokens"
          })
        )
      end
    end

    test "azure requires identity settings and a readable federated token file", %{directory: directory} do
      base = url_options("postgresql://user@db.internal/db?sslmode=disable", %{"SYMMETRY_DB_AUTH_PROVIDER" => "azure"})
      assertion_file = Path.join(directory, "assertion")
      File.write!(assertion_file, "jwt-assertion")

      # System-assigned IMDS managed identity needs no tenant_id or client_id
      mi_options = resolve(base)
      {_, _, [mi_config]} = Keyword.fetch!(mi_options, :configure)
      assert mi_config.auth.provider == :azure
      assert mi_config.auth.tenant_id == nil
      assert mi_config.auth.client_id == nil
      assert mi_config.auth.imds_url == "http://169.254.169.254"
      assert mi_config.auth.authority_url == "https://login.microsoftonline.com"

      # Workload identity requires tenant_id, client_id, and a readable federated token file
      assert_raise Error, ~r/set SYMMETRY_DB_AZURE_TENANT_ID/, fn ->
        resolve(Map.put(base, "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE", assertion_file))
      end

      assert_raise Error, ~r/set SYMMETRY_DB_AZURE_CLIENT_ID/, fn ->
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => assertion_file
          })
        )
      end

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE is not a readable file/, fn ->
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => Path.join(directory, "absent")
          })
        )
      end

      options =
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client"
          })
        )

      {_, _, [config]} = Keyword.fetch!(options, :configure)
      assert config.auth.provider == :azure
      assert config.auth.client_id == "client"
    end

    test "aws requires region and credentials" do
      base = url_options("postgresql://user@db.internal/db?sslmode=disable", %{"SYMMETRY_DB_AUTH_PROVIDER" => "aws"})

      assert_raise Error, ~r/set AWS_REGION/, fn -> resolve(base) end

      options =
        resolve(
          Map.merge(base, %{
            "AWS_REGION" => "us-east-1",
            "AWS_ACCESS_KEY_ID" => "AKIATEST",
            "AWS_SECRET_ACCESS_KEY" => @secret
          })
        )

      {_, _, [config]} = Keyword.fetch!(options, :configure)
      assert config.auth.provider == :aws
      assert config.auth.region == "us-east-1"
      refute inspect(options) =~ @secret
    end

    test "gcp defaults to the metadata server and validates the service account" do
      base = url_options("postgresql://user@db.internal/db?sslmode=disable", %{"SYMMETRY_DB_AUTH_PROVIDER" => "gcp"})
      options = resolve(base)
      {_, _, [config]} = Keyword.fetch!(options, :configure)
      assert config.auth.metadata_url == "http://metadata.google.internal"
      assert config.auth.service_account == "default"

      assert_raise Error, ~r/SYMMETRY_DB_GCP_SERVICE_ACCOUNT contains unsupported characters/, fn ->
        resolve(Map.put(base, "SYMMETRY_DB_GCP_SERVICE_ACCOUNT", "default/../escape"))
      end
    end
  end

  describe "diagnostics" do
    test "describe never includes passwords", %{ca: ca} do
      options =
        resolve(
          url_options("postgresql://user@db.internal/db", %{
            "PGSSLMODE" => "verify-full",
            "PGSSLROOTCERT" => ca,
            "SYMMETRY_DB_AUTH_PROVIDER" => "http",
            "SYMMETRY_DB_TOKEN_URL" => "http://127.0.0.1:8080/token"
          })
        )

      description = DatabaseConfig.describe(options)
      assert description =~ "tls=verify_full"
      assert description =~ "auth=http"
      refute description =~ @password
      refute description =~ @secret
    end

    test "resolved options keep static passwords out of describe", %{ca: _ca} do
      options = resolve(url_options("postgresql://user:#{@password}@db.internal/db?sslmode=disable"))
      assert options[:password] == @password
      refute DatabaseConfig.describe(options) =~ @password
    end
  end
end
