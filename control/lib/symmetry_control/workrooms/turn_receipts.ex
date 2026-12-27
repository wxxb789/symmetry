defmodule SymmetryControl.Workrooms.TurnReceipts do
  @moduledoc """
  Immutable `(run_id, turn_id)` receipts for Start, Publish and Hold.

  A turn row starts `open` with the normalized Start request digest and the scalar
  seed receipt metadata. First Publish or Hold atomically closes the row and stores
  the request digest plus the JSON-serialized response, while terminal settlement,
  switch stop, expiry and forfeiture close an open row without producing a result.
  Exact replay reads the row by `(run_id, turn_id)`; `active_turn_id` is only the
  live slot and may already be cleared. A closed row can never reopen.
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @fields [
    :status,
    :closed_reason,
    :start_request_sha256,
    :start_receipt,
    :publish_request_sha256,
    :publish_receipt,
    :hold_request_sha256,
    :hold_receipt
  ]
  @publish_fields [:silent, :event, :seq, :wakeups, :notice, :room_seq, :agent_hops_remaining]
  @hold_fields [:event, :seq, :state, :reconcile_request_id, :attempt]

  @spec lock(String.t(), String.t()) :: map() | nil
  def lock(run_id, turn_id) do
    run_id = UUID.cast!(run_id)

    Repo.one(
      from(t in "turn_receipts",
        where: t.run_id == type(^run_id, :binary_id) and t.turn_id == ^turn_id,
        select: map(t, ^@fields),
        lock: "FOR UPDATE"
      )
    )
  end

  @spec insert_open!(String.t(), String.t(), binary(), map()) :: :ok
  def insert_open!(run_id, turn_id, start_digest, stored_receipt) when is_binary(start_digest) do
    now = Clock.now()

    Repo.insert_all("turn_receipts", [
      %{
        run_id: Ecto.UUID.dump!(run_id),
        turn_id: turn_id,
        status: "open",
        start_request_sha256: start_digest,
        start_receipt: stored_receipt,
        inserted_at: now,
        updated_at: now
      }
    ])

    :ok
  end

  @spec close_published!(map() | nil, String.t(), String.t(), binary(), map()) :: :ok
  def close_published!(row, run_id, turn_id, request_digest, response) do
    stored = serialize(response, @publish_fields)
    close_with_result!(row, run_id, turn_id, "published", :publish, request_digest, stored)
  end

  @spec close_held!(map() | nil, String.t(), String.t(), binary(), map()) :: :ok
  def close_held!(row, run_id, turn_id, request_digest, response) do
    stored = serialize(response, @hold_fields)
    close_with_result!(row, run_id, turn_id, "held", :hold, request_digest, stored)
  end

  defp close_with_result!(row, run_id, turn_id, reason, kind, digest, stored) do
    now = Clock.now()
    result_col = if kind == :publish, do: :publish_receipt, else: :hold_receipt
    digest_col = if kind == :publish, do: :publish_request_sha256, else: :hold_request_sha256

    if row do
      {1, _rows} =
        Repo.update_all(
          from(t in "turn_receipts",
            where:
              t.run_id == type(^UUID.cast!(run_id), :binary_id) and t.turn_id == ^turn_id and
                t.status == "open"
          ),
          set: [
            {:status, "closed"},
            {:closed_reason, reason},
            {digest_col, digest},
            {result_col, stored},
            {:updated_at, now}
          ]
        )

      :ok
    else
      Repo.insert_all("turn_receipts", [
        %{
          digest_col => digest,
          result_col => stored,
          run_id: Ecto.UUID.dump!(run_id),
          turn_id: turn_id,
          status: "closed",
          closed_reason: reason,
          inserted_at: now,
          updated_at: now
        }
      ])

      :ok
    end
  end

  @spec close_open_for_run!(String.t(), String.t()) :: :ok
  def close_open_for_run!(run_id, reason) do
    Repo.update_all(
      from(t in "turn_receipts",
        where: t.run_id == type(^UUID.cast!(run_id), :binary_id) and t.status == "open"
      ),
      set: [status: "closed", closed_reason: reason, updated_at: Clock.now()]
    )

    :ok
  end

  @spec redact_event!(String.t(), pos_integer()) :: :ok
  def redact_event!(workroom_id, seq) when is_integer(seq) do
    workroom_uuid = UUID.cast!(workroom_id)

    receipts =
      Repo.all(
        from(t in "turn_receipts",
          join: r in "runs",
          on: r.id == t.run_id,
          join: req in "execution_requests",
          on: req.id == r.execution_request_id,
          where: req.workroom_id == type(^workroom_uuid, :binary_id),
          select: %{
            run_id: t.run_id,
            turn_id: t.turn_id,
            publish_receipt: t.publish_receipt,
            hold_receipt: t.hold_receipt
          }
        )
      )

    Enum.each(receipts, fn row ->
      publish_receipt = scrub_stored_event(row.publish_receipt, seq, ["event", "notice"])
      hold_receipt = scrub_stored_event(row.hold_receipt, seq, ["event"])

      if publish_receipt != row.publish_receipt or hold_receipt != row.hold_receipt do
        run_id = UUID.string(row.run_id)

        Repo.update_all(
          from(t in "turn_receipts",
            where: t.run_id == type(^run_id, :binary_id) and t.turn_id == ^row.turn_id
          ),
          set: [
            publish_receipt: publish_receipt,
            hold_receipt: hold_receipt,
            updated_at: Clock.now()
          ]
        )
      end
    end)

    :ok
  end

  defp scrub_stored_event(nil, _seq, _keys), do: nil

  defp scrub_stored_event(stored, seq, keys) when is_map(stored) do
    Enum.reduce(keys, stored, fn key, acc ->
      case Map.get(acc, key) do
        %{"seq" => ^seq} -> Map.put(acc, key, nil)
        _other -> acc
      end
    end)
  end

  @spec digest_matches?(binary() | nil, binary()) :: boolean()
  def digest_matches?(stored, digest) when is_binary(stored) and byte_size(stored) == byte_size(digest),
    do: Token.secure_compare(stored, digest)

  def digest_matches?(_stored, _digest), do: false

  @spec publish_response(map()) :: map()
  def publish_response(stored), do: deserialize(stored, @publish_fields)

  @spec hold_response(map()) :: map()
  def hold_response(stored) do
    stored = deserialize(stored, @hold_fields)

    %{
      replayed: true,
      event: nil,
      seq: stored[:seq],
      state: stored[:state],
      reconcile_request_id: nil
    }
  end

  @spec start_digest(map()) :: binary()
  def start_digest(params), do: CanonicalJson.sha256(params)

  @spec publish_digest(String.t(), map()) :: binary()
  def publish_digest(workroom_id, attrs) do
    CanonicalJson.sha256(%{
      "workroom_id" => workroom_id,
      "turn_id" => Params.get(attrs, :turn_id),
      "body" => Params.get(attrs, :body),
      "silence_intent" => Params.get(attrs, :silence_intent) == true,
      "thread_id" => Params.get(attrs, :thread_id),
      "mutated_files" => Params.get(attrs, :mutated_files),
      "mutated_paths" => Params.get(attrs, :mutated_paths),
      "before_head" => Params.get(attrs, :before_head),
      "after_head" => Params.get(attrs, :after_head),
      "before_status_sha256" => Params.get(attrs, :before_status_sha256),
      "after_status_sha256" => Params.get(attrs, :after_status_sha256),
      "before_content_sha256" => Params.get(attrs, :before_content_sha256),
      "after_content_sha256" => Params.get(attrs, :after_content_sha256),
      "mutating_tools" => Params.get(attrs, :mutating_tools),
      "mutation_evidence_status" => Params.get(attrs, :mutation_evidence_status),
      "observed_native_session_id" => Params.get(attrs, :observed_native_session_id),
      "workspace_display" => Params.get(attrs, :workspace_display),
      "claim_id" => Params.get(attrs, :claim_id),
      "generation" => Params.get(attrs, :generation),
      "runtime_epoch" => Params.get(attrs, :runtime_epoch)
    })
  end

  @spec hold_digest(String.t(), map()) :: binary()
  def hold_digest(workroom_id, attrs) do
    CanonicalJson.sha256(%{
      "workroom_id" => workroom_id,
      "turn_id" => Params.get(attrs, :turn_id),
      "body" => Params.get(attrs, :body),
      "observed_room_seq" => Params.get(attrs, :observed_room_seq),
      "observed_native_session_id" => Params.get(attrs, :observed_native_session_id),
      "workspace_display" => Params.get(attrs, :workspace_display),
      "claim_id" => Params.get(attrs, :claim_id),
      "generation" => Params.get(attrs, :generation),
      "runtime_epoch" => Params.get(attrs, :runtime_epoch)
    })
  end

  defp serialize(response, fields) do
    response
    |> Map.take(fields)
    |> Jason.encode!()
    |> Jason.decode!()
  end

  defp deserialize(stored, fields) when is_map(stored) do
    Map.new(fields, fn field ->
      {field, Map.get(stored, Atom.to_string(field))}
    end)
  end
end
