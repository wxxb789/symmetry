import Config

if System.get_env("PHX_SERVER") do
  config :symmetry_control, SymmetryControlWeb.Endpoint, server: true
end

config :symmetry_control, SymmetryControlWeb.Endpoint,
  http: [
    port: String.to_integer(System.get_env("PORT", "4000")),
    ip: if(config_env() == :dev, do: {127, 0, 0, 1}, else: {0, 0, 0, 0})
  ]

if config_env() == :dev do
  config :symmetry_control, SymmetryControl.Repo,
    username: System.get_env("POSTGRES_USER", "postgres"),
    password: System.get_env("POSTGRES_PASSWORD", "postgres"),
    hostname: System.get_env("POSTGRES_HOST", "localhost"),
    port: String.to_integer(System.get_env("POSTGRES_PORT", "5432")),
    database: System.get_env("POSTGRES_DB", "symmetry_control_dev")
end

blank_to_nil = fn
  nil -> nil
  value -> if String.trim(value) == "", do: nil, else: String.trim(value)
end

config :symmetry_control, :dns_cluster_query, blank_to_nil.(System.get_env("DNS_CLUSTER_QUERY")) || :ignore

if config_env() == :prod do
  database_environment = %{
    "DATABASE_URL" => System.get_env("DATABASE_URL"),
    "PGHOST" => System.get_env("PGHOST"),
    "PGPORT" => System.get_env("PGPORT"),
    "PGDATABASE" => System.get_env("PGDATABASE"),
    "PGUSER" => System.get_env("PGUSER"),
    "PGPASSWORD" => System.get_env("PGPASSWORD"),
    "PGSSLMODE" => System.get_env("PGSSLMODE"),
    "PGSSLROOTCERT" => System.get_env("PGSSLROOTCERT"),
    "SYMMETRY_DB_AUTH_PROVIDER" => System.get_env("SYMMETRY_DB_AUTH_PROVIDER"),
    "SYMMETRY_DB_TOKEN_FILE" => System.get_env("SYMMETRY_DB_TOKEN_FILE"),
    "SYMMETRY_DB_TOKEN_URL" => System.get_env("SYMMETRY_DB_TOKEN_URL"),
    "SYMMETRY_DB_AZURE_TENANT_ID" => System.get_env("SYMMETRY_DB_AZURE_TENANT_ID"),
    "SYMMETRY_DB_AZURE_CLIENT_ID" => System.get_env("SYMMETRY_DB_AZURE_CLIENT_ID"),
    "SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE" => System.get_env("SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE"),
    "SYMMETRY_DB_AZURE_IMDS_URL" => System.get_env("SYMMETRY_DB_AZURE_IMDS_URL"),
    "SYMMETRY_DB_AZURE_AUTHORITY_URL" => System.get_env("SYMMETRY_DB_AZURE_AUTHORITY_URL"),
    "AWS_ACCESS_KEY_ID" => System.get_env("AWS_ACCESS_KEY_ID"),
    "AWS_SECRET_ACCESS_KEY" => System.get_env("AWS_SECRET_ACCESS_KEY"),
    "AWS_SESSION_TOKEN" => System.get_env("AWS_SESSION_TOKEN"),
    "AWS_REGION" => System.get_env("AWS_REGION"),
    "SYMMETRY_DB_GCP_METADATA_URL" => System.get_env("SYMMETRY_DB_GCP_METADATA_URL"),
    "SYMMETRY_DB_GCP_SERVICE_ACCOUNT" => System.get_env("SYMMETRY_DB_GCP_SERVICE_ACCOUNT")
  }

  database_options =
    database_environment
    |> SymmetryControl.DatabaseConfig.repo_options()
    |> Keyword.put_new(:pool_size, String.to_integer(System.get_env("POOL_SIZE", "10")))

  config :symmetry_control, SymmetryControl.Repo, database_options

  secret_key_base = System.fetch_env!("SECRET_KEY_BASE")

  if String.contains?(secret_key_base, "change-me") do
    raise "SECRET_KEY_BASE still holds the documented placeholder; generate one with `mix phx.gen.secret`"
  end

  config :symmetry_control, SymmetryControlWeb.Endpoint,
    secret_key_base: secret_key_base,
    url: [host: System.get_env("PHX_HOST", "localhost")]

  config :symmetry_control, :contracts, directory: System.get_env("SYMMETRY_CONTRACTS_DIR", "/app/contracts")

  for variable <- ["ENTRA_TENANT_ID", "ENTRA_CLIENT_ID", "SYMMETRY_CLOAK_PRIMARY_KEY"] do
    if is_nil(blank_to_nil.(System.get_env(variable))) do
      raise "#{variable} must be set to a non-empty value in production"
    end
  end
