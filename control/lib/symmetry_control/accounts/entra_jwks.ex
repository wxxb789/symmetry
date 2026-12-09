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
    refresh_interval = Keyword.get(opts, :time_interval, Settings.jwks_refresh_interval_ms())

    opts =
      opts
      |> Keyword.put_new(:explicit_alg, "RS256")
      |> Keyword.put_new(:time_interval, refresh_interval)
      |> Keyword.put_new(:periodic_refresh_ms, refresh_interval)
      |> Keyword.put_new(:first_fetch_sync, true)
      |> Keyword.put_new(:http_max_retries_per_fetch, 2)
      |> Keyword.put_new(:http_delay_per_retry, 200)
      |> Keyword.put_new(:in_flight, nil)
      |> Keyword.put_new(:waiters, [])

    schedule_periodic_refresh(opts[:periodic_refresh_ms])

    case Settings.jwks_url() do
      nil -> opts
      url -> Keyword.put(opts, :jwks_url, url)
    end
  end

  @impl GenServer
  def handle_info(:periodic_refresh, state) do
    schedule_periodic_refresh(state[:periodic_refresh_ms])
    {:noreply, ensure_refresh_task(state)}
  end

  @impl GenServer
  def handle_info({:jwks_fetch_done, worker_pid, result}, state) do
    case state[:in_flight] do
      {ref, ^worker_pid} ->
        Process.demonitor(ref, [:flush])
        reply_waiters(state[:waiters], result)
        {:noreply, state |> Keyword.put(:in_flight, nil) |> Keyword.put(:waiters, [])}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_info({:DOWN, ref, :process, _pid, reason}, state) do
    case state[:in_flight] do
      {^ref, _pid} ->
        reply_waiters(state[:waiters], {:error, {:refresh_crashed, reason}})
        {:noreply, state |> Keyword.put(:in_flight, nil) |> Keyword.put(:waiters, [])}

      _other ->
        {:noreply, state}
    end
  end

  @impl GenServer
  def handle_call(:force_refresh, from, state) do
    state =
      state
      |> ensure_refresh_task()
      |> Keyword.update(:waiters, [from], &[from | &1])

    {:noreply, state}
  end

  @impl GenServer
  def handle_cast({:cancel_waiter, ref}, state) do
    waiters = Enum.reject(state[:waiters] || [], fn {_pid, tag} -> tag == ref end)
    {:noreply, Keyword.put(state, :waiters, waiters)}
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
    case state[:in_flight] do
      {ref, pid} when is_reference(ref) and is_pid(pid) ->
        state

      _none ->
        parent = self()
        url = state[:jwks_url]
        fetch_opts = Keyword.drop(state, [:in_flight, :waiters])

        {pid, ref} =
          spawn_monitor(fn ->
            result = DefaultStrategyTemplate.fetch_signers(__MODULE__, url, fetch_opts)
            send(parent, {:jwks_fetch_done, self(), result})
          end)

        Keyword.put(state, :in_flight, {ref, pid})
    end
  end

  defp reply_waiters(waiters, result) do
    Enum.each(waiters || [], fn from -> GenServer.reply(from, result) end)
  end

  defp schedule_periodic_refresh(interval) when is_integer(interval) and interval > 0 do
    if Process.whereis(__MODULE__) == self() do
      Process.send_after(self(), :periodic_refresh, interval)
    else
      # During init_opts/1 (called inside start_link before GenServer enters init), schedule
      # against the registered module name once started.
      Process.send_after(__MODULE__, :periodic_refresh, interval)
    end
  end

  defp schedule_periodic_refresh(_interval), do: :ok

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
