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

if config_env() == :prod do
  config :symmetry_control, SymmetryControl.Repo, pool_size: String.to_integer(System.get_env("POOL_SIZE", "10"))

  if database_url = System.get_env("DATABASE_URL") do
    config :symmetry_control, SymmetryControl.Repo, url: database_url
  end

  config :symmetry_control, SymmetryControlWeb.Endpoint,
    secret_key_base: System.fetch_env!("SECRET_KEY_BASE"),
    url: [host: System.get_env("PHX_HOST", "localhost")]
end

if config_env() == :prod do
  config :symmetry_control, :contracts, directory: System.get_env("SYMMETRY_CONTRACTS_DIR", "/app/contracts")
end

public_origin =
  if config_env() == :prod do
    System.fetch_env!("SYMMETRY_PUBLIC_ORIGIN")
  else
    System.get_env("SYMMETRY_PUBLIC_ORIGIN", "http://localhost:4000")
  end

tenant_id = System.get_env("ENTRA_TENANT_ID")
client_id = System.get_env("ENTRA_CLIENT_ID")

allowed_tenant_ids =
  "ENTRA_ALLOWED_TENANT_IDS"
  |> System.get_env("")
  |> String.split(",", trim: true)
  |> Enum.map(&String.trim/1)

dev_auth_bypass = System.get_env("SYMMETRY_DEV_AUTH_BYPASS") == "1"

config :symmetry_control, :entra,
  tenant_id: tenant_id,
  allowed_tenant_ids: allowed_tenant_ids,
  client_id: client_id,
  required_group_id: System.get_env("ENTRA_REQUIRED_GROUP_ID"),
  jwks_url:
    System.get_env("ENTRA_JWKS_URL") ||
      if(tenant_id, do: "https://login.microsoftonline.com/#{tenant_id}/discovery/v2.0/keys"),
  issuer: System.get_env("ENTRA_ISSUER") || if(tenant_id, do: "https://login.microsoftonline.com/#{tenant_id}/v2.0")

config :symmetry_control, :session,
  public_origin: public_origin,
  secure_cookies: config_env() == :prod

if config_env() == :prod and dev_auth_bypass do
  raise "SYMMETRY_DEV_AUTH_BYPASS must never be set for a production release"
end

if config_env() != :prod do
  config :symmetry_control, :dev_auth_bypass, dev_auth_bypass
end

if config_env() == :prod do
  for variable <- ["ENTRA_TENANT_ID", "ENTRA_CLIENT_ID", "SYMMETRY_CLOAK_PRIMARY_KEY"] do
    System.fetch_env!(variable)
  end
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

if byte_size(primary_key) != 32 do
  raise "SYMMETRY_CLOAK_PRIMARY_KEY must decode to exactly 32 bytes"
end

if Enum.any?(retired_keys, &(byte_size(&1) != 32)) do
  raise "every SYMMETRY_CLOAK_RETIRED_KEYS entry must decode to exactly 32 bytes"
end

config :symmetry_control, :vault_keys, primary: primary_key, retired: retired_keys
