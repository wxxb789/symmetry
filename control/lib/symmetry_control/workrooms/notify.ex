defmodule SymmetryControl.Workrooms.Notify do
  @moduledoc """
  The single PubSub publication seam for Workrooms.

  Nothing here writes rows: callers pass state that already committed, so a
  notification is a hint about durable truth and never the truth itself. Domain
  modules call this seam after `Repo.transaction/1` returns, which keeps
  `worktree_claims`, room events, and run commands out of uncommitted broadcasts.

  Frames travel on a dedicated `workroom:events:<id>` topic, never on the Phoenix
  channel topic `workroom:<id>`. A channel subscribes with `subscribe/1` BEFORE it
  takes its join snapshot, so no committed event can fall between snapshot and
  join return, and Phoenix's own post-join subscription can never deliver a frame
  twice.
  """

  alias SymmetryControl.Workrooms.Query
  alias SymmetryControlWeb.Endpoint

  @doc "Subscribes the calling process to one room's frames."
  @spec subscribe(String.t()) :: :ok
  def subscribe(workroom_id) when is_binary(workroom_id) do
    Endpoint.subscribe(topic(workroom_id))
  end

  @doc "Removes this process's subscription, e.g. when a join fails after subscribing."
  @spec unsubscribe(String.t()) :: :ok
  def unsubscribe(workroom_id) when is_binary(workroom_id) do
    Endpoint.unsubscribe(topic(workroom_id))
  end

  @spec event(map() | nil) :: :ok
  def event(%{"workroom_id" => workroom_id} = event) when is_binary(workroom_id) do
    Endpoint.broadcast(topic(workroom_id), "room:event", %{event: event})
  end

  def event(_event), do: :ok

  @spec events([map()]) :: :ok
  def events(events) when is_list(events), do: Enum.each(events, &event/1)

  @spec token_delta(String.t(), map()) :: :ok
  def token_delta(workroom_id, frame) when is_binary(workroom_id) and is_map(frame) do
    Endpoint.broadcast(topic(workroom_id), "run:token_delta", frame)
  end

  @spec turn_started(String.t(), map()) :: :ok
  def turn_started(workroom_id, payload) when is_binary(workroom_id) and is_map(payload) do
    Endpoint.broadcast(topic(workroom_id), "run:turn_started", payload)
  end

  @spec turn_ended(String.t(), String.t(), String.t(), String.t()) :: :ok
  def turn_ended(workroom_id, run_id, turn_id, outcome) when is_binary(workroom_id) do
    Endpoint.broadcast(topic(workroom_id), "run:turn_ended", %{
      "run_id" => run_id,
      "turn_id" => turn_id,
      "outcome" => outcome
    })
  end

  @spec run_command(String.t() | nil, map()) :: :ok
  def run_command(workroom_id, command) when is_binary(workroom_id) and is_map(command) do
    Endpoint.broadcast(topic(workroom_id), "run:command", %{
      run_id: command.run_id,
      id: command.id,
      command_seq: command.command_seq,
      kind: command.kind,
      covered_room_seq: command.covered_room_seq,
      payload: command.payload || %{}
    })
  end

  def run_command(_workroom_id, _command), do: :ok

  @doc """
  Drops cached per-socket preview authorizations for a workroom after a committed
  lease rotation, fence supersession, or turn settlement. The notification is an
  internal invalidation hint consumed by channels; it is never pushed to clients.
  """
  @spec invalidate_previews(String.t() | nil, map()) :: :ok
  def invalidate_previews(nil, _attrs), do: :ok

  def invalidate_previews(workroom_id, attrs) when is_binary(workroom_id) and is_map(attrs) do
    Endpoint.broadcast(topic(workroom_id), "preview_invalidate", attrs)
  end

  @spec room_state(String.t() | nil) :: :ok
  def room_state(nil), do: :ok

  def room_state(workroom_id) when is_binary(workroom_id) do
    if subscribed?(workroom_id) do
      case Query.room_state_projection(workroom_id) do
        {:ok, payload} -> Endpoint.broadcast(topic(workroom_id), "room:state_updated", payload)
        :none -> :ok
      end
    else
      :ok
    end
  rescue
    _ -> :ok
  end

  @spec room_state_for_task(String.t() | nil) :: :ok
  def room_state_for_task(nil), do: :ok

  def room_state_for_task(task_id) when is_binary(task_id) do
    Enum.each(Query.room_ids_for_task(task_id), &room_state/1)
  rescue
    _ -> :ok
  end

  @spec room_state_for_worktree(String.t() | nil, String.t() | nil) :: :ok
  def room_state_for_worktree(instance_id, worktree_id) when is_binary(instance_id) and is_binary(worktree_id) do
    Enum.each(Query.room_ids_for_worktree(instance_id, worktree_id), &room_state/1)
  rescue
    _ -> :ok
  end

  def room_state_for_worktree(_instance_id, _worktree_id), do: :ok

  defp topic(workroom_id), do: "workroom:events:" <> workroom_id

  defp subscribed?(workroom_id) do
    # Building a repeatable-read projection is wasted work when no local channel is
    # attached. Channels subscribe before taking their join snapshot, so a joining
    # client is already registered here. Fail open if the registry adapter differs.
    case Registry.lookup(SymmetryControl.PubSub, topic(workroom_id)) do
      [] -> false
      _ -> true
    end
  rescue
    _ -> true
  end
end
