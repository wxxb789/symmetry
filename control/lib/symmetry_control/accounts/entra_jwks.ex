defmodule SymmetryControl.Accounts.EntraJwks do
  @moduledoc """
  Supervised JWKS poller for the single configured Microsoft Entra tenant.

  `joken_jwks` performs the refresh/backoff cycle. Symmetry pins the tenant-specific
  discovery URL and RS256, refreshes on a bounded interval, records the last successful
  fetch, and exposes the fetch age so the verifier can refuse a stale key cache instead
  of trusting an indefinitely cached signer.
  """

  use JokenJwks.DefaultStrategyTemplate

  alias SymmetryControl.Settings

  @fetch_key {__MODULE__, :last_fetch_at}
  @telemetry_id "symmetry-entra-jwks"

  def init_opts(opts) do
    opts =
      opts
      |> Keyword.put_new(:explicit_alg, "RS256")
      |> Keyword.put_new(:time_interval, Settings.jwks_refresh_interval_ms())
      |> Keyword.put_new(:first_fetch_sync, true)

    case Settings.jwks_url() do
      nil -> opts
      url -> Keyword.put(opts, :jwks_url, url)
    end
  end

  @doc "Records each successful JWKS fetch; attached once by the application supervisor."
  def attach_telemetry do
    case :telemetry.attach(@telemetry_id, [:joken_jwks, :default_strategy, :signers], &handle_fetch/4, nil) do
      :ok -> :ok
      {:error, :already_exists} -> :ok
    end
  end

  def handle_fetch(_event, _measurements, _metadata, _config) do
    :persistent_term.put(@fetch_key, System.monotonic_time(:second))
  end

  @doc "Forgets the last successful fetch so a fresh process must observe one."
  def reset_fetch_age, do: :persistent_term.erase(@fetch_key)

  def last_fetch_age_seconds do
    case :persistent_term.get(@fetch_key, nil) do
      nil -> nil
      fetched_at -> System.monotonic_time(:second) - fetched_at
    end
  end

  def fresh? do
    case last_fetch_age_seconds() do
      nil -> false
      age -> age <= Settings.jwks_max_key_age_seconds()
    end
  end
end