end

public_origin =
  if config_env() == :prod do
    System.fetch_env!("SYMMETRY_PUBLIC_ORIGIN")
  else
    System.get_env("SYMMETRY_PUBLIC_ORIGIN", "http://localhost:4000")
  end

tenant_id = blank_to_nil.(System.get_env("ENTRA_TENANT_ID"))
client_id = blank_to_nil.(System.get_env("ENTRA_CLIENT_ID"))

allowed_tenant_ids =
  "ENTRA_ALLOWED_TENANT_IDS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)

dev_auth_bypass = System.get_env("SYMMETRY_DEV_AUTH_BYPASS")
dev_auth_bypass_set? = dev_auth_bypass not in [nil, ""]
public_uri = URI.parse(public_origin)
loopback_origin? = public_uri.host in ["localhost", "127.0.0.1", "::1"]
insecure_local_origin_allowed? = System.get_env("SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN") == "1"

jwks_url_env = blank_to_nil.(System.get_env("ENTRA_JWKS_URL"))
expected_jwks_url = if tenant_id, do: "https://login.microsoftonline.com/#{tenant_id}/discovery/v2.0/keys"

if config_env() == :prod and not is_nil(jwks_url_env) and jwks_url_env != expected_jwks_url do
  raise "ENTRA_JWKS_URL must match the exact HTTPS tenant discovery endpoint in production"
end

effective_jwks_url =
  if config_env() == :prod do
    expected_jwks_url
  else
    jwks_url_env || expected_jwks_url
  end

config :symmetry_control, :allow_loopback_jwks, config_env() != :prod

config :symmetry_control, :entra,
  tenant_id: tenant_id,
  allowed_tenant_ids: allowed_tenant_ids,
  client_id: client_id,
  required_group_id: blank_to_nil.(System.get_env("ENTRA_REQUIRED_GROUP_ID")),
  jwks_url: effective_jwks_url,
  issuer:
    blank_to_nil.(System.get_env("ENTRA_ISSUER")) ||
      if(tenant_id, do: "https://login.microsoftonline.com/#{tenant_id}/v2.0"),
  ws_grant_seconds: 300

config :symmetry_control, :require_entra_config, config_env() == :prod

if config_env() == :prod and public_uri.scheme != "https" and
     not (loopback_origin? and insecure_local_origin_allowed?) do
  raise "SYMMETRY_PUBLIC_ORIGIN must use https in production; a loopback http origin is only " <>
          "accepted with SYMMETRY_ALLOW_INSECURE_LOCAL_ORIGIN=1"
end

config :symmetry_control, :session,
  public_origin: public_origin,
  secure_cookies: public_uri.scheme == "https"

if config_env() == :prod and dev_auth_bypass_set? do
  raise "SYMMETRY_DEV_AUTH_BYPASS must never be present in a production release"
end

if config_env() != :prod do
  config :symmetry_control, :dev_auth_bypass, dev_auth_bypass == "1"
end

primary_key =
  case System.get_env("SYMMETRY_CLOAK_PRIMARY_KEY") do
    nil -> :binary.copy(<<11>>, 32)
    encoded -> Base.decode64!(encoded)
  end

retired_keys =
  "SYMMETRY_CLOAK_RETIRED_KEYS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&Base.decode64!/1)

primary_key_id = blank_to_nil.(System.get_env("SYMMETRY_CLOAK_PRIMARY_KEY_ID")) || "primary"

if config_env() == :prod and is_nil(blank_to_nil.(System.get_env("SYMMETRY_CLOAK_PRIMARY_KEY_ID"))) do
  raise "SYMMETRY_CLOAK_PRIMARY_KEY_ID must be explicitly configured in production so key rotations preserve ciphertext tags"
end

retired_key_ids =
  "SYMMETRY_CLOAK_RETIRED_KEY_IDS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)

if config_env() == :prod and retired_keys != [] and retired_key_ids == [] do
  raise "SYMMETRY_CLOAK_RETIRED_KEY_IDS must be explicitly configured when SYMMETRY_CLOAK_RETIRED_KEYS is set in production"
