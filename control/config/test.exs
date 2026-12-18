import Config

config :logger, level: :warning

config :phoenix, :plug_init_mode, :runtime
config :phoenix, :stacktrace_depth, 20

config :symmetry_control, Oban,
  repo: SymmetryControl.Repo,
  queues: false,
  plugins: false,
  testing: :manual

config :symmetry_control, SymmetryControl.Repo,
  username: System.get_env("POSTGRES_USER", "postgres"),
  password: System.get_env("POSTGRES_PASSWORD", "postgres"),
  hostname: System.get_env("POSTGRES_HOST", "localhost"),
  port: String.to_integer(System.get_env("POSTGRES_PORT", "5432")),
  database: System.get_env("POSTGRES_DB", "symmetry_control_test") <> System.get_env("MIX_TEST_PARTITION", ""),
  pool: Ecto.Adapters.SQL.Sandbox,
  pool_size: min(max(System.schedulers_online() * 2, 32), 90),
  # Tasks inside one sandbox test share the owner's single connection, so concurrent
  # workroom tests serialize legitimate checkouts; the 50 ms default queue target drops
  # them instead of waiting. Keep the production defaults outside the test pool.
  queue_target: 5_000,
  queue_interval: 5_000

config :symmetry_control, SymmetryControlWeb.Endpoint,
  http: [ip: {127, 0, 0, 1}, port: 4002],
  check_origin: false,
  secret_key_base: "dGhpcy1pcy1hLXRlc3Qtb25seS1zZWNyZXQta2V5LWJhc2UtMzJieXRlcw==",
  server: false

config :symmetry_control, :allow_loopback_jwks, true
config :symmetry_control, :dev_auth_bypass, true
config :symmetry_control, :session, public_origin: "http://localhost:4002", secure_cookies: false

config :symmetry_control, :vault_keys,
  primary: %{id: "test-primary", key: :binary.copy(<<7>>, 32)},
  retired: []
