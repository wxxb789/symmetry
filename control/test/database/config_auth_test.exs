defmodule SymmetryControl.DatabaseConfigAuthTest do
  @moduledoc "Credential provider selection and validation from the environment. Pure."
  use ExUnit.Case, async: true

  alias SymmetryControl.DatabaseConfig
  alias SymmetryControl.DatabaseConfig.Error
  alias SymmetryControl.DatabaseConnection

  @base %{"DATABASE_URL" => "postgres://app@db.internal/control"}

  setup_all do
    dir = Path.join(System.tmp_dir!(), "database-auth-config-#{System.os_time()}")
    File.mkdir_p!(dir)
    on_exit(fn -> File.rm_rf!(dir) end)
    token = Path.join(dir, "token")
    empty = Path.join(dir, "empty")
    File.write!(token, "a-token\n")
    File.write!(empty, " \n")
    %{token: token, empty: empty, absent: Path.join(dir, "absent")}
  end

  defp env(provider, variables), do: @base |> Map.put("SYMMETRY_DB_AUTH_PROVIDER", provider) |> Map.merge(variables)

  defp auth!(env) do
    options = DatabaseConfig.repo_options(env, :dev)
    refute Keyword.has_key?(options, :password)
    assert {DatabaseConnection, :configure, [%{auth: auth}]} = options[:configure]
    {auth, options}
  end

  defp refusal(env), do: assert_raise(Error, fn -> DatabaseConfig.repo_options(env, :dev) end).message

  defp aws_vars,
    do: %{"AWS_REGION" => "eu-west-1", "AWS_ACCESS_KEY_ID" => "AKIAEXAMPLE", "AWS_SECRET_ACCESS_KEY" => "aws-secret"}

  test "static auth needs a password; dynamic providers supply it through the connect hook", %{token: token} do
    assert refusal(@base) =~ "static database password is required"
    provider = env("token_file", %{"SYMMETRY_DB_TOKEN_FILE" => token})
    assert {%{provider: :token_file, path: ^token}, _} = auth!(provider)

    with_url = Map.put(provider, "DATABASE_URL", "postgres://app:s3cret-pw@db.internal/control")

    with_split =
      provider
      |> Map.delete("DATABASE_URL")
      |> Map.merge(%{"PGHOST" => "h", "PGDATABASE" => "d", "PGUSER" => "u", "PGPASSWORD" => "s3cret-pw"})

    for {env, source} <- [{with_url, "DATABASE_URL"}, {with_split, "PGPASSWORD"}] do
      message = refusal(env)
      assert message =~ "#{source} must not supply a static password"
      refute message =~ "s3cret-pw"
    end
  end

  test "an unknown provider or another provider's variable is refused" do
    assert refusal(env("vault", %{})) =~ "is invalid"
    assert refusal(env("gcp", %{"AWS_REGION" => "eu-west-1"})) =~ "requires SYMMETRY_DB_AUTH_PROVIDER=aws"

    assert refusal(Map.put(@base, "SYMMETRY_DB_TOKEN_URL", "http://t/")) =~
             "requires SYMMETRY_DB_AUTH_PROVIDER=http"
  end

  test "the token file and token endpoint are validated at boot", context do
    for {path, message} <- [{context.empty, "is empty"}, {context.absent, "not a readable file"}] do
      assert refusal(env("token_file", %{"SYMMETRY_DB_TOKEN_FILE" => path})) =~ message
    end

    assert {%{url: "https://t.internal:8443/x"}, _} =
             auth!(env("http", %{"SYMMETRY_DB_TOKEN_URL" => "https://t.internal:8443/x"}))

    for url <- ["ftp://t/x", "http:///x", "http://t:0/x", "http://t:65536/x", "http://t:port/x", "http://t/x#f"] do
      assert refusal(env("http", %{"SYMMETRY_DB_TOKEN_URL" => url})) =~ "must be an http or https URL", url
    end
  end

  test "Azure takes managed identity or workload identity, never a mixture", context do
    imds = "http://169.254.169.254"
    authority = "https://login.microsoftonline.com"

    assert {%{client_id: nil, imds_url: ^imds, authority_url: ^authority}, _} = auth!(env("azure", %{}))
    assert {%{client_id: "c"}, _} = auth!(env("azure", %{"SYMMETRY_DB_AZURE_CLIENT_ID" => "c"}))

    workload = %{
      "SYMMETRY_DB_AZURE_TENANT_ID" => "tenant",
      "SYMMETRY_DB_AZURE_CLIENT_ID" => "c",
      "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => context.token
    }

    assert {%{tenant_id: "tenant", federated_token_file: file}, _} = auth!(env("azure", workload))
    assert file == context.token

    refusals = [
      {Map.delete(workload, "SYMMETRY_DB_AZURE_TENANT_ID"), "SYMMETRY_DB_AZURE_TENANT_ID"},
      {Map.delete(workload, "SYMMETRY_DB_AZURE_CLIENT_ID"), "SYMMETRY_DB_AZURE_CLIENT_ID"},
      {%{workload | "SYMMETRY_DB_AZURE_TENANT_ID" => "a/../b"}, "unsupported characters"},
      {%{workload | "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => context.empty}, "is empty"},
      {%{workload | "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => context.absent}, "not a readable file"},
      {Map.put(workload, "SYMMETRY_DB_AZURE_IMDS_URL", imds), "only valid for Azure managed identity"},
      {%{"SYMMETRY_DB_AZURE_TENANT_ID" => "tenant"}, "requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE"},
      {%{"SYMMETRY_DB_AZURE_AUTHORITY_URL" => authority}, "requires SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE"}
    ]

    for {variables, message} <- refusals, do: assert(refusal(env("azure", variables)) =~ message, message)
  end

  test "AWS needs a region and never exposes the secret; GCP defaults to the metadata server" do
    assert refusal(env("aws", Map.delete(aws_vars(), "AWS_REGION"))) =~ "AWS_REGION"

    {%{provider: :aws, region: "eu-west-1"}, options} = auth!(env("aws", aws_vars()))
    refute inspect(options) =~ "aws-secret"

    assert {%{metadata_url: "http://metadata.google.internal", service_account: "default"}, _} =
             auth!(env("gcp", %{}))

    for account <- ["a/b", "a b", "a?x=1"] do
      variables = %{"SYMMETRY_DB_GCP_SERVICE_ACCOUNT" => account}
      assert refusal(env("gcp", variables)) =~ "unsupported characters", account
    end
  end
end
