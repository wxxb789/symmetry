defmodule SymmetryControl.Archive.Dreaming do
  @moduledoc """
  Project-scoped Team Dreaming: PG-claimed batch consolidation.

  A claim freezes the exact input `turn_id`s and `orient_transitive` lineage in
  `dream_attempt_inputs` before any model call. Lease takeover mints a fresh
  `claim_attempt_id` and a fresh spend reservation without mutating the prior
  attempt. Before dispatching to the model, `prepare_dispatch/1` rehydrates and
  revalidates the exact frozen snapshot against quarantine. Spend is settled on
  `dream_claim_attempts` on every model outcome regardless of whether commit
  succeeds or loses a lease race.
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
  @default_max_output_tokens 8_000
  @default_adhoc_idle_minutes 30
  # Conservative worst-case pricing ceiling in microUSD per token
  # (defaults: $15 / 1M input tokens, $75 / 1M output tokens; 1 byte <= 1 token worst-case).
  @default_worst_case_input_microusd_per_token 15
  @default_worst_case_output_microusd_per_token 75
  # Conservative bytes-per-token divisor for worst-case prompt token upper bound
  # (default 1 byte/token so worst-case prompt token count never underestimates).
  @default_worst_case_bytes_per_token 1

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

      if remaining <= 0 do
        Repo.rollback(:budget_exhausted)
      end

      sessions = eligible_sessions(project_id)

      if length(sessions) < min_sessions() do
        Repo.rollback(:insufficient_evidence)
      end

      limit = max_input_bytes()

      {_orient_revisions, orient_payload, transitive, base_prompt_bytes} =
        build_bounded_orient(project_id, limit)

      remaining_for_turns = max(limit - base_prompt_bytes, 0)
      {turns, prompt_turns, total_prompt_bytes} = gather_bounded_turns(sessions, remaining_for_turns, base_prompt_bytes)

      if turns == [] do
        Repo.rollback(:insufficient_evidence)
      end

      attempt_id = UUID.generate()

      # Derive a fixed-point reservation from ONE canonical final JSON encoding
      # so `max_cost_microusd` digit-width growth (e.g. 99_990 -> 100_005 -> 100_020)
      # converges before persisting the attempt reservation.
      {prompt, final_encoded_bytes, reserved_budget} =
        resolve_fixed_point_prompt(
          build_final_request_payload(
            project_id,
            orient_payload,
            prompt_turns,
            Enum.map(transitive, & &1.turn_id),
            attempt_budget()
          ),
          attempt_budget(),
          max_output_tokens()
        )

      if final_encoded_bytes > limit do
        Repo.rollback(:input_budget_exceeded)
      end

      if remaining < reserved_budget do
        Repo.rollback(:budget_exhausted)
      end

      input_bytes = max(final_encoded_bytes, total_prompt_bytes)

      Repo.insert_all(DreamClaimAttempt, [
        %{
          claim_attempt_id: attempt_id,
          dream_batch_id: claim_row.id,
          claim_owner: owner,
          reserved_budget_microusd: reserved_budget,
          actual_spend_microusd: 0,
          input_bytes: input_bytes,
          dispatch_state: "claimed",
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
        reserved_budget_microusd: reserved_budget,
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
        orient_revisions: orient_payload,
        prompt: prompt
      }
    end
    |> Repo.transaction()
    |> unwrap()
  end

  @doc """
  Rehydrates and revalidates the exact frozen attempt snapshot and atomically
  transitions the attempt to `dispatch_state = "dispatching"` (recording
  `dispatched_at`) under ordered `FOR SHARE` row locks (`turns -> sessions ->
  orient_revisions`). Aborts with `{:error, :quarantined_input}` or
  `{:error, :stale_claim}` if any gathered or transitive Orient input (or
  parent session) was quarantined, or if Quarantine revoked the attempt.
  """
  @spec prepare_dispatch(claim()) :: {:ok, map()} | {:error, atom()}
  def prepare_dispatch(%{
        claim_id: claim_id,
        attempt_id: attempt_id,
        owner: owner,
        project_id: project_id,
        orient_revisions: orient_payload,
        prompt: original_prompt
      }) do
    # Execute the entire pre-dispatch rehydration & quarantine check inside a
    # single transaction that acquires `FOR SHARE` row locks in deterministic
    # ascending UUID order (`turns -> sessions -> orient_revisions`) matching
    # `Quarantine`'s `FOR UPDATE` lock order. Any in-flight quarantine commit
    # either finishes before our locks (so we see `is_quarantined = true` and
    # abort) or waits until our coherent rehydration completes.
    result =
      Repo.transaction(fn ->
        claim_row =
          Repo.one(from c in DreamBatchClaim, where: c.id == ^claim_id, lock: "FOR UPDATE")

        cond do
          is_nil(claim_row) or claim_row.state != "claimed" or claim_row.claim_owner != owner or
              claim_row.claim_attempt_id != attempt_id ->
            Repo.rollback(:stale_claim)

          DateTime.after?(now(), claim_row.lease_expires_at) ->
            Repo.rollback(:stale_claim)

          true ->
            inputs =
              Repo.all(
                from i in DreamAttemptInput,
                  where: i.claim_attempt_id == ^attempt_id,
                  select: %{turn_id: i.turn_id, session_id: i.session_id, input_kind: i.input_kind}
              )

            if inputs == [] do
              Repo.rollback(:no_inputs)
            end

            turn_ids = Enum.map(inputs, & &1.turn_id)
            session_ids = inputs |> Enum.map(& &1.session_id) |> Enum.uniq()
            gathered_ids = inputs |> Enum.filter(&(&1.input_kind == "gathered")) |> Enum.map(& &1.turn_id)

            # Acquire FOR SHARE locks in deterministic ascending UUID order matching
            # Quarantine (`turns -> sessions`) so a quarantine commit in flight
            # cannot race past pre-dispatch rehydration.
            turns =
              Repo.all(
                from t in CollectedTurn,
                  where: t.id in ^turn_ids,
                  order_by: [asc: t.id],
                  lock: "FOR SHARE"
              )

            sessions =
              Repo.all(
                from s in CollectedSession,
                  where: s.id in ^session_ids,
                  order_by: [asc: s.id],
                  lock: "FOR SHARE"
              )

            orient_ids = Enum.map(orient_payload, & &1["revision_id"])

            orient_revisions =
              if orient_ids == [] do
                []
              else
                Repo.all(
                  from r in MemoryRevision,
                    where: r.id in ^orient_ids,
                    order_by: [asc: r.id],
                    lock: "FOR SHARE"
                )
              end

            # Acquire attempt lock AFTER turns/sessions/orient_revisions so
            # prepare_dispatch and Quarantine share ONE global lock order
            # (`turns -> sessions -> attempts`) and can never deadlock.
            attempt_row =
              Repo.one(from a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id, lock: "FOR UPDATE")

            gathered_turns = Enum.filter(turns, &(&1.id in gathered_ids))

            cond do
              is_nil(attempt_row) or attempt_row.dispatch_state == "revoked" ->
                Repo.rollback(:quarantined_input)

              attempt_row.dispatch_state != "claimed" ->
                Repo.rollback(:stale_claim)

              length(turns) != length(turn_ids) ->
                Repo.rollback(:missing_input)

              Enum.any?(turns, & &1.is_quarantined) ->
                Repo.rollback(:quarantined_input)

              Enum.any?(sessions, &(&1.is_quarantined or &1.project_id != project_id)) ->
                Repo.rollback(:quarantined_input)

              Enum.any?(sessions, &(&1.origin_kind != "human")) ->
                Repo.rollback(:untrusted_origin)

              Enum.any?(gathered_turns, &(not is_nil(&1.payload_expired_at))) ->
                Repo.rollback(:expired_input)

              length(orient_revisions) != length(orient_ids) ->
                Repo.rollback(:quarantined_input)

              Enum.any?(orient_revisions, &(&1.is_quarantined or &1.disposition == "rejected")) ->
                Repo.rollback(:quarantined_input)

              true ->
                turn_map = Map.new(turns, &{&1.id, &1})

                fresh_prompt_turns =
                  Enum.map(original_prompt["turns"] || [], fn entry ->
                    t = Map.fetch!(turn_map, entry["turn_id"])
                    prompt_turn(t)
                  end)

                rev_map = Map.new(orient_revisions, &{&1.id, &1})

                fresh_orient =
                  Enum.map(orient_payload, fn entry ->
                    r = Map.fetch!(rev_map, entry["revision_id"])
                    orient_entry(r)
                  end)

                fresh_prompt =
                  original_prompt
                  |> Map.put("orient", fresh_orient)
                  |> Map.put("turns", fresh_prompt_turns)
                  |> Map.put("max_tokens", max_output_tokens())
                  |> Map.put("max_output_tokens", max_output_tokens())
                  |> Map.put("max_completion_tokens", max_output_tokens())
                  |> Map.put("max_cost_microusd", attempt_row.reserved_budget_microusd)
                  |> maybe_put_model_name()

                fresh_bytes = byte_size(Jason.encode!(fresh_prompt))
                fresh_cost = worst_case_attempt_microusd(fresh_bytes, max_output_tokens())

                cond do
                  fresh_bytes > max_input_bytes() ->
                    Repo.rollback(:input_budget_exceeded)

                  fresh_cost > attempt_row.reserved_budget_microusd ->
                    Repo.rollback(:cost_limit_exceeded)

                  true ->
                    :ok
                end

                Repo.update_all(
                  from(a in DreamClaimAttempt,
                    where: a.claim_attempt_id == ^attempt_id and a.dispatch_state == "claimed"
                  ),
                  set: [dispatch_state: "dispatching", dispatched_at: now()]
                )

                fresh_prompt
            end
        end
      end)

    case result do
      {:ok, fresh_prompt} -> {:ok, fresh_prompt}
      {:error, reason} when is_atom(reason) -> {:error, reason}
      {:error, _other} -> {:error, :dispatch_check_failed}
    end
  end

  @doc """
  Atomic point-of-no-return admission transition executed immediately before
  invoking the model adapter. Under ordered `FOR SHARE` locks on frozen turns,
  sessions, and Orient revisions plus `FOR UPDATE` on the attempt row, this
  atomically transitions `dispatching -> in_flight` (recording `admitted_at`)
  ONLY if zero frozen inputs or Orient revisions are quarantined and the attempt
  was not revoked.

  - Any Quarantine committing BEFORE this transaction transitions the attempt to
    `revoked`, so `admit_dispatch_egress/4` rejects with `{:error, :quarantined_input}`
    and the worker NEVER invokes `propose`/`Req.post`.
  - Any Quarantine committing AFTER this transaction observes `in_flight` and
    marks the attempt `quarantine_pending_abort` (never misrepresenting an
    already-admitted egress call as revoked pre-egress), ensuring `Commit`
    unconditionally rejects its output.
  """
  @spec admit_dispatch_egress(binary(), binary(), String.t(), [map()]) :: :ok | {:error, atom()}
  def admit_dispatch_egress(claim_id, attempt_id, owner, orient_payload \\ []) do
    result =
      Repo.transaction(fn ->
        # Lock the active claim row FOR UPDATE FIRST (matching `Commit.commit/5`
        # and `claim/2`'s `dream_batch_claims -> turns -> sessions -> attempts`
        # lock order) so lease takeover and final egress admission serialize
        # strictly on PostgreSQL row locks.
        claim_row =
          Repo.one(from c in DreamBatchClaim, where: c.id == ^claim_id, lock: "FOR UPDATE")

        :telemetry.execute(
          [:symmetry_control, :archive, :dreaming, :admit_claim_locked],
          %{count: 1},
          %{claim_id: claim_id, claim_attempt_id: attempt_id}
        )

        current_time = now()

        cond do
          is_nil(claim_row) or claim_row.state != "claimed" or claim_row.claim_owner != owner or
              claim_row.claim_attempt_id != attempt_id ->
            Repo.rollback(:stale_claim)

          DateTime.after?(current_time, claim_row.lease_expires_at) ->
            Repo.rollback(:stale_claim)

          true ->
            inputs =
              Repo.all(
                from i in DreamAttemptInput,
                  where: i.claim_attempt_id == ^attempt_id,
                  select: %{turn_id: i.turn_id, session_id: i.session_id}
              )

            if inputs == [] do
              Repo.rollback(:no_inputs)
            end

            turn_ids = Enum.map(inputs, & &1.turn_id)
            session_ids = inputs |> Enum.map(& &1.session_id) |> Enum.uniq()
            orient_ids = orient_payload |> Enum.map(& &1["revision_id"]) |> Enum.reject(&is_nil/1)

            # Match the exact global lock order (`turns -> sessions -> orient_revisions -> attempts`)
            # used by `prepare_dispatch` and `Quarantine`.
            turns =
              Repo.all(
                from t in CollectedTurn,
                  where: t.id in ^turn_ids,
                  order_by: [asc: t.id],
                  lock: "FOR SHARE"
              )

            sessions =
              Repo.all(
                from s in CollectedSession,
                  where: s.id in ^session_ids,
                  order_by: [asc: s.id],
                  lock: "FOR SHARE"
              )

            orient_revisions =
              if orient_ids == [] do
                []
              else
                Repo.all(
                  from r in MemoryRevision,
                    where: r.id in ^orient_ids,
                    order_by: [asc: r.id],
                    lock: "FOR SHARE"
                )
              end

            attempt_row =
              Repo.one(from a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id, lock: "FOR UPDATE")

            cond do
              is_nil(attempt_row) or attempt_row.dispatch_state in ["revoked", "quarantine_pending_abort"] ->
                Repo.rollback(:quarantined_input)

              attempt_row.dispatch_state != "dispatching" ->
                Repo.rollback(:stale_claim)

              length(turns) != length(turn_ids) ->
                Repo.rollback(:missing_input)

              Enum.any?(turns, & &1.is_quarantined) ->
                Repo.rollback(:quarantined_input)

              Enum.any?(sessions, &(&1.is_quarantined or &1.origin_kind != "human")) ->
                Repo.rollback(:quarantined_input)

              length(orient_revisions) != length(orient_ids) ->
                Repo.rollback(:quarantined_input)

              Enum.any?(orient_revisions, &(&1.is_quarantined or &1.disposition == "rejected")) ->
                Repo.rollback(:quarantined_input)

              true ->
                # Re-verify lease expiry right at the atomic transition while
                # holding FOR UPDATE on both `dream_batch_claims` and `dream_claim_attempts`.
                admit_time = now()

                if DateTime.after?(admit_time, claim_row.lease_expires_at) do
                  Repo.rollback(:stale_claim)
                end

                {1, _} =
                  Repo.update_all(
                    from(a in DreamClaimAttempt,
                      where: a.claim_attempt_id == ^attempt_id and a.dispatch_state == "dispatching"
                    ),
                    set: [dispatch_state: "in_flight", admitted_at: admit_time]
                  )

                :ok
            end
        end
      end)

    case result do
      {:ok, :ok} -> :ok
      {:error, reason} when is_atom(reason) -> {:error, reason}
      {:error, _other} -> {:error, :dispatch_check_failed}
    end
  end

  @doc "Backwards-compatible alias for `admit_dispatch_egress/4`."
  @spec verify_dispatch_egress(binary(), binary(), String.t()) :: :ok | {:error, atom()}
  def verify_dispatch_egress(claim_id, attempt_id, owner), do: admit_dispatch_egress(claim_id, attempt_id, owner, [])

  @doc """
  Deterministic worst-case provider spend ceiling in microUSD for a prompt of
  `prompt_bytes` with `max_output_tokens`, using configured worst-case model rates.
  """
  @spec worst_case_attempt_microusd(non_neg_integer(), non_neg_integer()) :: non_neg_integer()
  def worst_case_attempt_microusd(prompt_bytes, output_tokens)
      when is_integer(prompt_bytes) and is_integer(output_tokens) do
    bytes_per_token = max(config(:worst_case_bytes_per_token, @default_worst_case_bytes_per_token), 1)
    {in_rate, out_rate} = worst_case_rates()
    est_in_tokens = div(prompt_bytes + bytes_per_token - 1, bytes_per_token)
    est_in_tokens * in_rate + max(output_tokens, 0) * out_rate
  end

  @doc """
  Iterates `max_cost_microusd` to a fixed point on the canonical wire JSON
  encoding so `max(floor_budget, worst_case_attempt_microusd(byte_size(Jason.encode!(prompt)), max_output_tokens))`
  equals `prompt["max_cost_microusd"]` exactly (converges in <= 3 steps).
  """
  @spec resolve_fixed_point_prompt(map(), non_neg_integer(), non_neg_integer()) ::
          {map(), non_neg_integer(), non_neg_integer()}
  def resolve_fixed_point_prompt(base_prompt, floor_budget, max_out) when is_map(base_prompt) do
    do_resolve_fixed_point(base_prompt, floor_budget, max_out, 5)
  end

  defp do_resolve_fixed_point(prompt, floor_budget, max_out, attempts_left) do
    encoded_bytes = prompt |> Jason.encode!() |> byte_size()
    ceiling = worst_case_attempt_microusd(encoded_bytes, max_out)
    reserved = max(floor_budget, ceiling)

    if prompt["max_cost_microusd"] == reserved or attempts_left <= 0 do
      final_prompt = Map.put(prompt, "max_cost_microusd", reserved)
      {final_prompt, final_prompt |> Jason.encode!() |> byte_size(), reserved}
    else
      do_resolve_fixed_point(Map.put(prompt, "max_cost_microusd", reserved), floor_budget, max_out, attempts_left - 1)
    end
  end

  @spec worst_case_rates() :: {pos_integer(), pos_integer()}
  def worst_case_rates do
    pricing = config(:model_pricing, nil)
    model_name = config(:model_name, nil)

    case is_map(pricing) and is_binary(model_name) and Map.get(pricing, model_name) do
      %{input_microusd_per_token: in_r, output_microusd_per_token: out_r}
      when is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 ->
        {in_r, out_r}

      {in_r, out_r} when is_integer(in_r) and in_r > 0 and is_integer(out_r) and out_r > 0 ->
        {in_r, out_r}

      _ ->
        in_rate = max(config(:worst_case_input_microusd_per_token, @default_worst_case_input_microusd_per_token), 1)
        out_rate = max(config(:worst_case_output_microusd_per_token, @default_worst_case_output_microusd_per_token), 1)
        {in_rate, out_rate}
    end
  end

  @doc """
  Records settled actual spend against `dream_claim_attempts` independently of
  whether the proposal committed or lost its lease, so daily budget accounting
  never ignores spent calls.
  """
  @spec settle_spend(binary(), integer()) :: :ok
  def settle_spend(attempt_id, spend_microusd) when is_integer(spend_microusd) do
    clamped = max(spend_microusd, 0)

    Repo.update_all(
      from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id),
      set: [actual_spend_microusd: clamped, dispatch_state: "completed", finished_at: now()]
    )

    :ok
  end

  def settle_spend(attempt_id, _spend), do: settle_spend(attempt_id, 0)

  @spec enqueue(binary()) :: {:ok, Oban.Job.t()} | {:error, term()}
  def enqueue(project_id) do
    %{"project_id" => project_id}
    |> SymmetryControl.Archive.Dreaming.Worker.new()
    |> Oban.insert()
  end

  @spec fail(binary(), binary(), String.t(), term(), keyword()) :: :ok
  def fail(claim_id, attempt_id, owner, reason, opts \\ []) do
    actual_spend = Keyword.get(opts, :actual_spend_microusd)

    Repo.transaction(fn ->
      if is_integer(actual_spend) do
        settle_spend(attempt_id, actual_spend)
      else
        Repo.update_all(
          from(a in DreamClaimAttempt, where: a.claim_attempt_id == ^attempt_id and is_nil(a.finished_at)),
          set: [dispatch_state: "completed", finished_at: now()]
        )
      end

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

  @spec adhoc_idle_cutoff() :: DateTime.t()
  def adhoc_idle_cutoff, do: DateTime.shift(now(), minute: -adhoc_idle_minutes())

  # --- claim helpers -----------------------------------------------------

  defp lock_project!(project_id) do
    case Repo.query!("SELECT id FROM projects WHERE id = $1::uuid FOR UPDATE", [UUID.dump(project_id)]) do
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
    create_claim!(claim.project_id, owner)
  end

  defp update_claim!(claim_id, attrs) do
    attrs = Map.put(attrs, :updated_at, now())
    Repo.update_all(from(c in DreamBatchClaim, where: c.id == ^claim_id), set: Map.to_list(attrs))
  end

  # Account for ALL outstanding/in-flight reservations (even attempts started before
  # UTC midnight rollover) PLUS all settled attempts whose `started_at`,
  # `dispatched_at`, `admitted_at`, OR `finished_at` (settlement time) falls in
  # the current UTC day, so yesterday's attempt dispatched/settled after UTC
  # midnight NEVER vanishes from today's daily budget.
  defp daily_remaining(project_id) do
    %{rows: [[spent]]} =
      Repo.query!(
        """
        SELECT COALESCE(SUM(
          CASE
            WHEN a.finished_at IS NULL THEN GREATEST(a.reserved_budget_microusd, a.actual_spend_microusd)
            ELSE a.actual_spend_microusd
          END
        ), 0)
        FROM dream_claim_attempts a
        JOIN dream_batch_claims c ON c.id = a.dream_batch_id
        WHERE c.project_id = $1::uuid
          AND (
            a.finished_at IS NULL
            OR a.started_at >= $2
            OR a.dispatched_at >= $2
            OR a.admitted_at >= $2
            OR a.finished_at >= $2
          )
        """,
        [UUID.dump(project_id), day_start()]
      )

    max(daily_budget() - to_int(spent), 0)
  end

  defp to_int(%Decimal{} = value), do: Decimal.to_integer(value)
  defp to_int(value) when is_integer(value), do: value
  defp to_int(nil), do: 0

  defp eligible_sessions(project_id) do
    idle_cutoff = adhoc_idle_cutoff()

    Repo.all(
      from s in CollectedSession,
        as: :session,
        where:
          s.project_id == ^project_id and not s.is_quarantined and s.origin_kind == "human" and
            (s.outcome in ["succeeded", "failed", "aborted"] or
               (s.origin == "local_adhoc" and is_nil(s.outcome) and s.last_activity_at <= ^idle_cutoff)),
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

  defp build_bounded_orient(project_id, max_bytes) do
    # Reserve at least half the prompt budget for gathered turns so Orient can never starve Gather.
    orient_cap = div(max_bytes, 2)

    envelope_overhead =
      project_id
      |> build_final_request_payload([], [], [], attempt_budget())
      |> Jason.encode!()
      |> byte_size()

    revisions = orient_revisions(project_id)
    transitive_by_rev = transitive_inputs_by_revision(revisions)

    {kept_revs, kept_payload, kept_transitive, used} =
      Enum.reduce_while(revisions, {[], [], MapSet.new(), envelope_overhead}, fn rev,
                                                                                 {rev_acc, payload_acc, trans_acc,
                                                                                  bytes_acc} ->
        entry = orient_entry(rev)
        entry_bytes = byte_size(Jason.encode!(entry)) + 1
        new_trans = Map.get(transitive_by_rev, rev.id, [])
        added_trans = Enum.reject(new_trans, &MapSet.member?(trans_acc, &1))
        # Each UUID in JSON array is ~39 bytes ("<36-char-uuid>",)
        trans_bytes = length(added_trans) * 39

        if bytes_acc + entry_bytes + trans_bytes > orient_cap do
          {:halt, {rev_acc, payload_acc, trans_acc, bytes_acc}}
        else
          next_trans = Enum.reduce(added_trans, trans_acc, &MapSet.put(&2, &1))
          {:cont, {[rev | rev_acc], [entry | payload_acc], next_trans, bytes_acc + entry_bytes + trans_bytes}}
        end
      end)

    transitive_list = kept_transitive |> MapSet.to_list() |> Enum.sort() |> Enum.map(&%{turn_id: &1})
    {Enum.reverse(kept_revs), Enum.reverse(kept_payload), transitive_list, used}
  end

  defp gather_bounded_turns(sessions, budget_bytes, base_bytes) do
    session_ids = Enum.map(sessions, & &1.id)

    {turns, prompt_turns, used} =
      from(t in CollectedTurn,
        where:
          t.session_id in ^session_ids and is_nil(t.dream_committed_at) and not t.is_quarantined and
            not t.is_imported_seed and is_nil(t.payload_expired_at),
        order_by: [asc: t.session_id, asc: t.turn_seq],
        limit: 1_000
      )
      |> Repo.all()
      |> Enum.reduce_while({[], [], 0}, fn turn, {turn_acc, prompt_acc, used} ->
        entry = prompt_turn(turn)
        entry_bytes = byte_size(Jason.encode!(entry)) + 1

        if used + entry_bytes > budget_bytes do
          {:halt, {turn_acc, prompt_acc, used}}
        else
          {:cont, {[turn | turn_acc], [entry | prompt_acc], used + entry_bytes}}
        end
      end)

    {Enum.reverse(turns), Enum.reverse(prompt_turns), base_bytes + used}
  end

  defp orient_entry(revision) do
    %{
      "revision_id" => revision.id,
      "title" => revision.title,
      "summary_line" => revision.summary_line,
      "body_markdown" => revision.body_markdown
    }
  end

  defp prompt_turn(turn) do
    %{
      "turn_id" => turn.id,
      "role" => turn.role,
      "tool_name" => turn.tool_name,
      "content_text" => turn.content_text
    }
  end

  defp orient_revisions(project_id) do
    Repo.all(
      from n in MemoryNote,
        join: r in MemoryRevision,
        on: r.id == n.current_revision_id,
        where:
          n.project_id == ^project_id and n.state == "active" and not r.is_quarantined and
            r.disposition != "rejected",
        select: r,
        order_by: [asc: r.note_id]
    )
  end

  defp transitive_inputs_by_revision(revisions) do
    revision_ids = Enum.map(revisions, & &1.id)

    if revision_ids == [] do
      %{}
    else
      from(i in MemoryRevisionInput,
        where: i.revision_id in ^revision_ids,
        select: {i.revision_id, i.turn_id}
      )
      |> Repo.all()
      |> Enum.group_by(&elem(&1, 0), &elem(&1, 1))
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
  defp max_output_tokens, do: config(:max_output_tokens, @default_max_output_tokens)
  defp adhoc_idle_minutes, do: config(:adhoc_idle_minutes, @default_adhoc_idle_minutes)

  defp maybe_put_model_name(prompt) do
    case config(:model_name, nil) do
      name when is_binary(name) and name != "" -> Map.put(prompt, "model", name)
      _ -> prompt
    end
  end

  defp build_final_request_payload(project_id, orient_payload, prompt_turns, transitive_ids, max_cost) do
    max_out = max_output_tokens()

    maybe_put_model_name(%{
      "project_id" => project_id,
      "max_output_tokens" => max_out,
      "max_tokens" => max_out,
      "max_completion_tokens" => max_out,
      "max_cost_microusd" => max_cost,
      "orient" => orient_payload,
      "turns" => prompt_turns,
      "transitive_turn_ids" => transitive_ids
    })
  end

  defp day_start do
    now = DateTime.utc_now()
    DateTime.truncate(%{now | hour: 0, minute: 0, second: 0, microsecond: {0, 0}}, :microsecond)
  end

  defp unwrap({:ok, result}), do: {:ok, result}
  defp unwrap({:error, reason}) when is_atom(reason), do: {:error, reason}
  defp unwrap({:error, _other}), do: {:error, :claim_failed}
end
