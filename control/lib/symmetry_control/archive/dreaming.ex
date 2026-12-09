defmodule SymmetryControl.Archive.Dreaming do
  @moduledoc """
  Project-scoped Team Dreaming: PG-claimed batch consolidation.

  A claim freezes the exact input `turn_id`s and `orient_transitive` lineage in
  `dream_attempt_inputs` before any model call. Lease takeover mints a fresh
  `claim_attempt_id` and a fresh spend reservation without mutating the prior
  attempt. Commit is fenced by `(claim_owner, claim_attempt_id)` and serialized
  against quarantine with `FOR SHARE` over every consumed turn.
  """

  import Ecto.Query

  alias SymmetryControl.Archive.CollectedSession
  alias SymmetryControl.Archive.CollectedTurn
  alias SymmetryControl.Archive.DreamAttemptInput
  alias SymmetryControl.Archive.DreamBatchClaim
  alias SymmetryControl.Archive.DreamClaimAttempt
  alias SymmetryControl.Archive.MemoryNote
  alias SymmetryControl.Archive.MemoryRevision
  alias SymmetryControl.Archive.MemoryRevisionInput
  alias SymmetryControl.Archive.UUID
  alias SymmetryControl.Repo

  @default_lease_seconds 120
  @default_daily_budget 5_000_000
  @default_attempt_budget 500_000
  @default_min_sessions 8
  @default_max_input_bytes 192 * 1024

  @type claim :: %{
          claim_id: binary(),
          attempt_id: binary(),
          owner: String.t(),
          project_id: binary(),
          reserved_budget_microusd: integer(),
          input_bytes: integer(),
          turns: [map()],
          orient_revisions: [map()],
          prompt: map()
        }

  @spec claim(binary(), keyword()) :: {:ok, claim()} | {:error, atom()}
  def claim(project_id, opts \\ []) do
    owner = Keyword.fetch!(opts, :owner)

    fn ->
      lock_project!(project_id)
      claim_row = lock_active_claim(project_id)

      claim_row =
        cond do
          claim_row == nil -> create_claim!(project_id, owner)
          DateTime.after?(claim_row.lease_expires_at, now()) -> Repo.rollback(:claim_held)
          claim_row.retry_count >= 2 -> reopen_exhausted!(claim_row, owner)
          true -> takeover!(claim_row, owner)
        end

      remaining = daily_remaining(project_id)

      if remaining < attempt_budget() do
        Repo.rollback(:budget_exhausted)
      end

      sessions = eligible_sessions(project_id)

      if length(sessions) < min_sessions() do
        Repo.rollback(:insufficient_evidence)
      end

      turns = gather_turns(sessions)

      if turns == [] do
        Repo.rollback(:insufficient_evidence)
      end

      orient_revisions = orient_revisions(project_id)
      transitive = transitive_inputs(orient_revisions)

      attempt_id = UUID.generate()
      input_bytes = Enum.reduce(turns, 0, fn turn, acc -> acc + byte_size(turn.content_text || "") end)

      Repo.insert_all(DreamClaimAttempt, [
        %{
          claim_attempt_id: attempt_id,
          dream_batch_id: claim_row.id,
          claim_owner: owner,
          reserved_budget_microusd: attempt_budget(),
          actual_spend_microusd: 0,
          input_bytes: input_bytes,
          started_at: now()
        }
      ])

      insert_inputs(attempt_id, turns, transitive)

      update_claim!(claim_row.id, %{claim_attempt_id: attempt_id, lease_expires_at: lease_deadline()})

      %{
        claim_id: claim_row.id,
        attempt_id: attempt_id,
        owner: owner,
        project_id: project_id,
        reserved_budget_microusd: attempt_budget(),
        input_bytes: input_bytes,
        turns:
          Enum.map(turns, fn turn ->
            %{
              "turn_id" => turn.id,
              "session_id" => turn.session_id,
              "incarnation_seq" => turn.incarnation_seq,
              "turn_seq" => turn.turn_seq,
              "role" => turn.role,
              "tool_name" => turn.tool_name,
              "files_touched" => turn.files_touched,
              "content_text" => turn.content_text,
              "occurred_at" => turn.occurred_at && DateTime.to_iso8601(turn.occurred_at)
            }
          end),
        orient_revisions:
          Enum.map(orient_revisions, fn revision ->
            %{
              "revision_id" => revision.id,
              "title" => revision.title,
              "summary_line" => revision.summary_line,
              "body_markdown" => revision.body_markdown
            }
          end),
        prompt: %{
          "project_id" => project_id,
          "orient" =>
            Enum.map(orient_revisions, fn revision ->
              %{
                "revision_id" => revision.id,
                "title" => revision.title,
                "summary_line" => revision.summary_line,
                "body_markdown" => revision.body_markdown
              }
            end),
          "turns" =>
            Enum.map(turns, fn turn ->
              %{
                "turn_id" => turn.id,
                "role" => turn.role,
                "tool_name" => turn.tool_name,
                "content_text" => turn.content_text
              }
            end),
          "transitive_turn_ids" => Enum.map(transitive, & &1.turn_id)
        }
      }
    end
    |> Repo.transaction()
    |> unwrap()
  end

  @spec enqueue(binary()) :: {:ok, Oban.Job.t()} | {:error, term()}
  def enqueue(project_id) do
    %{"project_id" => project_id}
    |> SymmetryControl.Archive.Dreaming.Worker.new()
    |> Oban.insert()
  end

  @spec fail(binary(), binary(), String.t(), term()) :: :ok
  def fail(claim_id, attempt_id, owner, reason) do
    Repo.transaction(fn ->
      case Repo.one(
             from c in DreamBatchClaim,
               where:
                 c.id == ^claim_id and c.state == "claimed" and c.claim_owner == ^owner and
                   c.claim_attempt_id == ^attempt_id,
               lock: "FOR UPDATE"
           ) do
        nil ->
          :ok

        claim ->
          Repo.update_all(from(c in DreamBatchClaim, where: c.id == ^claim.id),
            set: [state: "failed", updated_at: now()]
          )

          Repo.update_all(from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id),
            set: [finished_at: now()]
          )

          _ = reason
          :ok
      end
    end)

    :ok
  end

  @spec model() :: module()
  def model do
    :symmetry_control
    |> Application.get_env(:dreaming, [])
    |> Keyword.get(:model, SymmetryControl.Archive.Dreaming.ReqModel)
  end

  @spec budget_remaining(binary()) :: integer()
  def budget_remaining(project_id), do: daily_remaining(project_id)

  @spec now() :: DateTime.t()
  def now, do: DateTime.truncate(DateTime.utc_now(), :microsecond)

  # --- claim helpers -----------------------------------------------------

  defp dump_uuid(<<_::128>> = value), do: value
  defp dump_uuid(value) when is_binary(value), do: Ecto.UUID.dump!(value)

  defp lock_project!(project_id) do
    case Repo.query!("SELECT id FROM projects WHERE id = $1::uuid FOR UPDATE", [dump_uuid(project_id)]) do
      %{rows: [_]} -> :ok
      _ -> Repo.rollback(:project_not_found)
    end
  end

  defp lock_active_claim(project_id) do
    Repo.one(
      from c in DreamBatchClaim,
        where: c.project_id == ^project_id and c.state == "claimed",
        lock: "FOR UPDATE"
    )
  end

  defp create_claim!(project_id, owner) do
    id = UUID.generate()

    Repo.insert_all(DreamBatchClaim, [
      %{
        id: id,
        project_id: project_id,
        claim_owner: owner,
        claim_attempt_id: UUID.generate(),
        lease_expires_at: lease_deadline(),
        retry_count: 0,
        state: "claimed",
        inserted_at: now(),
        updated_at: now()
      }
    ])

    Repo.one!(from c in DreamBatchClaim, where: c.id == ^id)
  end

  defp takeover!(claim, owner) do
    update_claim!(claim.id, %{
      claim_owner: owner,
      claim_attempt_id: UUID.generate(),
      lease_expires_at: lease_deadline(),
      retry_count: claim.retry_count + 1
    })

    Repo.one!(from c in DreamBatchClaim, where: c.id == ^claim.id)
  end

  defp reopen_exhausted!(claim, owner) do
    update_claim!(claim.id, %{state: "failed"})

    Repo.insert_all(DreamBatchClaim, [
      %{
        id: UUID.generate(),
        project_id: claim.project_id,
        claim_owner: owner,
        claim_attempt_id: UUID.generate(),
        lease_expires_at: lease_deadline(),
        retry_count: 0,
        state: "claimed",
        inserted_at: now(),
        updated_at: now()
      }
    ])

    Repo.one!(from c in DreamBatchClaim, where: c.project_id == ^claim.project_id and c.state == "claimed")
  end

  defp update_claim!(claim_id, attrs) do
    attrs = Map.put(attrs, :updated_at, now())
    Repo.update_all(from(c in DreamBatchClaim, where: c.id == ^claim_id), set: Map.to_list(attrs))
  end

  defp daily_remaining(project_id) do
    spent =
      Repo.one(
        from a in DreamClaimAttempt,
          join: c in DreamBatchClaim,
          on: c.id == a.dream_batch_id,
          where: c.project_id == ^project_id and a.started_at >= ^day_start(),
          select: coalesce(sum(a.reserved_budget_microusd), 0)
      )

    max(daily_budget() - to_int(spent), 0)
  end

  defp to_int(%Decimal{} = value), do: Decimal.to_integer(value)
  defp to_int(value) when is_integer(value), do: value
  defp to_int(nil), do: 0

  defp eligible_sessions(project_id) do
    Repo.all(
      from s in CollectedSession,
        as: :session,
        where:
          s.project_id == ^project_id and not s.is_quarantined and
            s.outcome in ["succeeded", "failed", "aborted"],
        where:
          exists(
            from t in CollectedTurn,
              where:
                t.session_id == parent_as(:session).id and is_nil(t.dream_committed_at) and
                  not t.is_quarantined and not t.is_imported_seed and is_nil(t.payload_expired_at)
          ),
        order_by: [desc: s.last_activity_at],
        limit: ^max_sessions()
    )
  end

  defp gather_turns(sessions) do
    session_ids = Enum.map(sessions, & &1.id)
    limit = max_input_bytes()

    from(t in CollectedTurn,
      where:
        t.session_id in ^session_ids and is_nil(t.dream_committed_at) and not t.is_quarantined and
          not t.is_imported_seed and is_nil(t.payload_expired_at),
      order_by: [asc: t.session_id, asc: t.turn_seq],
      limit: 1_000
    )
    |> Repo.all()
    |> Enum.reduce_while({[], 0}, fn turn, {acc, used} ->
      size = byte_size(turn.content_text || "")

      if used + size > limit do
        {:halt, {acc, used}}
      else
        {:cont, {[turn | acc], used + size}}
      end
    end)
    |> elem(0)
    |> Enum.reverse()
  end

  defp orient_revisions(project_id) do
    Repo.all(
      from n in MemoryNote,
        join: r in MemoryRevision,
        on: r.id == n.current_revision_id,
        where: n.project_id == ^project_id and n.state == "active" and not r.is_quarantined,
        select: r,
        order_by: [asc: r.note_id]
    )
  end

  defp transitive_inputs(revisions) do
    revision_ids = Enum.map(revisions, & &1.id)

    if revision_ids == [] do
      []
    else
      Repo.all(
        from i in MemoryRevisionInput,
          where: i.revision_id in ^revision_ids,
          select: %{turn_id: i.turn_id},
          distinct: true
      )
    end
  end

  defp insert_inputs(attempt_id, turns, transitive) do
    gathered =
      Enum.map(turns, fn turn ->
        %{claim_attempt_id: attempt_id, turn_id: turn.id, session_id: turn.session_id, input_kind: "gathered"}
      end)

    turn_ids = Enum.map(transitive, & &1.turn_id)

    sessions =
      if turn_ids == [] do
        %{}
      else
        from(t in CollectedTurn, where: t.id in ^turn_ids, select: {t.id, t.session_id})
        |> Repo.all()
        |> Map.new()
      end

    orient =
      transitive
      |> Enum.map(fn input ->
        %{
          claim_attempt_id: attempt_id,
          turn_id: input.turn_id,
          session_id: Map.get(sessions, input.turn_id),
          input_kind: "orient_transitive"
        }
      end)
      |> Enum.reject(&is_nil(&1.session_id))

    Repo.insert_all(DreamAttemptInput, gathered, on_conflict: :nothing)
    Repo.insert_all(DreamAttemptInput, orient, on_conflict: :nothing)
    :ok
  end

  # --- config ------------------------------------------------------------

  defp config(key, default) do
    :symmetry_control
    |> Application.get_env(:dreaming, [])
    |> Keyword.get(key, default)
  end

  defp lease_deadline, do: DateTime.shift(now(), second: config(:lease_seconds, @default_lease_seconds))
  defp daily_budget, do: config(:daily_budget_microusd, @default_daily_budget)
  defp attempt_budget, do: config(:attempt_budget_microusd, @default_attempt_budget)
  defp min_sessions, do: config(:min_sessions, @default_min_sessions)
  defp max_sessions, do: config(:max_sessions, 40)
  defp max_input_bytes, do: config(:max_input_bytes, @default_max_input_bytes)

  defp day_start do
    now = DateTime.utc_now()
    DateTime.truncate(%{now | hour: 0, minute: 0, second: 0, microsecond: {0, 0}}, :microsecond)
  end

  defp unwrap({:ok, result}), do: {:ok, result}
  defp unwrap({:error, reason}) when is_atom(reason), do: {:error, reason}
  defp unwrap({:error, _other}), do: {:error, :claim_failed}
end