end

retired_key_ids =
  if retired_key_ids == [] do
    Enum.map(1..length(retired_keys)//1, &"retired-#{&1}")
  else
    retired_key_ids
  end

if length(retired_key_ids) != length(retired_keys) do
  raise "SYMMETRY_CLOAK_RETIRED_KEY_IDS must name exactly one id per SYMMETRY_CLOAK_RETIRED_KEYS entry"
end

if byte_size(primary_key) != 32 do
  raise "SYMMETRY_CLOAK_PRIMARY_KEY must decode to exactly 32 bytes"
end

if Enum.any?(retired_keys, &(byte_size(&1) != 32)) do
  raise "every SYMMETRY_CLOAK_RETIRED_KEYS entry must decode to exactly 32 bytes"
end

if config_env() == :prod and Enum.any?([primary_key | retired_keys], &(&1 == <<0::256>>)) do
  raise "SYMMETRY_CLOAK_PRIMARY_KEY and SYMMETRY_CLOAK_RETIRED_KEYS must not use the documented all-zero example key in production"
end

dream_model_url = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_URL"))
dream_model_api_key = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_API_KEY"))
dream_model_name = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_NAME"))
dream_input_per_1k_env = blank_to_nil.(System.get_env("SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K"))
dream_output_per_1k_env = blank_to_nil.(System.get_env("SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K"))
dream_input_per_token_env = blank_to_nil.(System.get_env("SYMMETRY_DREAM_INPUT_MICROUSD_PER_TOKEN"))
dream_output_per_token_env = blank_to_nil.(System.get_env("SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_TOKEN"))
dream_pricing_json_env = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_PRICING_JSON"))

parse_pos_int = fn env_name, raw ->
  case Integer.parse(raw) do
    {value, ""} when value > 0 ->
      value

    _ ->
      raise "#{env_name} must be a positive integer"
  end
end

per_1k_to_per_token = fn value -> div(value + 999, 1_000) end

dream_input_rate =
  cond do
    not is_nil(dream_input_per_token_env) ->
      parse_pos_int.("SYMMETRY_DREAM_INPUT_MICROUSD_PER_TOKEN", dream_input_per_token_env)

    not is_nil(dream_input_per_1k_env) ->
      per_1k_to_per_token.(parse_pos_int.("SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K", dream_input_per_1k_env))

    true ->
      nil
  end

dream_output_rate =
  cond do
    not is_nil(dream_output_per_token_env) ->
      parse_pos_int.("SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_TOKEN", dream_output_per_token_env)

    not is_nil(dream_output_per_1k_env) ->
      per_1k_to_per_token.(parse_pos_int.("SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K", dream_output_per_1k_env))

    true ->
      nil
  end

if is_nil(dream_input_rate) != is_nil(dream_output_rate) do
  raise "Dream input and output pricing env vars must be configured together"
end

dream_model_pricing =
  case dream_pricing_json_env do
    nil ->
      nil

    raw_json ->
      case Jason.decode(raw_json) do
        {:ok, map} when is_map(map) and map_size(map) > 0 ->
          Map.new(map, fn
            {name, entry} when is_binary(name) and name != "" and is_map(entry) ->
              in_r =
                cond do
                  is_integer(entry["input_microusd_per_token"]) and entry["input_microusd_per_token"] > 0 ->
                    entry["input_microusd_per_token"]

                  is_integer(entry["input_microusd_per_1k"]) and entry["input_microusd_per_1k"] > 0 ->
                    per_1k_to_per_token.(entry["input_microusd_per_1k"])

                  true ->
                    raise "SYMMETRY_DREAM_MODEL_PRICING_JSON entry for #{inspect(name)} requires positive integer input rate"
                end

              out_r =
                cond do
                  is_integer(entry["output_microusd_per_token"]) and entry["output_microusd_per_token"] > 0 ->
                    entry["output_microusd_per_token"]

                  is_integer(entry["output_microusd_per_1k"]) and entry["output_microusd_per_1k"] > 0 ->
                    per_1k_to_per_token.(entry["output_microusd_per_1k"])

                  true ->
                    raise "SYMMETRY_DREAM_MODEL_PRICING_JSON entry for #{inspect(name)} requires positive integer output rate"
                end

              {name, %{input_microusd_per_token: in_r, output_microusd_per_token: out_r}}

            {name, _entry} ->
              raise "SYMMETRY_DREAM_MODEL_PRICING_JSON entry for #{inspect(name)} must be an object with positive integer rates"
          end)

        _ ->
          raise "SYMMETRY_DREAM_MODEL_PRICING_JSON must be a non-empty JSON object"
      end
  end

pr_review_enabled = System.get_env("SYMMETRY_PR_REVIEW_ENABLED") == "1"
pr_review_endpoint = blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_ENDPOINT"))
pr_review_api_key = blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_API_KEY"))
pr_review_model = blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_MODEL"))
pr_review_poster_actor = blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_POSTER_ACTOR"))

pr_review_automation_actors =
  "SYMMETRY_PR_REVIEW_AUTOMATION_ACTORS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)

pr_review_exportable_docs =
  "SYMMETRY_PR_REVIEW_EXPORTABLE_DOCS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)

pr_review_providers =
  %{}
  |> then(fn map ->
    case blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_GITHUB_TOKEN")) do
      nil ->
        map

      token ->
        Map.put(map, :github, %{
          base_url: blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_GITHUB_BASE_URL")) || "https://api.github.com",
          token: token
        })
    end
  end)
  |> then(fn map ->
    case blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_AZURE_TOKEN")) do
      nil ->
        map

      token ->
        Map.put(map, :azure_devops, %{
          base_url: blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_AZURE_BASE_URL")) || "https://dev.azure.com",
          token: token,
          organization: blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_AZURE_ORG")),
          project: blank_to_nil.(System.get_env("SYMMETRY_PR_REVIEW_AZURE_PROJECT"))
        })
    end
  end)

config :symmetry_control, :vault_keys,
  primary: %{id: primary_key_id, key: primary_key},
  retired: Enum.map(Enum.zip(retired_key_ids, retired_keys), fn {id, key} -> %{id: id, key: key} end)

if dream_model_url || dream_model_api_key || dream_model_name || dream_model_pricing || dream_input_rate do
  dream_opts = [
    model_url: dream_model_url,
    model_api_key: dream_model_api_key,
    model_name: dream_model_name
  ]

  dream_opts =
    if dream_model_pricing,
      do: Keyword.put(dream_opts, :model_pricing, dream_model_pricing),
      else: dream_opts

  dream_opts =
    if dream_input_rate && dream_output_rate do
      dream_opts
      |> Keyword.put(:worst_case_input_microusd_per_token, dream_input_rate)
      |> Keyword.put(:worst_case_output_microusd_per_token, dream_output_rate)
    else
      dream_opts
    end

  if dream_model_url do
    has_named_pricing? =
      is_map(dream_model_pricing) and is_binary(dream_model_name) and Map.has_key?(dream_model_pricing, dream_model_name)

    has_explicit_rates? = is_integer(dream_input_rate) and is_integer(dream_output_rate)

    if not (has_named_pricing? or (is_nil(dream_model_pricing) and has_explicit_rates?)) do
      raise "SYMMETRY_DREAM_MODEL_URL requires valid Dream pricing via SYMMETRY_DREAM_MODEL_PRICING_JSON (matching SYMMETRY_DREAM_MODEL_NAME) or SYMMETRY_DREAM_INPUT_MICROUSD_PER_1K + SYMMETRY_DREAM_OUTPUT_MICROUSD_PER_1K"
    end
  end

  config :symmetry_control, :dreaming, dream_opts
end

if config_env() != :test do
  config :symmetry_control, :pr_review,
    enabled: pr_review_enabled,
    endpoint: pr_review_endpoint,
    api_key: pr_review_api_key,
    model: pr_review_model,
    poster_actor: pr_review_poster_actor,
    automation_actors: pr_review_automation_actors,
    exportable_to_pr_review: pr_review_exportable_docs,
    providers: pr_review_providers
end

trusted_proxies =
  "SYMMETRY_WEBHOOK_TRUSTED_PROXIES"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)
  |> Enum.reject(&(&1 == ""))

config :symmetry_control, :webhooks,
  trusted_proxies: trusted_proxies,
  allow_insecure_loopback: config_env() == :test and System.get_env("SYMMETRY_TEST_ALLOW_HTTP_WEBHOOK") == "1"
