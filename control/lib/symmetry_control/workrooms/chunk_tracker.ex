defmodule SymmetryControl.Workrooms.ChunkTracker do
  @moduledoc """
  Supervised ETS owner for Workroom live token-chunk sequencing (P2-03).

  Owns the named ETS table independently of any Channel process lifetime so a
  joining/disconnecting browser or daemon channel never wipes live chunk marks.
  Each active `(workroom_id, run_id, turn_id)` stream is bound to a single
  producer incarnation (`producer_id`, e.g. channel pid / socket transport id)
  until the turn finalizes or the producer restarts cleanly.
  """

  use GenServer

  @table :symmetry_workroom_chunk_marks

  def start_link(opts \\ []) do
    GenServer.start_link(__MODULE__, opts, name: __MODULE__)
  end

  @impl true
  def init(_opts) do
    table =
      case :ets.whereis(@table) do
        :undefined ->
          :ets.new(@table, [:named_table, :public, :set, {:write_concurrency, true}])

        ref ->
          ref
      end

    {:ok, %{table: table}}
  end

  @doc """
  Advances the monotonic chunk sequence for `{workroom_id, run_id, turn_id}`
  bound to `producer_id`.

  Enforces:
  - First chunk (`chunk_seq == 1`) claims the stream for `producer_id`.
  - Subsequent chunks MUST come from the same `producer_id` and equal `last + 1`.
  - If a different `producer_id` attempts to write to an already-claimed turn
    stream, it fails closed with `{:error, :producer_mismatch}`.
  """
  @spec advance({String.t(), String.t(), String.t()}, String.t(), pos_integer()) ::
          :ok | {:error, pos_integer()} | {:error, :producer_mismatch}
  def advance({room_id, run_id, turn_id}, producer_id, chunk_seq)
      when is_binary(room_id) and is_binary(run_id) and is_binary(turn_id) and is_binary(producer_id) and
             is_integer(chunk_seq) and chunk_seq >= 1 do
    table = ensure_table()
    key = flat_key(room_id, run_id, turn_id)
    do_advance(table, key, producer_id, chunk_seq)
  end

  @spec clear({String.t(), String.t(), String.t()}) :: :ok
  def clear({room_id, run_id, turn_id}) when is_binary(room_id) and is_binary(run_id) and is_binary(turn_id) do
    case :ets.whereis(@table) do
      :undefined ->
        :ok

      table ->
        :ets.delete(table, flat_key(room_id, run_id, turn_id))
        :ok
    end
  end

  @spec clear_for_run(String.t(), String.t()) :: :ok
  def clear_for_run(room_id, run_id) when is_binary(room_id) and is_binary(run_id) do
    case :ets.whereis(@table) do
      :undefined ->
        :ok

      table ->
        prefix = room_id <> ":" <> run_id <> ":"

        table
        |> :ets.tab2list()
        |> Enum.each(fn {k, _owner, _seq} ->
          if is_binary(k) and String.starts_with?(k, prefix), do: :ets.delete(table, k)
        end)

        :ok
    end
  end

  defp do_advance(table, key, producer_id, chunk_seq) do
    case :ets.lookup(table, key) do
      [] when chunk_seq == 1 ->
        if :ets.insert_new(table, {key, producer_id, 1}) do
          :ok
        else
          do_advance(table, key, producer_id, chunk_seq)
        end

      [] ->
        {:error, 1}

      [{^key, ^producer_id, last}] when chunk_seq == last + 1 ->
        if :ets.select_replace(table, [{{key, producer_id, last}, [], [{{key, producer_id, chunk_seq}}]}]) == 1 do
          :ok
        else
          do_advance(table, key, producer_id, chunk_seq)
        end

      [{^key, ^producer_id, last}] ->
        {:error, last + 1}

      [{^key, _other_producer, _last}] ->
        {:error, :producer_mismatch}
    end
  end

  defp flat_key(room_id, run_id, turn_id), do: room_id <> ":" <> run_id <> ":" <> turn_id

  defp ensure_table do
    case :ets.whereis(@table) do
      :undefined ->
        # Fallback only if called in an isolated unit test without the app supervisor.
        case start_link() do
          {:ok, _pid} -> :ets.whereis(@table)
          {:error, {:already_started, _pid}} -> :ets.whereis(@table)
        end

      ref ->
        ref
    end
  end
end
