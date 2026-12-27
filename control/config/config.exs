import Config

config :logger, :default_formatter, format: "[$level] $message\n"

config :phoenix, :json_library, Jason

config :symmetry_control, Oban,
  repo: SymmetryControl.Repo,
  peer: Oban.Peers.Database,
  plugins: [
    {Oban.Plugins.Lifeline, rescue_after: to_timeout(minute: 5)},
    {Oban.Plugins.Cron,
     crontab: [
       {"*/15 * * * *", SymmetryControl.Archive.Dreaming.SchedulerWorker},
       {"0 3 * * *", SymmetryControl.Archive.Retention.Worker},
       {"* * * * *", SymmetryControl.Runs.ExpiryWorker}
     ]}
  ],
  queues: [archive: 2, dreaming: 1, pr_review: 1, runs: 1]

config :symmetry_control, SymmetryControl.Repo, migration_lock: :pg_advisory_lock

config :symmetry_control, SymmetryControlWeb.Endpoint,
  url: [host: "localhost"],
  adapter: Bandit.PhoenixAdapter,
  http: [http_1_options: [max_header_length: 10_000]],
  render_errors: [formats: [json: SymmetryControlWeb.ErrorJSON], layout: false],
  pubsub_server: SymmetryControl.PubSub

config :symmetry_control, :contracts, directory: Path.expand("../../contracts", __DIR__)

config :symmetry_control, :dreaming,
  model: SymmetryControl.Archive.Dreaming.ReqModel,
  model_url: nil,
  model_api_key: nil,
  model_name: nil,
  model_timeout_ms: 60_000,
  model_pricing: nil,
  worst_case_input_microusd_per_token: nil,
  worst_case_output_microusd_per_token: nil,
  worst_case_bytes_per_token: 1,
  max_input_bytes: 192 * 1024,
  max_output_tokens: 8_000,
  max_response_bytes: 128 * 1024,
  daily_budget_microusd: 5_000_000,
  attempt_budget_microusd: 500_000,
  min_sessions: 8,
  max_sessions: 40,
  lease_seconds: 120,
  adhoc_idle_minutes: 30

config :symmetry_control, :entra,
  tenant_id: nil,
  allowed_tenant_ids: [],
  client_id: nil,
  required_group_id: nil,
  clock_skew_seconds: 60,
  group_revalidation_seconds: 86_400

config :symmetry_control, :pr_review,
  enabled: false,
  endpoint: nil,
  api_key: nil,
  model: nil,
  poster_actor: nil,
  automation_actors: [],
  exportable_to_pr_review: [],
  providers: %{}

config :symmetry_control, :session,
  secure_cookies: false,
  public_origin: "http://localhost:4000",
  session_max_age_seconds: 604_800,
  login_transaction_max_age_seconds: 300

config :symmetry_control, :webhooks,
  trusted_proxies: [],
  allow_insecure_loopback: false

config :symmetry_control,
  ecto_repos: [SymmetryControl.Repo],
  generators: [timestamp_type: :utc_datetime_usec, binary_id: true]

import_config "#{config_env()}.exs"

config :tesla, JokenJwks.HttpFetcher, adapter: Tesla.Adapter.Httpc
