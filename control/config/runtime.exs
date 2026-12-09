import Config

if System.get_env("PHX_SERVER") do
  config :symmetry_control, SymmetryControlWeb.Endpoint, server: true
end

config :symmetry_control, SymmetryControlWeb.Endpoint, http: [port: String.to_integer(System.get_env("PORT", "4000"))]

if config_env() != :test do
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

if config_env() == :prod do
  config :symmetry_control, SymmetryControl.Repo, pool_size: String.to_integer(System.get_env("POOL_SIZE", "10"))

  if database_url = System.get_env("DATABASE_URL") do
    config :symmetry_control, SymmetryControl.Repo, url: database_url
  end

  config :symmetry_control, SymmetryControlWeb.Endpoint,
    secret_key_base: System.fetch_env!("SECRET_KEY_BASE"),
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

dream_model_url = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_URL"))
dream_model_api_key = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_API_KEY"))
dream_model_name = blank_to_nil.(System.get_env("SYMMETRY_DREAM_MODEL_NAME"))

config :symmetry_control, :vault_keys,
  primary: %{id: primary_key_id, key: primary_key},
  retired: Enum.map(Enum.zip(retired_key_ids, retired_keys), fn {id, key} -> %{id: id, key: key} end)

if dream_model_url || dream_model_api_key || dream_model_name do
  config :symmetry_control, :dreaming,
    model_url: dream_model_url,
    model_api_key: dream_model_api_key,
    model_name: dream_model_name
end
