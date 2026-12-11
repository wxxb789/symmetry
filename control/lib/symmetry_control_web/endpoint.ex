defmodule SymmetryControlWeb.Endpoint do
  use Phoenix.Endpoint, otp_app: :symmetry_control

  socket "/socket", SymmetryControlWeb.UserSocketTransport,
    auth_token: true,
    websocket: [connect_info: [:auth_token]],
    longpoll: false

  plug Plug.Static,
    at: "/portal/assets",
    from: {:symmetry_control, "priv/static/portal/assets"},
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
  plug SymmetryControlWeb.Ingress
  plug Plug.MethodOverride
  plug Plug.Head
  plug :fetch_cookies
  plug :fetch_query_params
  plug SymmetryControlWeb.Router
end
