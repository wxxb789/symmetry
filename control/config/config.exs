import Config

config :logger, :default_formatter, format: "[$level] $message\n"

config :phoenix, :json_library, Jason

config :symmetry_control, Oban,
  repo: SymmetryControl.Repo,
  plugins: [],
  queues: [archive: 2, dreaming: 1]

config :symmetry_control, SymmetryControl.Repo, migration_lock: :pg_advisory_lock

config :symmetry_control, SymmetryControlWeb.Endpoint,
  url: [host: "localhost"],
  adapter: Bandit.PhoenixAdapter,
  render_errors: [formats: [json: SymmetryControlWeb.ErrorJSON], layout: false],
  pubsub_server: SymmetryControl.PubSub

config :symmetry_control, :contracts, directory: Path.expand("../../contracts", __DIR__)

config :symmetry_control, :entra,
  tenant_id: nil,
  allowed_tenant_ids: [],
  client_id: nil,
  required_group_id: nil,
  clock_skew_seconds: 60,
  group_revalidation_seconds: 86_400

config :symmetry_control, :session,
  secure_cookies: false,
  public_origin: "http://localhost:4000",
  session_max_age_seconds: 604_800,
  login_transaction_max_age_seconds: 300

config :symmetry_control,
  ecto_repos: [SymmetryControl.Repo],
  generators: [timestamp_type: :utc_datetime_usec, binary_id: true]

import_config "#{config_env()}.exs"

config :tesla, JokenJwks.HttpFetcher, adapter: Tesla.Adapter.Httpc
