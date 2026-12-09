defmodule SymmetryControl.Workrooms.EventLog do
  @moduledoc """
  Durable append-only `room_events` stream.

  Every append runs under a row lock on the parent `workrooms` row and advances
  `room_seq` by exactly one. Quarantined events are projected as content-free
  sequence tombstones so a replay window never stalls on a redacted row.
  """

  import Ecto.Query

  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Support

  @max_limit 500
  @event_columns [
    :workroom_id,
    :seq,
    :id,
    :kind,
    :thread_id,
    :client_msg_id,
    :author_kind,
    :author_user_id,
    :author_agent_profile,
    :source_run_id,
    :source_turn_id,
    :is_quarantined,
    :payload,
    :occurred_at
  ]

  @spec append!(map(), map()) :: map()
  def append!(room, attrs) do
    seq = room.room_seq + 1
    id = Ecto.UUID.generate()
    occurred_at = Support.now()

    {updated, _rows} =
      Repo.update_all(
        from(w in "workrooms",
          where: w.id == type(^room.id, :binary_id) and w.room_seq == ^room.room_seq
        ),
        set: [room_seq: seq, updated_at: occurred_at]
      )

    if updated != 1, do: Repo.rollback(:room_sequence_conflict)

    row = %{
      workroom_id: Ecto.UUID.dump!(room.id),
      seq: seq,
      id: Ecto.UUID.dump!(id),
      kind: attrs.kind,
      thread_id: Support.dump_uuid(attrs[:thread_id]),
      client_msg_id: attrs[:client_msg_id],
      author_kind: attrs.author_kind,
      author_user_id: Support.dump_uuid(attrs[:author_user_id]),
      author_agent_profile: attrs[:author_agent_profile],
      source_run_id: Support.dump_uuid(attrs[:source_run_id]),
      source_turn_id: attrs[:source_turn_id],
      is_quarantined: Map.get(attrs, :is_quarantined, false),
      payload: attrs[:payload] || %{},
      occurred_at: occurred_at
    }

    Repo.insert_all("room_events", [row])

    compact(%{
      "schema_version" => "symmetry.v2.room_event",
      "workroom_id" => room.id,
      "seq" => seq,
      "id" => id,
      "kind" => attrs.kind,
      "thread_id" => attrs[:thread_id],
      "client_msg_id" => attrs[:client_msg_id],
      "author_kind" => attrs.author_kind,
      "author_user_id" => attrs[:author_user_id],
      "author_agent_profile" => attrs[:author_agent_profile],
      "source_run_id" => attrs[:source_run_id],
      "source_turn_id" => attrs[:source_turn_id],
      "is_quarantined" => false,
      "payload" => attrs[:payload] || %{},
      "occurred_at" => DateTime.to_iso8601(occurred_at)
    })
  end

  @spec broadcast(map()) :: :ok
  def broadcast(event) do
    SymmetryControlWeb.Endpoint.broadcast("workroom:" <> event["workroom_id"], "room:event", %{event: event})
  end

  @spec system_notice!(map(), map()) :: map()
  def system_notice!(room, payload) do
    append!(room, %{
      kind: "system_notice",
      author_kind: "system",
      payload: payload
    })
  end

  @spec fetch_event!(String.t(), integer()) :: map()
  def fetch_event!(workroom_id, seq) do
    uuid = Support.uuid!(workroom_id)

    case Repo.one(
           from(e in "room_events",
             where: e.workroom_id == type(^uuid, :binary_id) and e.seq == ^seq,
             select: %{
               id: e.id,
               seq: e.seq,
               kind: e.kind,
               is_quarantined: e.is_quarantined,
               payload: e.payload
             },
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:event_not_found)
      event -> Map.update!(event, :id, &Support.uuid_string/1)
    end
  end

  @spec redact!(map(), integer(), String.t(), String.t()) :: map()
  def redact!(room, seq, actor_user_id, reason) do
    event = fetch_event!(room.id, seq)

    if event.is_quarantined do
      Repo.rollback(:already_redacted)
    end

    Repo.update_all(
      from(e in "room_events",
        where: e.workroom_id == type(^room.id, :binary_id) and e.seq == ^seq
      ),
      set: [is_quarantined: true]
    )

    {updated, _rows} =
      Repo.update_all(
        from(w in "workrooms",
          where: w.id == type(^room.id, :binary_id) and w.redaction_version == ^room.redaction_version
        ),
        set: [redaction_version: room.redaction_version + 1, updated_at: Support.now()]
      )

    if updated != 1, do: Repo.rollback(:redaction_version_conflict)

    append!(%{room | room_seq: room.room_seq, redaction_version: room.redaction_version + 1}, %{
      kind: "redaction_applied",
      author_kind: "user",
      author_user_id: actor_user_id,
      payload: %{
        "target_event_id" => event.id,
        "target_seq" => seq,
        "redaction_version" => room.redaction_version + 1,
        "reason" => reason
      }
    })
  end

  @spec list(String.t(), keyword()) :: %{events: [map()], redaction_version: non_neg_integer()}
  def list(workroom_id, opts) do
    room = Support.fetch_room!(workroom_id)
    limit = opts |> Keyword.get(:limit, 100) |> normalize_limit()

    query =
      from(e in "room_events",
        where: e.workroom_id == type(^room.id, :binary_id),
        select: map(e, ^@event_columns)
      )

    query =
      case Keyword.get(opts, :after_seq) do
        nil -> query
        seq -> where(query, [e], e.seq > ^seq)
      end

    query =
      case Keyword.get(opts, :before_seq) do
        nil -> query
        seq -> where(query, [e], e.seq < ^seq)
      end

    query =
      case Keyword.get(opts, :to_seq) do
        nil -> query
        seq -> where(query, [e], e.seq <= ^seq)
      end

    ascending? = not is_nil(Keyword.get(opts, :after_seq))
    query = if ascending?, do: order_by(query, [e], asc: e.seq), else: order_by(query, [e], desc: e.seq)

    events =
      query
      |> limit(^limit)
      |> Repo.all()
      |> Enum.map(&serialize/1)

    events = if ascending?, do: events, else: Enum.reverse(events)

    %{events: Enum.map(events, &project(&1, room)), redaction_version: room.redaction_version}
  end

  @spec active_turns(String.t()) :: [%{String.t() => String.t()}]
  def active_turns(workroom_id) do
    Support.uuid!(workroom_id)

    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where:
        e.workroom_id == type(^Support.uuid!(workroom_id), :binary_id) and
          r.state in ["claimed", "running", "stopping"] and not is_nil(r.active_turn_id),
      order_by: [asc: r.inserted_at],
      select: %{run_id: r.id, turn_id: r.active_turn_id}
    )
    |> Repo.all()
    |> Enum.map(fn %{run_id: run_id, turn_id: turn_id} ->
      %{"run_id" => Support.uuid_string(run_id), "turn_id" => turn_id}
    end)
  end

  @spec finalized_turns(String.t(), non_neg_integer()) :: [%{String.t() => String.t()}]
  def finalized_turns(workroom_id, limit \\ 20) do
    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where:
        e.workroom_id == type(^Support.uuid!(workroom_id), :binary_id) and
          not is_nil(r.last_turn_id) and r.state in ["succeeded", "failed", "stopped"],
      order_by: [desc: r.updated_at],
      limit: ^limit,
      select: %{run_id: r.id, turn_id: r.last_turn_id}
    )
    |> Repo.all()
    |> Enum.map(fn %{run_id: run_id, turn_id: turn_id} ->
      %{"run_id" => Support.uuid_string(run_id), "turn_id" => turn_id}
    end)
  end

  @spec project(map(), map()) :: map()
  def project(%{"is_quarantined" => true} = event, _room) do
    %{
      "seq" => event["seq"],
      "id" => event["id"],
      "kind" => "quarantined_tombstone",
      "redacted_event_id" => event["id"],
      "occurred_at" => event["occurred_at"]
    }
  end

  def project(event, _room), do: event

  @spec serialize(map()) :: map()
  def serialize(event) do
    compact(%{
      "schema_version" => "symmetry.v2.room_event",
      "workroom_id" => Support.uuid_string(event.workroom_id),
      "seq" => event.seq,
      "id" => Support.uuid_string(event.id),
      "kind" => event.kind,
      "thread_id" => Support.uuid_string(event.thread_id),
      "client_msg_id" => event.client_msg_id,
      "author_kind" => event.author_kind,
      "author_user_id" => Support.uuid_string(event.author_user_id),
      "author_agent_profile" => event.author_agent_profile,
      "source_run_id" => Support.uuid_string(event.source_run_id),
      "source_turn_id" => event.source_turn_id,
      "is_quarantined" => event.is_quarantined,
      "payload" => event.payload,
      "occurred_at" => DateTime.to_iso8601(event.occurred_at)
    })
  end

  defp compact(map), do: Map.reject(map, fn {_key, value} -> is_nil(value) end)

  defp normalize_limit(limit) when is_integer(limit) and limit > 0, do: min(limit, @max_limit)
  defp normalize_limit(_limit), do: 100
end
