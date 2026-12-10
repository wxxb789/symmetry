defmodule SymmetryControl.Workrooms.ApprovalSweeper do
  @moduledoc """
  Supervised periodic sweeper for expired Workroom tool approval prompts (P1-08).

  Runs inside `SymmetryControl.Supervisor` independently of any connected Phoenix
  Channel so pending prompts expire durably on lease expiry even when zero clients
  are subscribed.
  """

  use GenServer

  alias SymmetryControl.Workrooms.Approvals

  require Logger

  @default_interval_ms 15_000

  def start_link(opts \\ []) do
    name = Keyword.get(opts, :name, __MODULE__)
    GenServer.start_link(__MODULE__, opts, name: name)
  end

  @doc """
  Triggers one synchronous global expiry sweep across all rooms with stale pending approvals.
  """
  @spec sweep_now(GenServer.server()) :: {:ok, [map()]} | {:error, term()}
  def sweep_now(server \\ __MODULE__) do
    GenServer.call(server, :sweep_now, 30_000)
  end

  @impl true
  def init(opts) do
    interval_ms = Keyword.get(opts, :interval_ms, configured_interval_ms())
    enabled? = Keyword.get(opts, :enabled, configured_enabled?())

    state = %{interval_ms: interval_ms, enabled?: enabled?, timer_ref: nil}

    if enabled? and interval_ms > 0 do
      {:ok, schedule_next(state)}
    else
      {:ok, state}
    end
  end

  @impl true
  def handle_call(:sweep_now, _from, state) do
    result = safe_sweep()
    {:reply, result, state}
  end

  @impl true
  def handle_info(:sweep, state) do
    _ = safe_sweep()
    {:noreply, schedule_next(state)}
  end

  def handle_info(_msg, state), do: {:noreply, state}

  defp schedule_next(%{interval_ms: ms} = state) do
    %{state | timer_ref: Process.send_after(self(), :sweep, ms)}
  end

  defp safe_sweep do
    _ = SymmetryControl.PrReview.sweep_exhausted_dispatches()
    Approvals.expire_all_stale()
  rescue
    error ->
      Logger.warning("approval sweeper error: #{Exception.message(error)}")
      {:error, error}
  catch
    :exit, reason ->
      {:error, reason}
  end

  defp configured_interval_ms do
    Application.get_env(:symmetry_control, :approval_sweeper_interval_ms, @default_interval_ms)
  end

  defp configured_enabled? do
    # Keep periodic background DB polling disabled under SQL.Sandbox by default unless
    # explicitly enabled, while keeping the GenServer supervised and callable via sweep_now/0.
    default = Application.get_env(:symmetry_control, SymmetryControl.Repo)[:pool] != Ecto.Adapters.SQL.Sandbox
    Application.get_env(:symmetry_control, :approval_sweeper_enabled, default)
  end
end
