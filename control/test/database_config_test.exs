defmodule SymmetryControl.DatabaseConfigTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.DatabaseConfig.Error
  alias SymmetryControl.TestSupport.TlsFixtures

  @password "db-config-password"
  @secret "db-config-secret-value"

  setup do
    directory = Path.join(System.tmp_dir!(), "db-config-#{System.unique_integer([:positive])}")
    File.mkdir_p!(directory)
    ca = TlsFixtures.certificates().trusted_ca
    empty = Path.join(directory, "empty.pem")
    File.write!(empty, "")
    not_pem = Path.join(directory, "not-a-cert.pem")
    File.write!(not_pem, "not a certificate\n")
    malformed = Path.join(directory, "malformed.pem")
    File.write!(malformed, "-----BEGIN CERTIFICATE-----\n!!!!not-base64!!!!\n-----END CERTIFICATE-----\n")
    corrupt = Path.join(directory, "corrupt.pem")
    File.write!(corrupt, "-----BEGIN CERTIFICATE-----\nZHVtbXk=\n-----END CERTIFICATE-----\n")
    token_file = Path.join(directory, "token")
    File.write!(token_file, "token-value\n")
    empty_token_file = Path.join(directory, "empty-token")
    File.write!(empty_token_file, "  \n")
    on_exit(fn -> File.rm_rf(directory) end)

    {:ok,
     ca: ca,
     empty_ca: empty,
     not_pem_ca: not_pem,
     malformed_ca: malformed,
     corrupt_ca: corrupt,
     token_file: token_file,
     empty_token_file: empty_token_file,
     directory: directory}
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

    test "split PGPASSWORD preserves leading and trailing whitespace verbatim" do
      options =
        resolve(%{
          "PGHOST" => "db.internal",
          "PGDATABASE" => "symmetry_control",
          "PGUSER" => "symmetry",
          "PGPASSWORD" => " secret ",
          "PGSSLMODE" => "disable"
        })

      assert options[:password] == " secret "

      whitespace_only =
        resolve(%{
          "PGHOST" => "db.internal",
          "PGDATABASE" => "symmetry_control",
          "PGUSER" => "symmetry",
          "PGPASSWORD" => "   ",
          "PGSSLMODE" => "disable"
        })

      assert whitespace_only[:password] == "   "

      assert_raise Error, ~r/a static database password is required/, fn ->
        resolve(%{
          "PGHOST" => "db.internal",
          "PGDATABASE" => "symmetry_control",
          "PGUSER" => "symmetry",
          "PGPASSWORD" => "",
          "PGSSLMODE" => "disable"
        })
      end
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
        "postgresql://user:#{@password}@db:notaport/internal",
        "postgresql://user:#{@password}@db/internal?ssl=true",
        "postgresql://user:#{@password}@db/internal#fragment",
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

    test "blank TLS URL query parameters fail closed" do
      for query <- ["sslmode=", "sslrootcert=", "sslmode=%20"] do
        error =
          assert_raise Error, ~r/query parameter .* must not be blank/, fn ->
            resolve(url_options("postgresql://user:#{@password}@db/db?#{query}"))
          end

        refute error.message =~ @password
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
      refute Keyword.has_key?(ssl, :verify_fun)
      assert options[:configure] == nil
    end

    test "verify-ca keeps SNI for DNS hosts and disables hostname matching", %{ca: ca} do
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
      assert ssl[:server_name_indication] == ~c"db.internal"
      assert [match_fun: fun] = ssl[:customize_hostname_check]
      assert is_function(fun, 2)
      refute Keyword.has_key?(ssl, :verify_fun)
    end

    test "IP literals omit SNI while still verifying the certificate IP SAN", %{ca: ca} do
      verify_ca =
        resolve(
          url_options("postgresql://user:#{@password}@127.0.0.1/db", %{
            "PGSSLMODE" => "verify-ca",
            "PGSSLROOTCERT" => ca
          })
        )

      assert verify_ca[:ssl][:server_name_indication] == :disable
      assert [match_fun: ca_matcher] = verify_ca[:ssl][:customize_hostname_check]
      assert is_function(ca_matcher, 2)
      refute Keyword.has_key?(verify_ca[:ssl], :verify_fun)

      verify_full =
        resolve(
          url_options("postgresql://user:#{@password}@127.0.0.1/db", %{
            "PGSSLMODE" => "verify-full",
            "PGSSLROOTCERT" => ca
          })
        )

      assert verify_full[:ssl][:server_name_indication] == :disable
      assert {fun, {127, 0, 0, 1}} = Keyword.fetch!(verify_full[:ssl], :verify_fun)
      assert is_function(fun, 3)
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
      malformed_ca: malformed_ca,
      corrupt_ca: corrupt_ca,
      directory: directory
    } do
      missing = Path.join(directory, "missing.pem")

      for {mode, path, message} <- [
            {"verify-ca", missing, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", missing, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", empty_ca, ~r/not a readable, non-empty PEM bundle/},
            {"verify-full", not_pem_ca, ~r/does not contain any PEM-encoded X\.509 certificates/},
            {"verify-full", malformed_ca, ~r/does not contain any PEM-encoded X\.509 certificates/},
            {"verify-full", corrupt_ca, ~r/does not contain any PEM-encoded X\.509 certificates/},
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
          url_options(
            "postgresql://user:#{@password}@db.internal/db?sslmode=verify-full&sslrootcert=#{URI.encode_www_form(ca)}",
            %{
              "PGSSLROOTCERT" => empty_ca
            }
          )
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

    test "token file and HTTP resources are validated", %{empty_token_file: empty_token_file} do
      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_FILE is not a readable file/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
            "SYMMETRY_DB_TOKEN_FILE" => "/nonexistent/token"
          })
        )
      end

      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_FILE is empty/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "token_file",
            "SYMMETRY_DB_TOKEN_FILE" => empty_token_file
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

      assert_raise Error, ~r/SYMMETRY_DB_TOKEN_URL must be an http or https URL/, fn ->
        resolve(
          url_options("postgresql://user@db.internal/db?sslmode=disable", %{
            "SYMMETRY_DB_AUTH_PROVIDER" => "http",
            "SYMMETRY_DB_TOKEN_URL" => "http://127.0.0.1:notaport/token"
          })
        )
      end

      for bad_url <- [
            "http://127.0.0.1:0/token",
            "http://127.0.0.1:65536/token",
            "https://tokens.example.test/token#fragment"
          ] do
        assert_raise Error, ~r/SYMMETRY_DB_TOKEN_URL must be an http or https URL/, fn ->
          resolve(
            url_options("postgresql://user@db.internal/db?sslmode=disable", %{
              "SYMMETRY_DB_AUTH_PROVIDER" => "http",
              "SYMMETRY_DB_TOKEN_URL" => bad_url
            })
          )
        end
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

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE is empty/, fn ->
        empty_assertion = Path.join(directory, "empty-assertion")
        File.write!(empty_assertion, " \n")

        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => empty_assertion
          })
        )
      end

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_TENANT_ID contains unsupported characters/, fn ->
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant/../escape",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => assertion_file
          })
        )
      end

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_TENANT_ID requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE/, fn ->
        resolve(Map.put(base, "SYMMETRY_DB_AZURE_TENANT_ID", "tenant"))
      end

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_AUTHORITY_URL requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE/, fn ->
        resolve(Map.put(base, "SYMMETRY_DB_AZURE_AUTHORITY_URL", "https://login.example.test"))
      end

      assert_raise Error, ~r/SYMMETRY_DB_AZURE_IMDS_URL is only valid for Azure managed identity/, fn ->
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => assertion_file,
            "SYMMETRY_DB_AZURE_IMDS_URL" => "http://127.0.0.1:8080"
          })
        )
      end

      user_assigned =
        resolve(Map.put(base, "SYMMETRY_DB_AZURE_CLIENT_ID", "client"))

      {_, _, [user_assigned_config]} = Keyword.fetch!(user_assigned, :configure)
      assert user_assigned_config.auth.provider == :azure
      assert user_assigned_config.auth.client_id == "client"
      assert user_assigned_config.auth.tenant_id == nil

      workload =
        resolve(
          Map.merge(base, %{
            "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
            "SYMMETRY_DB_AZURE_CLIENT_ID" => "client",
            "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => assertion_file,
            "SYMMETRY_DB_AZURE_AUTHORITY_URL" => "https://login.example.test"
          })
        )

      {_, _, [workload_config]} = Keyword.fetch!(workload, :configure)
      assert workload_config.auth.tenant_id == "tenant"
      assert workload_config.auth.federated_token_file == assertion_file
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
      assert description =~ "tls=verify-full"
      assert description =~ "auth=http"
      refute description =~ @password
      refute description =~ @secret
    end

    test "describe uses PGSSLMODE labels for verify-ca and verify-full", %{ca: ca} do
      verify_ca =
        resolve(
          url_options("postgresql://user:#{@password}@db.internal/db", %{
            "PGSSLMODE" => "verify-ca",
            "PGSSLROOTCERT" => ca
          })
        )

      assert DatabaseConfig.describe(verify_ca) =~ "tls=verify-ca"

      verify_full =
        resolve(
          url_options("postgresql://user:#{@password}@127.0.0.1/db", %{
            "PGSSLMODE" => "verify-full",
            "PGSSLROOTCERT" => ca
          })
        )

      assert DatabaseConfig.describe(verify_full) =~ "tls=verify-full"
    end

    test "resolved options keep static passwords out of describe", %{ca: _ca} do
      options = resolve(url_options("postgresql://user:#{@password}@db.internal/db?sslmode=disable"))
      assert options[:password] == @password
      refute DatabaseConfig.describe(options) =~ @password
    end
  end
end
