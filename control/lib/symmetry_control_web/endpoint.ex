defmodule SymmetryControlWeb.Endpoint do
  use Phoenix.Endpoint, otp_app: :symmetry_control

  socket "/socket", SymmetryControlWeb.UserSocket,
    auth_token: true,
    websocket: [connect_info: [:auth_token, :x_headers]],
    longpoll: false

  plug Plug.Static,
    at: "/portal/assets",
    from: {:symmetry_control, "priv/static/portal"},
    gzip: not code_reloading?,
    cache_control_for_etags: "public, max-age=31536000, immutable"

  plug Plug.Static,
    at: "/",
    from: :symmetry_control,
    gzip: not code_reloading?,
    only: ~w(assets favicon.ico robots.txt)

  if code_reloading? do
    plug Phoenix.CodeReloader
  end

  plug Plug.RequestId
  plug Plug.Telemetry, event_prefix: [:phoenix, :endpoint]

  plug Plug.Parsers,
    parsers: [:json],
    pass: ["*/*"],
    json_decoder: Jason,
    body_reader: {SymmetryControlWeb.RawBodyReader, :read_body, []}

  plug Plug.MethodOverride
  plug Plug.Head
  plug :fetch_cookies
  plug SymmetryControlWeb.Router
end
