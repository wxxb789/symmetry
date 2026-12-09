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
  @explicit_alg "RS256"
  @default_miss_cooldown_ms 30_000
  @default_failure_cooldown_ms 30_000

  def start_link(opts \\ []) do
    GenServer.start_link(__MODULE__, opts, name: __MODULE__)
  end

  @impl GenServer
  def init(opts) do
    Process.flag(:trap_exit, true)
    url = Keyword.get(opts, :jwks_url) || Settings.jwks_url() || raise "No url set for fetching JWKS!"
    refresh_interval = Keyword.get(opts, :time_interval, Settings.jwks_refresh_interval_ms())
    miss_cooldown_ms = Keyword.get(opts, :miss_cooldown_ms, @default_miss_cooldown_ms)
    failure_cooldown_ms = Keyword.get(opts, :failure_cooldown_ms, miss_cooldown_ms || @default_failure_cooldown_ms)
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
      miss_cooldown_ms: miss_cooldown_ms,
      failure_cooldown_ms: failure_cooldown_ms,
      last_miss_refresh_at_ms: nil,
      last_failure_at_ms: nil,
      miss_timer: nil,
      fetch_opts: fetch_opts,
      in_flight: nil,
      waiters: []
    }

    first_fetch_sync = Keyword.get(opts, :first_fetch_sync, false)

    state =
      if first_fetch_sync do
        apply_fetch_result(state, fetch_signers(url, fetch_opts))
      else
        state
      end

    schedule_periodic_refresh(refresh_interval)

    state =
      if first_fetch_sync do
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
        trigger_miss_refresh()
        {:error, :kid_does_not_match}

      :empty ->
        trigger_miss_refresh()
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
  def handle_info(:miss_refresh_due, state) do
    {:noreply, schedule_or_start_miss_refresh(%{state | miss_timer: nil})}
  end

  @impl GenServer
  def handle_info({:jwks_fetch_done, ref, worker_pid, result}, state) do
    case state.in_flight do
      {^ref, ^worker_pid} ->
        state = apply_fetch_result(state, result)
        reply_waiters(state.waiters, result)
        {:noreply, %{state | in_flight: nil, waiters: []}}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_info({:EXIT, worker_pid, :normal}, state) do
    case state.in_flight do
      {_ref, ^worker_pid} -> {:noreply, state}
      _other -> {:noreply, state}
    end
  end

  @impl GenServer
  def handle_info({:EXIT, worker_pid, reason}, state) do
    case state.in_flight do
      {_ref, ^worker_pid} ->
        state = record_fetch_failure(state)
        reply_waiters(state.waiters, {:error, {:refresh_crashed, reason}})
        {:noreply, %{state | in_flight: nil, waiters: []}}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_call(:force_refresh, from, %{in_flight: {_ref, _pid}} = state) do
    {:noreply, Map.update!(state, :waiters, &[from | &1])}
  end

  def handle_call(:force_refresh, from, state) do
    now_ms = System.monotonic_time(:millisecond)

    case remaining_failure_cooldown_ms(state, now_ms) do
      0 ->
        state =
          state
          |> cancel_miss_timer()
          |> ensure_refresh_task()
          |> Map.update!(:waiters, &[from | &1])

        {:noreply, state}

      _wait_ms ->
        {:reply, {:error, :refresh_cooldown}, state}
    end
  end

  @impl GenServer
  def handle_cast(:trigger_refresh, state) do
    {:noreply, schedule_or_start_miss_refresh(state)}
  end

  def handle_cast(:trigger_miss_refresh, state) do
    {:noreply, schedule_or_start_miss_refresh(state)}
  end

  def handle_cast({:cancel_waiter, ref}, state) do
    waiters = Enum.reject(state.waiters, fn {_pid, tag} -> tag == ref end)
    {:noreply, %{state | waiters: waiters}}
  end

  @doc "Triggers a rate-limited refresh for an unknown-`kid` lookup miss."
  def trigger_miss_refresh do
    case Process.whereis(__MODULE__) do
      nil -> :ok
      pid -> GenServer.cast(pid, :trigger_miss_refresh)
    end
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
        ref = make_ref()
        url = state.jwks_url
        fetch_opts = state.fetch_opts

        pid =
          spawn_link(fn ->
            result = fetch_signers(url, fetch_opts)
            send(parent, {:jwks_fetch_done, ref, self(), result})
          end)

        %{state | in_flight: {ref, pid}}
    end
  end

  defp schedule_or_start_miss_refresh(%{in_flight: {_ref, _pid}} = state), do: state

  defp schedule_or_start_miss_refresh(state) do
    now_ms = System.monotonic_time(:millisecond)
    failure_wait_ms = remaining_failure_cooldown_ms(state, now_ms)

    wait_ms =
      if lookup_signers() == :empty or not fresh?() do
        failure_wait_ms
      else
        max(failure_wait_ms, remaining_miss_cooldown_ms(state, now_ms))
      end

    case wait_ms do
      0 ->
        state
        |> cancel_miss_timer()
        |> record_miss_refresh_attempt()
        |> ensure_refresh_task()

      wait_ms when is_nil(state.miss_timer) ->
        timer = Process.send_after(self(), :miss_refresh_due, wait_ms)
        %{state | miss_timer: timer}

      _wait_ms ->
        state
    end
  end

  defp remaining_miss_cooldown_ms(%{miss_cooldown_ms: cooldown}, _now_ms) when not is_integer(cooldown) or cooldown <= 0,
    do: 0

  defp remaining_miss_cooldown_ms(%{last_miss_refresh_at_ms: nil}, _now_ms), do: 0

  defp remaining_miss_cooldown_ms(%{last_miss_refresh_at_ms: last_ms, miss_cooldown_ms: cooldown}, now_ms) do
    max(0, last_ms + cooldown - now_ms)
  end

  defp remaining_failure_cooldown_ms(%{failure_cooldown_ms: cooldown}, _now_ms)
       when not is_integer(cooldown) or cooldown <= 0, do: 0

  defp remaining_failure_cooldown_ms(%{last_failure_at_ms: nil}, _now_ms), do: 0

  defp remaining_failure_cooldown_ms(%{last_failure_at_ms: last_ms, failure_cooldown_ms: cooldown}, now_ms) do
    max(0, last_ms + cooldown - now_ms)
  end

  defp record_fetch_failure(state) do
    %{state | last_failure_at_ms: System.monotonic_time(:millisecond)}
  end

  defp record_miss_refresh_attempt(state) do
    %{state | last_miss_refresh_at_ms: System.monotonic_time(:millisecond)}
  end

  defp cancel_miss_timer(%{miss_timer: nil} = state), do: state

  defp cancel_miss_timer(%{miss_timer: timer} = state) do
    Process.cancel_timer(timer)
    %{state | miss_timer: nil}
  end

  defp fetch_signers(url, opts) do
    with {:ok, keys} <- HttpFetcher.fetch_signers(url, opts),
         {:ok, signers} <- parse_signers(keys, opts) do
      if signers == %{} do
        Logger.warning("NO VALID SIGNERS FOUND!")
      end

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

  defp apply_fetch_result(state, {:ok, signers}) do
    ensure_table()
    :ets.insert(@table, {:signers, signers, System.monotonic_time(:second)})
    %{state | last_failure_at_ms: nil}
  end

  defp apply_fetch_result(state, _error), do: record_fetch_failure(state)

  @impl GenServer
  def terminate(_reason, %{in_flight: {_ref, pid}}) when is_pid(pid) do
    Process.exit(pid, :kill)
    :ok
  end

  def terminate(_reason, _state), do: :ok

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
    case lookup_entry() do
      {:ok, signers, _fetched_at} -> {:ok, signers}
      :empty -> :empty
    end
  end

  defp lookup_entry do
    lookup_entry(@table)
  end

  @doc false
  def lookup_entry(table) do
    case :ets.lookup(table, :signers) do
      [{:signers, signers, fetched_at}] when is_map(signers) and is_integer(fetched_at) ->
        {:ok, signers, fetched_at}

      [] ->
        :empty
    end
  rescue
    ArgumentError -> :empty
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
    set_last_fetch_at(System.monotonic_time(:second))
  end

  @doc false
  def attach_telemetry, do: :ok

  @doc false
  def handle_fetch(_event, _measurements, _metadata, _config), do: record_fetch_now()

  @doc "Overrides the recorded fetch timestamp for deterministic TTL expiry tests."
  def set_last_fetch_at(monotonic_seconds) when is_integer(monotonic_seconds) do
    case lookup_entry() do
      {:ok, signers, _fetched_at} ->
        try do
          :ets.insert(@table, {:signers, signers, monotonic_seconds})
        rescue
          ArgumentError -> :ok
        end

        :ok

      :empty ->
        :ok
    end
  end

  @doc "Forgets the last successful fetch so a fresh process must observe one."
  def reset_fetch_age do
    :ets.delete(@table, :signers)
    :ok
  rescue
    ArgumentError -> :ok
  end

  def last_fetch_age_seconds do
    last_fetch_age_seconds(@table)
  end

  @doc false
  def last_fetch_age_seconds(table) do
    case lookup_entry(table) do
      :empty -> nil
      {:ok, _signers, fetched_at} -> System.monotonic_time(:second) - fetched_at
    end
  end

  def fresh? do
    fresh?(@table)
  end

  @doc false
  def fresh?(table) do
    case last_fetch_age_seconds(table) do
      nil -> false
      age -> age <= Settings.jwks_max_key_age_seconds()
    end
  end
end
