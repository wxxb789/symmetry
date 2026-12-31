defmodule SymmetryControl.Workrooms.EventLog do
  @moduledoc """
  Durable append-only `room_events` stream.

  Every append runs under a row lock on the parent `workrooms` row and advances
  `room_seq` by exactly one. Quarantined events are projected as content-free
  sequence tombstones so a replay window never stalls on a redacted row.
  """

  import Ecto.Query

  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs.Run
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.TurnReceipts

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
    :archive_turn_id,
    :archive_session_id,
    :archive_incarnation_seq,
    :archive_turn_seq,
    :is_quarantined,
    :payload,
    :occurred_at
  ]

  @spec append!(map(), map()) :: map()
  def append!(room, attrs) do
    seq = room.room_seq + 1
    id = Ecto.UUID.generate()
    occurred_at = Clock.now()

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
      thread_id: UUID.dump(attrs[:thread_id]),
      client_msg_id: attrs[:client_msg_id],
      author_kind: attrs.author_kind,
      author_user_id: UUID.dump(attrs[:author_user_id]),
      author_agent_profile: attrs[:author_agent_profile],
      source_run_id: UUID.dump(attrs[:source_run_id]),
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
    uuid = UUID.cast!(workroom_id)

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
      event -> Map.update!(event, :id, &UUID.string/1)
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
      set: [is_quarantined: true, payload: %{}]
    )

    # Turn receipts keep a replayable copy of the published/held event; scrub any
    # matching event/notice reference so quarantined content never remains durable.
    TurnReceipts.redact_event!(room.id, seq)

    # Scrub/suppress any undelivered run_commands carrying a copy of the redacted event.
    Repo.update_all(
      from(c in "run_commands",
        join: r in "runs",
        on: r.id == c.run_id,
        join: req in "execution_requests",
        on: req.id == r.execution_request_id,
        where:
          req.workroom_id == type(^room.id, :binary_id) and
            c.covered_room_seq == ^seq and
            c.state in ["pending", "dispatched"]
      ),
      set: [state: "rejected", payload: %{"redacted" => true, "target_seq" => seq}, updated_at: Clock.now()]
    )

    # P1-06: Also scrub payload copies in already-settled run_commands referencing this event
    # so quarantined content never remains durable in any run_commands row.
    Repo.update_all(
      from(c in "run_commands",
        join: r in "runs",
        on: r.id == c.run_id,
        join: req in "execution_requests",
        on: req.id == r.execution_request_id,
        where:
          req.workroom_id == type(^room.id, :binary_id) and
            c.covered_room_seq == ^seq and
            c.state not in ["pending", "dispatched"]
      ),
      set: [payload: %{"redacted" => true, "target_seq" => seq}, updated_at: Clock.now()]
    )

    # Scrub any held_drafts bound to this redacted event so future reconciliation cannot leak it.
    Repo.update_all(
      from(h in "held_drafts",
        where: h.workroom_id == type(^room.id, :binary_id) and h.event_seq == ^seq
      ),
      set: [missed_events: %{}, workspace_display: nil, updated_at: Clock.now()]
    )

    # P1-04 & P1-06: Scrub execution_requests.seed_payload referencing this redacted event or held draft
    # WITHOUT wiping nonsecret reconciliation routing metadata (held_event_seq, from_seq, to_seq).
    # Redact ONLY the matching event payload / embedded text copies and record a redacted tombstone entry.
    scrub_seed_payloads!(room.id, seq, event.id)

    {updated, _rows} =
      Repo.update_all(
        from(w in "workrooms",
          where: w.id == type(^room.id, :binary_id) and w.redaction_version == ^room.redaction_version
        ),
        set: [redaction_version: room.redaction_version + 1, updated_at: Clock.now()]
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

  defp scrub_seed_payloads!(room_id, seq, event_id) do
    now = Clock.now()

    rows =
      Repo.all(
        from(e in "execution_requests",
          where:
            e.workroom_id == type(^room_id, :binary_id) and
              not is_nil(e.seed_payload) and
              (e.cause_event_seq == ^seq or
                 fragment("(?->>'held_event_seq')::bigint = ?", e.seed_payload, ^seq) or
                 fragment(
                   "(jsonb_exists(?, 'from_seq') AND jsonb_exists(?, 'to_seq') AND (?->>'from_seq')::bigint <= ? AND (?->>'to_seq')::bigint >= ?)",
                   e.seed_payload,
                   e.seed_payload,
                   e.seed_payload,
                   ^seq,
                   e.seed_payload,
                   ^seq
                 )),
          select: %{id: e.id, seed_payload: e.seed_payload},
          lock: "FOR UPDATE"
        )
      )

    tombstone = %{
      "seq" => seq,
      "id" => event_id,
      "kind" => "quarantined_tombstone",
      "redacted_event_id" => event_id
    }

    Enum.each(rows, fn %{id: id, seed_payload: payload} ->
      scrubbed = scrub_single_seed_payload(payload, seq, tombstone)

      Repo.update_all(
        from(e in "execution_requests", where: e.id == ^id),
        set: [seed_payload: scrubbed, updated_at: now]
      )
    end)
  end

  defp scrub_single_seed_payload(%{} = payload, seq, tombstone) do
    redacted_seqs =
      payload
      |> Map.get("redacted_seqs", [])
      |> List.wrap()
      |> Kernel.++([seq])
      |> Enum.uniq()
      |> Enum.sort()

    payload
    |> Map.delete("body")
    |> Map.delete("diff_summary")
    |> update_embedded_event("held_event", seq, tombstone)
    |> update_embedded_event_list("missed_events", seq, tombstone)
    |> update_embedded_event_list("seed_events", seq, tombstone)
    |> Map.put("redacted", true)
    |> Map.put("redacted_seqs", redacted_seqs)
  end

  defp scrub_single_seed_payload(_other, seq, _tombstone) do
    %{"redacted" => true, "redacted_seqs" => [seq]}
  end

  defp update_embedded_event(payload, key, seq, tombstone) do
    case Map.get(payload, key) do
      %{"seq" => ^seq} -> Map.put(payload, key, tombstone)
      _ -> payload
    end
  end

  defp update_embedded_event_list(payload, key, seq, tombstone) do
    case Map.get(payload, key) do
      list when is_list(list) ->
        updated =
          Enum.map(list, fn
            %{"seq" => ^seq} -> tombstone
            other -> other
          end)

        Map.put(payload, key, updated)

      _ ->
        payload
    end
  end

  @spec list(String.t(), keyword()) :: %{events: [map()], redaction_version: non_neg_integer()}
  def list(workroom_id, opts) do
    room = Query.fetch_room!(workroom_id)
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
    uuid = UUID.cast!(workroom_id)

    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where:
        e.workroom_id == type(^uuid, :binary_id) and
          r.state in ^Run.active_states() and not is_nil(r.active_turn_id),
      order_by: [asc: r.inserted_at],
      select: %{run_id: r.id, turn_id: r.active_turn_id}
    )
    |> Repo.all()
    |> Enum.map(fn %{run_id: run_id, turn_id: turn_id} ->
      %{"run_id" => UUID.string(run_id), "turn_id" => turn_id}
    end)
  end

  @spec finalized_turns(String.t(), non_neg_integer()) :: [%{String.t() => String.t()}]
  def finalized_turns(workroom_id, limit \\ 20) do
    from(r in "runs",
      join: e in "execution_requests",
      on: e.id == r.execution_request_id,
      where:
        e.workroom_id == type(^UUID.cast!(workroom_id), :binary_id) and
          not is_nil(r.last_turn_id) and r.state in ["succeeded", "failed", "stopped"],
      order_by: [desc: r.updated_at],
      limit: ^limit,
      select: %{run_id: r.id, turn_id: r.last_turn_id}
    )
    |> Repo.all()
    |> Enum.map(fn %{run_id: run_id, turn_id: turn_id} ->
      %{"run_id" => UUID.string(run_id), "turn_id" => turn_id}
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
      "workroom_id" => UUID.string(event.workroom_id),
      "seq" => event.seq,
      "id" => UUID.string(event.id),
      "kind" => event.kind,
      "thread_id" => UUID.string(event.thread_id),
      "client_msg_id" => event.client_msg_id,
      "author_kind" => event.author_kind,
      "author_user_id" => UUID.string(event.author_user_id),
      "author_agent_profile" => event.author_agent_profile,
      "source_run_id" => UUID.string(event.source_run_id),
      "source_turn_id" => event.source_turn_id,
      "archive_turn_id" => UUID.string(Map.get(event, :archive_turn_id)),
      "archive_session_id" => UUID.string(Map.get(event, :archive_session_id)),
      "archive_incarnation_seq" => Map.get(event, :archive_incarnation_seq),
      "archive_turn_seq" => Map.get(event, :archive_turn_seq),
      "is_quarantined" => event.is_quarantined,
      "payload" => event.payload,
      "occurred_at" => DateTime.to_iso8601(event.occurred_at)
    })
  end

  defp compact(map), do: Map.reject(map, fn {_key, value} -> is_nil(value) end)

  defp normalize_limit(limit) when is_integer(limit) and limit > 0, do: min(limit, @max_limit)
  defp normalize_limit(_limit), do: 100
end
