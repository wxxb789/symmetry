defmodule SymmetryControl.DatabaseConfigTest do
  @moduledoc "Connection source and TLS resolution from the environment. Pure."
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.DatabaseConfig.Error
  alias SymmetryControl.TlsCerts

  @url "postgres://app:s3cret-pw@db.internal/control"
  @split %{"PGHOST" => "db.internal", "PGDATABASE" => "control", "PGUSER" => "app", "PGPASSWORD" => "s3cret-pw"}

  setup_all do
    dir = Path.join(System.tmp_dir!(), "database-config-#{System.os_time()}")
    File.mkdir_p!(dir)
    on_exit(fn -> File.rm_rf!(dir) end)

    pem = fn name, contents ->
      path = Path.join(dir, name)
      File.write!(path, contents)
      path
    end

    bad = [
      Path.join(dir, "absent.pem"),
      pem.("empty.pem", ""),
      pem.("text.pem", "not a certificate"),
      pem.("malformed.pem", "-----BEGIN CERTIFICATE-----\n!!!\n-----END CERTIFICATE-----\n"),
      pem.("corrupt.pem", :public_key.pem_encode([{:Certificate, "corrupt", :not_encrypted}]))
    ]

    %{ca: TlsCerts.get().trusted_ca, other_ca: TlsCerts.get().untrusted_ca, bad_cas: bad}
  end

  defp options(env, config_env \\ :dev), do: DatabaseConfig.repo_options(env, config_env)

  defp refusal(env, config_env \\ :dev) do
    assert_raise(Error, fn -> options(env, config_env) end).message
  end

  describe "connection source" do
    test "exactly one complete source is required" do
      cases = [
        {%{}, ["DATABASE_URL", "PGHOST"]},
        {%{"PGHOST" => "db.internal"}, ["PGDATABASE", "PGUSER"]},
        {Map.put(@split, "DATABASE_URL", @url), ["PGHOST", "PGDATABASE", "PGUSER", "PGPASSWORD"]}
      ]

      for {env, named} <- cases do
        message = refusal(env, :prod)
        for name <- named, do: assert(message =~ name, message)
        refute message =~ "s3cret-pw"
      end
    end

    test "a URL supplies percent-decoded credentials and connection parameters" do
      options =
        options(%{
          "DATABASE_URL" =>
            "postgresql://app%40team:p%40ss%3Aword@db.internal:6432/con%20trol?timeout=5000&pool_size=7&idle_interval=250"
        })

      assert Map.new(options) == %{
               username: "app@team",
               password: "p@ss:word",
               database: "con trol",
               hostname: "db.internal",
               port: 6432,
               timeout: 5000,
               pool_size: 7,
               idle_interval: 250,
               show_sensitive_data_on_connection_error: false
             }
    end

    test "split variables default the port and keep the password verbatim" do
      assert options(@split)[:port] == 5432
      assert options(Map.put(@split, "PGPORT", "6432"))[:port] == 6432
      assert options(%{@split | "PGPASSWORD" => "  spaced  "})[:password] == "  spaced  "
      assert refusal(%{@split | "PGPASSWORD" => ""}) =~ "static database password is required"

      for port <- ["0", "65536", "five", "5432x"] do
        assert refusal(Map.put(@split, "PGPORT", port)) =~ "PGPORT must be an integer between 1 and 65535", port
      end
    end

    test "a bad URL fails closed without echoing the URL, password or parameter value" do
      cases = [
        "mysql://app:s3cret-pw@db.internal/control",
        "postgres://app:s3cret-pw@/control",
        "postgres://app:s3cret-pw@db.internal",
        "postgres://app:s3cret-pw@db.internal/a/b",
        "postgres://db.internal/control",
        "postgres://app:s3cret-pw@db.internal:0/control",
        "postgres://app:s3cret-pw@db.internal:70000/control",
        @url <> "#fragment",
        "postgres://app:s3cret-pw%zz@db.internal/control",
        "postgres://app:s3cret-pw@db internal/control",
        @url <> "?mystery=hidden-value",
        @url <> "?ssl=hidden-value",
        @url <> "?timeout=1&timeout=2",
        @url <> "?sslmode=%20",
        @url <> "?pool_size=0",
        @url <> "?pool_size=hidden-value"
      ]

      for url <- cases do
        message = refusal(%{"DATABASE_URL" => url})
        assert message =~ "DATABASE_URL", "#{url}: #{message}"
        for secret <- ["s3cret-pw", "hidden-value", url], do: refute(message =~ secret, "#{url}: #{message}")
      end
    end
  end

  describe "TLS" do
    test "production verifies fully by default, other environments connect in plaintext" do
      assert refusal(@split, :prod) =~ "verify-full requires PGSSLROOTCERT"
      refute Keyword.has_key?(options(@split, :dev), :ssl)

      message = refusal(Map.put(@split, "PGSSLMODE", "allow"))
      for mode <- ~w(disable prefer require verify-ca verify-full), do: assert(message =~ mode)
    end

    test "each mode resolves to its ssl options and connect hook", %{ca: ca} do
      verifying = fn mode, host ->
        %{@split | "PGHOST" => host}
        |> Map.merge(%{"PGSSLMODE" => mode, "PGSSLROOTCERT" => ca})
        |> options()
        |> Access.get(:ssl)
      end

      for mode <- ["verify-full", "verify-ca"] do
        ssl = verifying.(mode, "db.internal")
        assert {ssl[:verify], ssl[:cacertfile], ssl[:server_name_indication]} == {:verify_peer, ca, ~c"db.internal"}
        assert verifying.(mode, "10.0.0.1")[:server_name_indication] == :disable
      end

      assert {_, {10, 0, 0, 1}} = verifying.("verify-full", "10.0.0.1")[:verify_fun]
      refute verifying.("verify-ca", "10.0.0.1")[:verify_fun]

      for {mode, hooked?} <- [{"require", false}, {"prefer", true}] do
        options = options(Map.put(@split, "PGSSLMODE", mode))
        assert options[:ssl] == [verify: :verify_none]
        assert Keyword.has_key?(options, :configure) == hooked?, mode
      end
    end

    test "an unusable CA bundle, or a CA that would not be checked, fails at boot", %{ca: ca, bad_cas: bad} do
      for path <- bad do
        env = Map.merge(@split, %{"PGSSLMODE" => "verify-ca", "PGSSLROOTCERT" => path})
        assert refusal(env) =~ "PGSSLROOTCERT", path
      end

      for mode <- ["disable", "prefer", "require"] do
        assert refusal(Map.merge(@split, %{"PGSSLMODE" => mode, "PGSSLROOTCERT" => ca})) =~ "only valid with", mode
      end
    end

    test "the environment and the URL must agree on TLS settings", %{ca: ca, other_ca: other} do
      url = @url <> "?sslmode=verify-ca&sslrootcert=" <> URI.encode_www_form(ca)
      agreeing = %{"DATABASE_URL" => url, "PGSSLMODE" => "verify-ca", "PGSSLROOTCERT" => ca}

      assert options(agreeing)[:ssl][:cacertfile] == ca
      assert refusal(%{agreeing | "PGSSLMODE" => "verify-full"}) =~ "disagree"
      assert refusal(%{agreeing | "PGSSLROOTCERT" => other}) =~ "disagree"
    end

    test "describe/1 names the TLS mode and auth provider and no secret", %{ca: ca} do
      modes = ~w(disable prefer require verify-ca verify-full)

      for mode <- modes, host <- ["db.internal", "10.0.0.1"] do
        env = Map.put(%{@split | "PGHOST" => host}, "PGSSLMODE", mode)
        env = if mode =~ "verify", do: Map.put(env, "PGSSLROOTCERT", ca), else: env

        assert DatabaseConfig.describe(options(env)) ==
                 "host=#{host} port=5432 database=control tls=#{mode} auth=static"
      end

      aws = %{
        "DATABASE_URL" => "postgres://app@db.internal/control",
        "SYMMETRY_DB_AUTH_PROVIDER" => "aws",
        "AWS_REGION" => "eu-west-1",
        "AWS_ACCESS_KEY_ID" => "AKIAEXAMPLE",
        "AWS_SECRET_ACCESS_KEY" => "aws-secret"
      }

      summary = DatabaseConfig.describe(options(aws))
      assert summary =~ "auth=aws"
      refute summary =~ "aws-secret"
    end
  end
end
