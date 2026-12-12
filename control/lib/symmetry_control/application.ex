defmodule SymmetryControl.Application do
  @moduledoc false

  use Application

  alias SymmetryControl.Accounts.EntraJwks
  alias SymmetryControl.PrReview.Worker, as: PrReviewWorker

  @impl true
  def start(_type, _args) do
    validate_settings!()
    EntraJwks.attach_telemetry()
    PrReviewWorker.attach_telemetry()

    children =
      [
        SymmetryControl.DatabaseAuth.Cache,
        SymmetryControl.Repo,
        {Phoenix.PubSub, name: SymmetryControl.PubSub},
        {DNSCluster, query: dns_cluster_query()},
        SymmetryControlWeb.Presence,
        SymmetryControl.Workrooms.ChunkTracker,
        SymmetryControl.Workrooms.ApprovalSweeper,
        {Oban, Application.fetch_env!(:symmetry_control, Oban)},
        SymmetryControl.Vault
      ] ++ jwks_children() ++ [SymmetryControlWeb.Endpoint]

    Supervisor.start_link(children, strategy: :one_for_one, name: SymmetryControl.Supervisor)
  end

  # An unset query returns :ignore, so single-node boots start no child and never open epmd.
  defp dns_cluster_query do
    Application.get_env(:symmetry_control, :dns_cluster_query) || :ignore
  end

  defp validate_settings! do
    if Application.get_env(:symmetry_control, :require_entra_config, false) or
         not is_nil(SymmetryControl.Settings.entra(:tenant_id)) or
         not is_nil(SymmetryControl.Settings.entra(:client_id)) do
      SymmetryControl.Settings.validate_entra!()
    end
  end

  defp jwks_children do
    case SymmetryControl.Settings.jwks_url() do
      nil -> []
      _url -> [{EntraJwks, first_fetch_sync: false}]
    end
  end

  @impl true
  def config_change(changed, _new, removed) do
    SymmetryControlWeb.Endpoint.config_change(changed, removed)
    :ok
  end
end
