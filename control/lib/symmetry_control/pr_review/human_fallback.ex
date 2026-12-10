defmodule SymmetryControl.PrReview.HumanFallback do
  @moduledoc """
  Unified canonical human-review Inbox fallback reservation and attempt-fenced routing
  shared by immediate webhook fallback (`ingest_delivery!`), queued-then-unqualified
  worker fallback, and exhausted Oban job fallback (P1-11, P2-02).

  Strict canonical lock order:
  `pg_advisory_xact_lock(hash(human_key))` -> check/lock request -> lock `projects`
  for task number allocation (only when inserting a new canonical human-review Task).
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.EventLog
  alias SymmetryControl.Workrooms.Support

  @max_review_attempts 3
  @stale_dispatch_seconds 120

  @doc """
  Strictly monotonic attempt ownership claim under a row lock for unqualified
  human-runner fallback (P2-02). Advances `attempt_nonce` monotonically when a
  newer retry arrives after qualification is lost, while rejecting older stale attempts.
  """
  @spec advance_monotonic_attempt_claim(String.t(), keyword(), (String.t() -> map())) ::
          {:ok, :claimed, map(), String.t()} | {:ok, :stale} | {:error, term()}
  def advance_monotonic_attempt_claim(request_id, opts, lock_request_fn) do
    expected_nonce = Keyword.get(opts, :expected_nonce)
    expected_job_id = Keyword.get(opts, :oban_job_id)
    recover_stale? = Keyword.get(opts, :recover_stale, false)
    increment_attempt? = Keyword.get(opts, :increment_attempt, false)
    allowed_states = Keyword.get(opts, :allowed_states, ["unbound", "pending", "review_dispatched"])
    now = Support.now()
    stale_cutoff = DateTime.shift(now, second: -@stale_dispatch_seconds)

    fn ->
      locked = lock_request_fn.(request_id)
      stored_job_id = get_in(locked.review_receipt || %{}, ["oban_job_id"])

      cond do
        locked.state not in allowed_states ->
          :stale

        increment_attempt? and locked.review_attempts >= @max_review_attempts ->
          :stale

        not monotonic_claim_allowed?(locked, expected_nonce, expected_job_id, stored_job_id) ->
          :stale

        locked.state == "review_dispatched" and not recover_stale? and not is_nil(locked.dispatched_at) and
            DateTime.after?(locked.dispatched_at, stale_cutoff) ->
          if is_binary(expected_nonce) and expected_nonce == locked.attempt_nonce do
            {:claimed, locked, locked.attempt_nonce}
          else
            :stale
          end

        true ->
          new_nonce = expected_nonce || locked.attempt_nonce || Ecto.UUID.generate()

          new_receipt =
            (locked.review_receipt || %{})
            |> Map.delete("attempt_reserved")
            |> then(fn rec ->
              if is_integer(expected_job_id), do: Map.put(rec, "oban_job_id", expected_job_id), else: rec
            end)

          update_opts =
            if increment_attempt? do
              [
                inc: [review_attempts: 1],
                set: [attempt_nonce: new_nonce, dispatched_at: now, review_receipt: new_receipt, updated_at: now]
              ]
            else
              [set: [attempt_nonce: new_nonce, review_receipt: new_receipt, updated_at: now]]
            end

          Repo.update_all(
            from(r in "pr_review_requests", where: r.id == type(^locked.id, :binary_id)),
            update_opts
          )

          updated = %{
            locked
            | attempt_nonce: new_nonce,
              review_receipt: new_receipt,
              review_attempts: if(increment_attempt?, do: locked.review_attempts + 1, else: locked.review_attempts),
              dispatched_at: if(increment_attempt?, do: now, else: locked.dispatched_at)
          }

          {:claimed, updated, new_nonce}
      end
    end
    |> Repo.transaction()
    |> case do
      {:ok, :stale} -> {:ok, :stale}
      {:ok, {:claimed, updated, nonce}} -> {:ok, :claimed, updated, nonce}
      {:error, reason} -> {:error, reason}
    end
  end

  @doc "Stable semantic key for unbound human-review Inbox coalescing."
  @spec human_semantic_key(String.t(), String.t(), pos_integer()) :: String.t()
  def human_semantic_key(repository_id, provider, pr_number) do
    %{
      "unbound_human" => true,
      "repository_id" => repository_id,
      "provider" => provider,
      "pr_number" => pr_number
    }
    |> CanonicalJson.sha256()
    |> Base.encode16(case: :lower)
  end

  @doc "Acquires the transactional advisory lock for one stable human-review PR key."
  @spec lock_human_pr_key!(String.t()) :: :ok
  def lock_human_pr_key!(human_key) do
    <<lock_key::signed-64, _rest::binary>> = :crypto.hash(:sha256, human_key)
    Repo.query!("SELECT pg_advisory_xact_lock($1)", [lock_key])
    :ok
  end

  @doc "Finds an existing canonical unbound human-review request for this PR."
  @spec find_canonical(String.t(), String.t(), pos_integer(), String.t(), String.t() | nil) :: map() | nil
  def find_canonical(repository_id, provider, pr_number, human_key, exclude_id \\ nil) do
    base =
      from(r in "pr_review_requests",
        where:
          r.semantic_key == ^human_key or
            (r.repository_id == type(^repository_id, :binary_id) and
               r.provider == ^provider and r.pr_number == ^pr_number and
               r.state == "waiting_for_human_runner" and is_nil(r.head_oid) and not is_nil(r.task_id)),
        order_by: [asc: r.inserted_at, asc: r.id],
        limit: 1,
        select: %{id: r.id, task_id: r.task_id}
      )

    query = if is_binary(exclude_id), do: where(base, [r], r.id != type(^exclude_id, :binary_id)), else: base
    Repo.one(query)
  end

  @doc """
  Strict attempt-fenced witness check (P2-02): NEVER accepts a mismatched `attempt_nonce`
  merely because `oban_job_id` matches on an Oban retry, and NEVER accepts an absent
  witness when the request carries a bound `attempt_nonce`.
  """
  @spec attempt_witness_matches?(map(), String.t() | nil, integer() | nil, boolean()) :: boolean()
  def attempt_witness_matches?(locked, expected_nonce, expected_job_id, verified_stale_sweep?) do
    stored_job_id = get_in(locked.review_receipt || %{}, ["oban_job_id"])

    cond do
      verified_stale_sweep? ->
        stale_cutoff = DateTime.shift(Support.now(), second: -@stale_dispatch_seconds)

        exhausted_stale? =
          locked.state in ["unbound", "pending", "review_dispatched"] and
            locked.review_attempts >= @max_review_attempts and
            (is_nil(locked.dispatched_at) or DateTime.compare(locked.dispatched_at, stale_cutoff) != :gt)

        exhausted_stale? or
          (locked.state in ["unbound", "pending", "review_dispatched"] and originating_job_discarded?(stored_job_id))

      is_binary(locked.attempt_nonce) and locked.attempt_nonce != "" ->
        is_binary(expected_nonce) and expected_nonce == locked.attempt_nonce and
          (is_nil(expected_job_id) or is_nil(stored_job_id) or stored_job_id == expected_job_id)

      is_binary(expected_nonce) ->
        false

      is_integer(expected_job_id) and is_integer(stored_job_id) ->
        stored_job_id == expected_job_id and locked.state in ["unbound", "pending"]

      true ->
        locked.state in ["unbound", "pending"] and is_nil(stored_job_id)
    end
  end

  @doc """
  Enforces strictly monotonic attempt ordering when claiming or advancing ownership
  under a row lock (P2-02):
  - For attempt-numbered nonces (`<prefix>:attempt:<N>`): if the row already has a
    higher attempt number (`current_num > incoming_num`), reject the stale older attempt!
  - Distinguish the initial pre-bound attempt-1 reservation (`review_attempts == 0` or
    `review_receipt["attempt_reserved"] == true`) from an already-spent attempt:
    - ONLY the initial unspent reservation (`attempt_reserved: true` or `review_attempts == 0`)
      allows `incoming_num == current_num` so attempt 1 can claim its pre-bound `attempt:1` nonce.
    - Once an attempt has started or yielded back to `pending`/`unbound`, EVERY retry MUST
      carry STRICTLY `incoming_num > current_num`!
  """
  @spec monotonic_claim_allowed?(map(), String.t() | nil, integer() | nil, integer() | nil) :: boolean()
  def monotonic_claim_allowed?(locked, incoming_nonce, incoming_job_id, stored_job_id) do
    job_ok? = is_nil(incoming_job_id) or is_nil(stored_job_id) or incoming_job_id == stored_job_id

    unspent_reservation? =
      locked.state in ["unbound", "pending"] and
        (locked.review_attempts == 0 or get_in(locked.review_receipt || %{}, ["attempt_reserved"]) == true)

    if job_ok? do
      case {parse_attempt_nonce(locked.attempt_nonce), parse_attempt_nonce(incoming_nonce)} do
        {{:ok, cur_prefix, cur_n}, {:ok, inc_prefix, inc_n}} when cur_prefix == inc_prefix ->
          if unspent_reservation? do
            inc_n >= cur_n
          else
            inc_n > cur_n
          end

        {{:ok, _cur_prefix, cur_n}, {:ok, _inc_prefix, inc_n}} ->
          inc_n > cur_n

        {{:ok, _cur_prefix, _cur_n}, :none} ->
          # Unnumbered caller (e.g. direct `PrReview.run_review/1` call): allowed only on
          # unbound/pending or when not racing an active attempt nonce.
          locked.state in ["unbound", "pending"]

        {:none, _incoming} ->
          true
      end
    else
      false
    end
  end

  defp parse_attempt_nonce(nonce) when is_binary(nonce) do
    case Regex.run(~r/^(.+):attempt:([1-9][0-9]*)$/, nonce) do
      [_full, prefix, num_str] -> {:ok, prefix, String.to_integer(num_str)}
      _other -> :none
    end
  end

  defp parse_attempt_nonce(_nonce), do: :none

  defp originating_job_discarded?(job_id) when is_integer(job_id) do
    Repo.exists?(
      from(j in Oban.Job,
        where: j.id == ^job_id and j.state in ["discarded", "cancelled"]
      )
    )
  end

  defp originating_job_discarded?(_job_id), do: false

  @doc "Creates a trigger Task + Workroom + initial system event (and Inbox notification when human fallback)."
  @spec create_task!(map(), map(), String.t(), String.t()) :: {String.t(), String.t(), pos_integer()}
  def create_task!(attrs, repository, request_id, state) do
    task_id = Ecto.UUID.generate()
    room_id = Ecto.UUID.generate()
    number = Support.next_project_task_number!(repository.project_id)
    title = "External PR review: #{repository.full_name}##{Support.attr(attrs, :pr_number)}"

    Repo.insert_all("tasks", [
      %{
        id: Ecto.UUID.dump!(task_id),
        project_id: Ecto.UUID.dump!(repository.project_id),
        number: number,
        title: title,
        state: state,
        execution_mode: "trigger",
        mode_generation: 1,
        current_contract_rev: 1,
        inserted_at: Support.now(),
        updated_at: Support.now()
      }
    ])

    Repo.insert_all("workrooms", [
      %{
        id: Ecto.UUID.dump!(room_id),
        project_id: Ecto.UUID.dump!(repository.project_id),
        task_id: Ecto.UUID.dump!(task_id),
        inserted_at: Support.now(),
        updated_at: Support.now()
      }
    ])

    event =
      EventLog.append!(%{id: room_id, room_seq: 0}, %{
        kind: "system_notice",
        author_kind: "system",
        payload: %{
          "body" => "External PR review request #{request_id}",
          "request_id" => request_id,
          "untrusted" => true,
          "state" => state
        }
      })

    if state == "waiting_for_human_runner" do
      notify_team_inbox!(repository.team_id, room_id, event["seq"])
    end

    {task_id, room_id, event["seq"]}
  end

  @doc "Notifies every active team member's Inbox about a human-runner review fallback."
  @spec notify_team_inbox!(String.t(), String.t(), pos_integer()) :: [map()]
  def notify_team_inbox!(team_id, room_id, seq) do
    users =
      Repo.all(
        from(u in "users",
          where: u.team_id == type(^team_id, :binary_id) and is_nil(u.disabled_at),
          select: u.id
        )
      )

    rows =
      Enum.map(users, fn user_id ->
        %{
          user_id: user_id,
          workroom_id: Ecto.UUID.dump!(room_id),
          event_seq: seq,
          kind: "waiting_for_human_runner"
        }
      end)

    if rows != [], do: Repo.insert_all("user_inbox_items", rows, on_conflict: :nothing)
    rows
  end

  @doc "Notifies team Inbox for an existing task's workroom if present."
  @spec notify_room_inbox_if_present!(String.t(), String.t()) :: any()
  def notify_room_inbox_if_present!(team_id, task_id) when is_binary(task_id) do
    case Repo.one(
           from(w in "workrooms",
             where: w.task_id == type(^task_id, :binary_id),
             select: %{id: w.id, room_seq: w.room_seq}
           )
         ) do
      %{id: room_bin, room_seq: seq} -> notify_team_inbox!(team_id, Support.uuid_string(room_bin), max(seq, 1))
      nil -> :ok
    end
  end
end
