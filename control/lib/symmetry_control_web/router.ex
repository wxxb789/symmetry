defmodule SymmetryControlWeb.Router do
  use SymmetryControlWeb, :router

  alias SymmetryControlWeb.Plugs.CredentialAuth
  alias SymmetryControlWeb.Plugs.CsrfOrigin

  pipeline :api do
    plug :accepts, ["json"]
  end

  pipeline :user_session do
    plug CredentialAuth, kinds: [:user_session]
  end

  pipeline :user_session_privileged do
    plug CredentialAuth, kinds: [:user_session], privileged: true
  end

  pipeline :instance_token_privileged do
    plug CredentialAuth, kinds: [:instance_token], privileged: true
  end

  pipeline :run_credential do
    plug CredentialAuth, kinds: [:instance_token, :run_token], privileged: true
  end

  pipeline :run_token do
    plug CredentialAuth, kinds: [:run_token], privileged: true
  end

  pipeline :mcp_credential do
    plug CredentialAuth, kinds: [:recall_mcp_token, :run_token], privileged: true, live: true
  end

  pipeline :csrf do
    plug CsrfOrigin
  end

  pipeline :portal_shell do
    plug :accepts, ["html"]
  end

  scope "/", SymmetryControlWeb do
    pipe_through :api

    get "/healthz", HealthController, :show
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through :api

    get "/auth/config", AuthConfigController, :show
    post "/instances/enroll", InstanceController, :enroll
    post "/instances/:instance_id/re-enroll", InstanceController, :re_enroll
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :user_session_privileged, :csrf]

    post "/instances/:instance_id/revoke", InstanceController, :revoke
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :instance_token_privileged]

    post "/recall-tokens", RecallTokenController, :create
    put "/receipts/stop-proof/:switch_id", RunController, :stop_proof
    put "/receipts/effects/:action_key", RunController, :effect_receipt
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :run_credential]

    put "/runs/:run_id/terminal/:transition_id", RunController, :terminal
  end

  scope "/api/v2", SymmetryControlWeb do
    pipe_through [:api, :run_token]

    post "/runs/:run_id/events", RunController, :events
  end

  scope "/mcp", SymmetryControlWeb do
    pipe_through [:api, :mcp_credential]

    post "/symmetry", McpController, :handle
  end

  scope "/portal/api/auth", SymmetryControlWeb do
    pipe_through :api

    post "/login/start", AuthController, :login_start
    post "/session", AuthController, :create_session
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session]

    get "/session", AuthController, :show
  end

  scope "/portal/api", SymmetryControlWeb do
    pipe_through [:api, :user_session, :csrf]

    post "/logout", AuthController, :logout
    post "/ws-grant", WsGrantController, :create
  end

  if Mix.env() in [:dev, :test] do
    scope "/portal/api/auth", SymmetryControlWeb do
      pipe_through :api

      post "/dev-login", DevAuthController, :create
    end
  end

  scope "/portal", SymmetryControlWeb do
    pipe_through :portal_shell

    get "/", PortalShellController, :index
    get "/auth/callback", PortalShellController, :index
    get "/*path", PortalShellController, :index
  end
end
