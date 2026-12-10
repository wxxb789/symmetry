defmodule SymmetryControl.Workrooms.ChunkTracker do
  @moduledoc """
  Supervised ETS owner for Workroom live token-chunk sequencing (P2-03).

  Owns the named ETS table independently of any Channel process lifetime so a
  joining/disconnecting browser or daemon channel never wipes live chunk marks.
  Each active `(workroom_id, run_id, turn_id)` stream is bound to a single
  server-owned producer lease (`producer_id`, channel pid + monotonic incarnation)
  with safe reconnect continuation/reset when the prior producer terminates.
  """

  use GenServer

  alias SymmetryControl.Workrooms.EventLog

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
  Serializes per-room live chunk fan-out against terminal settlement on this node (P2-03).

  `WorkroomChannel` publishes `run:token_delta` through `publish_chunk/3` and
  `Messages.publish_reply/4` finalizes via `settle_turn/4` so a late chunk can
  NEVER be broadcast after a turn's terminal settlement has cleared the stream!
  """
  @spec publish_chunk(String.t(), {String.t(), String.t(), String.t()}, map()) :: :ok | :settled
  def publish_chunk(workroom_id, stream_key, frame) do
    GenServer.call(__MODULE__, {:publish_chunk, workroom_id, stream_key, frame})
  end

  @spec settle_turn(String.t(), {String.t(), String.t(), String.t()}, [map()]) :: :ok
  def settle_turn(workroom_id, stream_key, events) do
    GenServer.call(__MODULE__, {:settle_turn, workroom_id, stream_key, events})
  end

  @spec settle_turn(String.t(), {String.t(), String.t(), String.t()}, [map()], keyword()) :: :ok
  def settle_turn(workroom_id, stream_key, events, opts) when is_list(opts) do
    GenServer.call(__MODULE__, {:settle_turn, workroom_id, stream_key, events, opts})
  end

  @spec settle_run(String.t(), String.t(), [map()]) :: :ok
  def settle_run(workroom_id, run_id, events \\ [])
      when is_binary(workroom_id) and is_binary(run_id) and is_list(events) do
    GenServer.call(__MODULE__, {:settle_run, workroom_id, run_id, events})
  end

  @impl true
  def handle_call({:publish_chunk, workroom_id, {_, _, _} = stream_key, frame}, _from, state) do
    key = flat_key(elem(stream_key, 0), elem(stream_key, 1), elem(stream_key, 2))

    case :ets.lookup(state.table, key) do
      [] ->
        {:reply, :settled, state}

      _present ->
        SymmetryControlWeb.Endpoint.broadcast("workroom:" <> workroom_id, "run:token_delta", frame)
        {:reply, :ok, state}
    end
  end

  def handle_call({:settle_turn, _workroom_id, {room_id, run_id, turn_id}, events}, _from, state) do
    do_settle_turn(room_id, run_id, turn_id, events, [], state)
  end

  def handle_call({:settle_turn, _workroom_id, {room_id, run_id, turn_id}, events, opts}, _from, state) do
    do_settle_turn(room_id, run_id, turn_id, events, opts, state)
  end

  def handle_call({:settle_run, room_id, run_id, events}, _from, state) do
    prefix = room_id <> ":" <> run_id <> ":"

    state.table
    |> :ets.tab2list()
    |> Enum.each(fn entry ->
      k = elem(entry, 0)
      if is_binary(k) and String.starts_with?(k, prefix), do: :ets.delete(state.table, k)
    end)

    Enum.each(events, fn event ->
      EventLog.broadcast(event)
    end)

    {:reply, :ok, state}
  end

  defp do_settle_turn(room_id, run_id, turn_id, events, opts, state) do
    :ets.delete(state.table, flat_key(room_id, run_id, turn_id))

    Enum.each(events, fn event ->
      EventLog.broadcast(event)
    end)

    if outcome = Keyword.get(opts, :turn_ended_outcome) do
      SymmetryControlWeb.Endpoint.broadcast("workroom:" <> room_id, "run:turn_ended", %{
        "run_id" => run_id,
        "turn_id" => turn_id,
        "outcome" => outcome
      })
    end

    {:reply, :ok, state}
  end

  @doc """
  Advances the monotonic chunk sequence for `{workroom_id, run_id, turn_id}`
  bound to server-owned `producer_id` (optionally linked to `owner_pid`).

  Enforces:
  - First chunk (`chunk_seq == 1`) claims the stream for `producer_id`.
  - While the owning producer is active (not released and its `owner_pid`, if any,
    is alive), subsequent chunks MUST come from the same `producer_id` and equal `last + 1`.
    A different live producer fails closed with `{:error, :producer_mismatch}`.
  - Once the previous producer has released the lease (e.g. clean `terminate/2` or dead pid),
    a legitimate reconnect with a fresh server-owned `producer_id` may safely resume
    strictly at `last + 1` (continuation) OR at `chunk_seq == 1` (explicit reset) and
    acquires the lease for itself (blocking any competing socket).
  """
  @spec advance({String.t(), String.t(), String.t()}, String.t(), pos_integer(), pid() | nil) ::
          {:ok, %{incarnation: pos_integer(), reset: boolean()}}
          | {:error, pos_integer()}
          | {:error, :producer_mismatch}
  def advance({room_id, run_id, turn_id}, producer_id, chunk_seq, owner_pid \\ nil)
      when is_binary(room_id) and is_binary(run_id) and is_binary(turn_id) and is_binary(producer_id) and
             is_integer(chunk_seq) and chunk_seq >= 1 do
    table = ensure_table()
    key = flat_key(room_id, run_id, turn_id)
    do_advance(table, key, producer_id, owner_pid, chunk_seq)
  end

  @doc """
  Releases producer ownership held by `producer_id` (called from `WorkroomChannel.terminate/2`)
  while preserving the stream's last `chunk_seq` watermark so a reconnecting producer can
  resume cleanly at `last + 1` (or reset at `1`) without losing sequence tracking.
  """
  @spec release_producer(String.t()) :: :ok
  def release_producer(producer_id) when is_binary(producer_id) do
    case :ets.whereis(@table) do
      :undefined ->
        :ok

      table ->
        table
        |> :ets.tab2list()
        |> Enum.each(fn
          {key, ^producer_id, _pid, last, inc} ->
            :ets.select_replace(table, [{{key, producer_id, :_, last, inc}, [], [{{key, nil, nil, last, inc}}]}])

          _other ->
            :ok
        end)

        :ok
    end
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
    settle_run(room_id, run_id, [])
  end

  defp do_advance(table, key, producer_id, owner_pid, chunk_seq) do
    case :ets.lookup(table, key) do
      [] when chunk_seq == 1 ->
        if :ets.insert_new(table, {key, producer_id, owner_pid, 1, 1}) do
          {:ok, %{incarnation: 1, reset: false}}
        else
          do_advance(table, key, producer_id, owner_pid, chunk_seq)
        end

      [] ->
        {:error, 1}

      [{^key, ^producer_id, existing_pid, last, inc}] when chunk_seq == last + 1 ->
        if :ets.select_replace(table, [
             {{key, producer_id, existing_pid, last, inc}, [], [{{key, producer_id, owner_pid, chunk_seq, inc}}]}
           ]) == 1 do
          {:ok, %{incarnation: inc, reset: false}}
        else
          do_advance(table, key, producer_id, owner_pid, chunk_seq)
        end

      [{^key, ^producer_id, _existing_pid, last, _inc}] ->
        {:error, last + 1}

      [{^key, other_producer, other_pid, last, inc}] ->
        if producer_released_or_dead?(other_producer, other_pid) do
          # Safe reconnect continuation (last + 1) or explicit stream reset (1).
          cond do
            chunk_seq == last + 1 ->
              if :ets.select_replace(table, [
                   {{key, other_producer, other_pid, last, inc}, [], [{{key, producer_id, owner_pid, chunk_seq, inc}}]}
                 ]) == 1 do
                {:ok, %{incarnation: inc, reset: false}}
              else
                do_advance(table, key, producer_id, owner_pid, chunk_seq)
              end

            chunk_seq == 1 ->
              next_inc = inc + 1

              if :ets.select_replace(table, [
                   {{key, other_producer, other_pid, last, inc}, [], [{{key, producer_id, owner_pid, 1, next_inc}}]}
                 ]) == 1 do
                {:ok, %{incarnation: next_inc, reset: true}}
              else
                do_advance(table, key, producer_id, owner_pid, chunk_seq)
              end

            true ->
              {:error, last + 1}
          end
        else
          {:error, :producer_mismatch}
        end
    end
  end

  defp producer_released_or_dead?(nil, _pid), do: true
  defp producer_released_or_dead?(_producer, pid) when is_pid(pid), do: not Process.alive?(pid)
  defp producer_released_or_dead?(_producer, _nil_pid), do: false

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
