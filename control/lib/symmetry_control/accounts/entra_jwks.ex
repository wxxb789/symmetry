defmodule SymmetryControl.Accounts.EntraJwks do
  @moduledoc """
  Supervised JWKS poller for the single configured Microsoft Entra tenant.

  Owns a single GenServer and single-flight async fetch task instead of inheriting
  `JokenJwks.DefaultStrategyTemplate`'s blocking `:check_fetch` poller. Signers are
  served lock-free from ETS; init, periodic refresh, unknown-`kid` misses, and
  on-demand stale refreshes all coalesce onto one in-flight background worker so the
  GenServer mailbox never blocks and two upstream fetches never overlap.
  """

  @behaviour JokenJwks.SignerMatchStrategy

  use GenServer, restart: :transient

  alias Joken.Signer
  alias JokenJwks.HttpFetcher
  alias JokenJwks.SignerMatchStrategy
  alias SymmetryControl.Settings

  require Logger

  @table __MODULE__
  @fetch_key {__MODULE__, :last_fetch_at}
  @explicit_alg "RS256"

  def start_link(opts \\ []) do
    GenServer.start_link(__MODULE__, opts, name: __MODULE__)
  end

  @impl GenServer
  def init(opts) do
    url = Keyword.get(opts, :jwks_url) || Settings.jwks_url() || raise "No url set for fetching JWKS!"
    refresh_interval = Keyword.get(opts, :time_interval, Settings.jwks_refresh_interval_ms())
    [_, _, {:jws, {:alg, supported_algs}}] = JOSE.JWA.supports()

    ensure_table()

    fetch_opts =
      opts
      |> Keyword.put(:jwks_url, url)
      |> Keyword.put_new(:explicit_alg, @explicit_alg)
      |> Keyword.put_new(:jws_supported_algs, supported_algs)
      |> Keyword.put_new(:http_max_retries_per_fetch, 2)
      |> Keyword.put_new(:http_delay_per_retry, 200)

    state = %{
      jwks_url: url,
      refresh_interval: refresh_interval,
      fetch_opts: fetch_opts,
      in_flight: nil,
      waiters: []
    }

    if Keyword.get(opts, :first_fetch_sync, true) do
      _ = fetch_and_cache(url, fetch_opts)
    end

    schedule_periodic_refresh(refresh_interval)

    state =
      if Keyword.get(opts, :first_fetch_sync, true) do
        state
      else
        ensure_refresh_task(state)
      end

    {:ok, state}
  end

  @impl SignerMatchStrategy
  def match_signer_for_kid(kid, _hook_options) when is_binary(kid) do
    case lookup_signers() do
      {:ok, %{^kid => signer}} ->
        {:ok, signer}

      {:ok, _signers} ->
        trigger_refresh()
        {:error, :kid_does_not_match}

      :empty ->
        trigger_refresh()
        {:error, :no_signers_fetched}
    end
  end

  def match_signer_for_kid(_kid, _hook_options), do: {:error, :kid_does_not_match}

  @impl GenServer
  def handle_info(:periodic_refresh, state) do
    schedule_periodic_refresh(state.refresh_interval)
    {:noreply, ensure_refresh_task(state)}
  end

  @impl GenServer
  def handle_info({:jwks_fetch_done, worker_pid, result}, state) do
    case state.in_flight do
      {ref, ^worker_pid} ->
        Process.demonitor(ref, [:flush])
        reply_waiters(state.waiters, result)
        {:noreply, %{state | in_flight: nil, waiters: []}}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_info({:DOWN, ref, :process, _pid, reason}, state) do
    case state.in_flight do
      {^ref, _pid} ->
        reply_waiters(state.waiters, {:error, {:refresh_crashed, reason}})
        {:noreply, %{state | in_flight: nil, waiters: []}}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_call(:force_refresh, from, state) do
    state =
      state
      |> ensure_refresh_task()
      |> Map.update!(:waiters, &[from | &1])

    {:noreply, state}
  end

  @impl GenServer
  def handle_cast(:trigger_refresh, state) do
    {:noreply, ensure_refresh_task(state)}
  end

  def handle_cast({:cancel_waiter, ref}, state) do
    waiters = Enum.reject(state.waiters, fn {_pid, tag} -> tag == ref end)
    {:noreply, %{state | waiters: waiters}}
  end

  @doc "Triggers a non-blocking single-flight refresh if one is not already running."
  def trigger_refresh do
    case Process.whereis(__MODULE__) do
      nil -> :ok
      pid -> GenServer.cast(pid, :trigger_refresh)
    end
  end

  @doc "Forces a bounded single-flight JWKS refresh without blocking the GenServer mailbox."
  def force_refresh(timeout \\ 5_000) do
    case Process.whereis(__MODULE__) do
      nil ->
        {:error, :not_started}

      pid ->
        call_ref = Process.monitor(pid)
        send(pid, {:"$gen_call", {self(), call_ref}, :force_refresh})

        receive do
          {^call_ref, result} ->
            Process.demonitor(call_ref, [:flush])
            result

          {:DOWN, ^call_ref, :process, ^pid, reason} ->
            {:error, {:down, reason}}
        after
          timeout ->
            Process.demonitor(call_ref, [:flush])
            GenServer.cast(pid, {:cancel_waiter, call_ref})
            {:error, :timeout}
        end
    end
  end

  @doc "Returns the configured timeout for on-demand stale refreshes."
  def force_refresh_timeout_ms do
    Settings.entra(:jwks_refresh_timeout_ms, 5_000)
  end

  defp ensure_refresh_task(state) do
    case state.in_flight do
      {ref, pid} when is_reference(ref) and is_pid(pid) ->
        state

      _none ->
        parent = self()
        url = state.jwks_url
        fetch_opts = state.fetch_opts

        {pid, ref} =
          spawn_monitor(fn ->
            result = fetch_and_cache(url, fetch_opts)
            send(parent, {:jwks_fetch_done, self(), result})
          end)

        %{state | in_flight: {ref, pid}}
    end
  end

  defp fetch_and_cache(url, opts) do
    with {:ok, keys} <- HttpFetcher.fetch_signers(url, opts),
         {:ok, signers} <- parse_signers(keys, opts) do
      if signers == %{} do
        Logger.warning("NO VALID SIGNERS FOUND!")
      end

      ensure_table()
      :ets.insert(@table, {:signers, signers})
      record_fetch_now()
      {:ok, signers}
    else
      {:error, _reason} = err ->
        Logger.error("Failed to fetch JWKS signers. Reason: #{inspect(err)}")
        err

      other ->
        Logger.error("Unexpected JWKS fetch error. Reason: #{inspect(other)}")
        {:error, other}
    end
  end

  defp parse_signers(keys, opts) when is_list(keys) do
    Enum.reduce_while(keys, {:ok, %{}}, fn key, {:ok, acc} ->
      case parse_signer(key, opts) do
        {:ok, signer} -> {:cont, {:ok, Map.put(acc, key["kid"], signer)}}
        {:error, :not_signing_key} -> {:cont, {:ok, acc}}
        {:error, :not_signing_alg} -> {:cont, {:ok, acc}}
        err -> {:halt, err}
      end
    end)
  end

  defp parse_signers(_keys, _opts), do: {:error, :invalid_jwks_keys}

  defp parse_signer(key, opts) when is_map(key) do
    with {:use, true} <- {:use, key["use"] != "enc"},
         {:kid, kid} when is_binary(kid) <- {:kid, key["kid"]},
         {:ok, alg} <- resolve_alg(key["alg"], opts[:explicit_alg]),
         {:supported, true} <- {:supported, alg in opts[:jws_supported_algs]} do
      {:ok, Signer.create(alg, key)}
    else
      {:use, false} -> {:error, :not_signing_key}
      {:kid, _} -> {:error, :kid_not_binary}
      {:supported, false} -> {:error, :not_signing_alg}
      err -> err
    end
  rescue
    error ->
      Logger.error("Failed to parse JWK entry: #{inspect(error)}")
      {:error, :invalid_key_params}
  end

  defp parse_signer(_key, _opts), do: {:error, :invalid_key_params}

  defp resolve_alg(_key_alg, explicit) when is_binary(explicit), do: {:ok, explicit}
  defp resolve_alg(key_alg, _explicit) when is_binary(key_alg), do: {:ok, key_alg}
  defp resolve_alg(_key_alg, _explicit), do: {:error, :no_algorithm_supplied}

  defp ensure_table do
    case :ets.whereis(@table) do
      :undefined ->
        try do
          :ets.new(@table, [:named_table, :set, :public, read_concurrency: true])
        rescue
          ArgumentError -> @table
        end

      _tid ->
        @table
    end
  end

  defp lookup_signers do
    case :ets.whereis(@table) do
      :undefined ->
        :empty

      _tid ->
        case :ets.lookup(@table, :signers) do
          [{:signers, signers}] -> {:ok, signers}
          [] -> :empty
        end
    end
  end

  defp reply_waiters(waiters, result) do
    Enum.each(waiters || [], fn from -> GenServer.reply(from, result) end)
  end

  defp schedule_periodic_refresh(interval) when is_integer(interval) and interval > 0 do
    Process.send_after(self(), :periodic_refresh, interval)
  end

  defp schedule_periodic_refresh(_interval), do: :ok

  @doc "Records the current monotonic time as the last successful JWKS fetch."
  def record_fetch_now do
    :persistent_term.put(@fetch_key, System.monotonic_time(:second))
  end

  @doc false
  def attach_telemetry, do: :ok

  @doc false
  def handle_fetch(_event, _measurements, _metadata, _config), do: record_fetch_now()

  @doc "Overrides the recorded fetch timestamp for deterministic TTL expiry tests."
  def set_last_fetch_at(monotonic_seconds) when is_integer(monotonic_seconds) do
    :persistent_term.put(@fetch_key, monotonic_seconds)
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
