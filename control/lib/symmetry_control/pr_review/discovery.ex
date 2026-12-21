defmodule SymmetryControl.PrReview.Discovery do
  @moduledoc """
  Mode 3 PR review poster discovery, admission, receipt settlement, and takeover fencing.

  - `list_pending_for_poster/2` fetches fresh `awaiting_poster` drafts and unresolved
    readbacks (`dispatch_admitted`, `potentially_issued`, `unknown_needs_readback`) in
    separate bounded quotas so stuck readbacks can NEVER starve fresh drafts (R3-P1-01).
  - `admit/3` locks and revalidates the dedicated poster `instances` row `FOR UPDATE`
    inside the atomic admission transaction AFTER network preflight (P1-07), freezes
    `admitted_poster_actor` on the request, and allows reassigning `awaiting_poster`
    drafts whose originally assigned poster went offline (P2-02).
  - `record_receipt/3` verifies positive actor evidence against the frozen
    `admitted_poster_actor` rather than mutable instance metadata (P1-07).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover
  alias SymmetryControl.Params
  alias SymmetryControl.PrReview.Packet
  alias SymmetryControl.PrReview.PosterAuth
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @final_states ~w(succeeded already_issued aborted_before_send failed superseded)
  @poster_states ~w(succeeded already_issued potentially_issued aborted_before_send failed unknown_needs_readback)
  @success_states ~w(succeeded already_issued)
  @fence_states ~w(unbound pending review_dispatched awaiting_poster dispatch_admitted)
  @readback_states ~w(dispatch_admitted potentially_issued unknown_needs_readback)

  @doc """
  Lists review requests for this dedicated `automation` poster instance using
  SEPARATE bounded quotas for fresh `awaiting_poster` drafts and unresolved
  readbacks so stuck readbacks can NEVER starve fresh work (R3-P1-01).
  Also surfaces `awaiting_poster` drafts for the same team whose originally assigned
  poster went offline so another online dedicated poster can pick them up (P2-02).
  """
  @spec list_pending_for_poster(Credential.t(), keyword()) :: {:ok, [map()]} | {:error, term()}
  def list_pending_for_poster(credential, opts \\ [])

  def list_pending_for_poster(%Credential{kind: :instance_token} = credential, opts) do
    with {:ok, poster} <- PosterAuth.verify_poster(credential) do
      limit = max(Keyword.get(opts, :limit, 20), 1)
      team_id = instance_team_id(poster.id)
      online_cutoff = DateTime.shift(Clock.now(), minute: -5)

      # R3-P1-01: Guarantee fair progress for BOTH fresh drafts and unresolved readbacks
      # even at `limit == 1`! For `limit == 1`, honor explicit `prefer: "readback" | "fresh"`
      # OR pick the oldest timestamp across the head of both queues (tie-breaking toward
      # readback) so continuous fresh drafts NEVER starve unresolved readbacks.
      ordered_rows =
        if limit == 1 do
          select_single_fair(poster, team_id, online_cutoff, Keyword.get(opts, :prefer))
        else
          readback_quota = max(div(limit, 2), 1)
          fresh_quota = limit - readback_quota

          fresh_rows = query_fresh_rows(poster, team_id, online_cutoff, fresh_quota, [])
          remaining_for_readback = max(limit - length(fresh_rows), readback_quota)
          readback_rows = query_readback_rows(poster, remaining_for_readback)

          extra_fresh =
            if length(fresh_rows) == fresh_quota and length(fresh_rows) + length(readback_rows) < limit do
              extra = limit - length(fresh_rows) - length(readback_rows)
              query_fresh_rows(poster, team_id, online_cutoff, extra, Enum.map(fresh_rows, & &1.id))
            else
              []
            end

          Enum.take(fresh_rows ++ extra_fresh ++ readback_rows, limit)
        end

      rows =
        Enum.map(ordered_rows, fn row ->
          %{
            "id" => UUID.string(row.id),
            "task_id" => UUID.string(row.task_id),
            "action_key" => row.action_key,
            "provider" => row.provider,
            "repository" => row.repository,
            "pr_number" => row.pr_number,
            "head_oid" => row.head_oid,
            "state" => row.state
          }
        end)

      {:ok, rows}
    end
  end

  def list_pending_for_poster(_credential, _opts), do: {:error, :poster_principal_required}

  defp select_single_fair(poster, team_id, online_cutoff, prefer) do
    fresh = query_fresh_rows(poster, team_id, online_cutoff, 1, [])
    readback = query_readback_rows(poster, 1)

    case {prefer, fresh, readback} do
      {"readback", _f, [rb]} ->
        [rb]

      {"fresh", [fr], _r} ->
        [fr]

      {_pref, [], [rb]} ->
        [rb]

      {_pref, [fr], []} ->
        [fr]

      {_pref, [fr], [rb]} ->
        # Compare oldest pending wait timestamp across both queues; ties favor readback
        # so an already-admitted effect reconciles cleanly instead of starving.
        if DateTime.after?(rb.sort_at, fr.sort_at), do: [fr], else: [rb]

      _none ->
        []
    end
  end

  # Shared fresh-discovery query helper (avoids duplicating eligibility predicate for top-up).
  defp query_fresh_rows(poster, team_id, online_cutoff, limit, exclude_ids) when limit > 0 do
    now = Clock.now()

    base =
      from(r in "pr_review_requests",
        join: repo in "repositories",
        on: repo.id == r.repository_id,
        join: p in "projects",
        on: p.id == repo.project_id,
        join: t in "tasks",
        on: t.id == r.task_id,
        left_join: assigned in "instances",
        on: assigned.id == r.assigned_poster_instance_id,
        where:
          r.provider == ^poster.provider and p.team_id == type(^team_id, :binary_id) and t.execution_mode == "trigger" and
            t.mode_generation == r.mode_generation and r.state == "awaiting_poster" and
            (is_nil(r.defer_until) or r.defer_until <= ^now) and
            (r.assigned_poster_instance_id == type(^poster.id, :binary_id) or is_nil(r.assigned_poster_instance_id) or
               is_nil(assigned.id) or assigned.status != "active" or not is_nil(assigned.revoked_at) or
               assigned.dedicated_poster != true or assigned.poster_provider != ^poster.provider or
               is_nil(assigned.last_heartbeat_at) or assigned.last_heartbeat_at < ^online_cutoff),
        order_by: [asc: coalesce(r.defer_until, r.inserted_at), asc: r.inserted_at, asc: r.id],
        limit: ^limit,
        select: %{
          id: r.id,
          task_id: r.task_id,
          action_key: r.action_key,
          provider: r.provider,
          repository: repo.full_name,
          pr_number: r.pr_number,
          head_oid: r.head_oid,
          state: r.state,
          sort_at: coalesce(r.defer_until, r.inserted_at)
        }
      )

    query = if exclude_ids == [], do: base, else: where(base, [r], r.id not in ^exclude_ids)
    Repo.all(query)
  end

  defp query_fresh_rows(_poster, _team_id, _online_cutoff, _limit, _exclude_ids), do: []

  defp query_readback_rows(poster, limit) when limit > 0 do
    Repo.all(
      from(r in "pr_review_requests",
        join: repo in "repositories",
        on: repo.id == r.repository_id,
        where:
          r.provider == ^poster.provider and r.admitted_instance_id == type(^poster.id, :binary_id) and
            r.state in ^@readback_states,
        order_by: [asc: r.updated_at, asc: r.inserted_at, asc: r.id],
        limit: ^limit,
        select: %{
          id: r.id,
          task_id: r.task_id,
          action_key: r.action_key,
          provider: r.provider,
          repository: repo.full_name,
          pr_number: r.pr_number,
          head_oid: r.head_oid,
          state: r.state,
          sort_at: r.updated_at
        }
      )
    )
  end

  defp query_readback_rows(_poster, _limit), do: []

  @doc """
  Atomically admits the dedicated commit-bound poster for one ready request.
  Locks and revalidates the poster `instances` row inside the admission transaction
  AFTER network preflight and freezes `admitted_poster_actor` on the request (P1-07).
  """
  @spec admit(String.t(), Credential.t() | String.t(), keyword()) ::
          {:ok, map(), :admitted | :replay_readback_only} | {:error, term()}
  def admit(request_id, credential_or_instance_id, opts \\ [])

  def admit(request_id, %Credential{kind: :instance_token} = credential, opts) do
    with {:ok, request_id} <- cast_uuid_string(request_id),
         {:ok, poster} <- PosterAuth.verify_poster(credential),
         :ok <- preflight_live_check(request_id, opts) do
      fn -> admit_tx(request_id, poster.id) end |> Repo.transaction() |> unwrap_transaction()
    else
      :error -> {:error, :request_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def admit(request_id, instance_id, opts) when is_binary(instance_id) do
    with {:ok, request_id} <- cast_uuid_string(request_id),
         {:ok, poster} <- PosterAuth.verify_poster_id(instance_id),
         :ok <- preflight_live_check(request_id, opts) do
      fn -> admit_tx(request_id, poster.id) end |> Repo.transaction() |> unwrap_transaction()
    else
      :error -> {:error, :request_not_found}
      {:error, reason} -> {:error, reason}
    end
  end

  def admit(_request_id, _other, _opts), do: {:error, :poster_principal_required}

  defp preflight_live_check(request_id, opts) do
    case SymmetryControl.PrReview.get_request(request_id) do
      nil ->
        {:error, :request_not_found}

      %{state: state} when state in @readback_states ->
        :ok

      request ->
        cond do
          Keyword.get(opts, :skip_live_check, false) ->
            :ok

          not Packet.provider_configured?(request.provider) ->
            {:error, :provider_not_configured}

          true ->
            case Packet.verify_live_for_admission(request) do
              {:ok, %{iteration_id: iter_id}} ->
                if is_integer(iter_id) and is_nil(request.reviewed_iteration_id) do
                  SymmetryControl.PrReview.update_request(request.id, ["awaiting_poster"], %{
                    reviewed_iteration_id: iter_id
                  })
                end

                :ok

              {:error, reason}
              when reason in [
                     :head_advanced,
                     :base_changed,
                     :pr_not_open,
                     :pr_not_found,
                     :source_ref_missing,
                     :pr_is_draft,
                     :fork_pr_unsupported
                   ] ->
                # R3-P1-01: Permanently unadmittable fresh draft (stale head/base, closed/merged PR,
                # deleted PR/source ref, draft/fork mismatch) MUST retire out of `awaiting_poster`
                # so it can NEVER sit at the front of the poster discovery queue forever!
                retire_unadmittable_draft(request.id, reason)
                {:error, reason}

              {:error, :github_not_found_or_masked} ->
                # R7-P2-01: GitHub 404 may be permission-masked private access rather than
                # verified absence. Defer with bounded backoff (do NOT irreversibly supersede!)
                # so other fresh drafts and readbacks are NEVER starved while access can recover.
                defer_ambiguous_draft(request, :github_not_found_or_masked)
                {:error, :github_not_found_or_masked}

              {:error, reason} ->
                {:error, reason}
            end
        end
    end
  end

  defp retire_unadmittable_draft(request_id, reason) do
    _ =
      SymmetryControl.PrReview.update_request(request_id, ["awaiting_poster"], %{
        state: "superseded",
        review_receipt: %{"retired_before_send" => Atom.to_string(reason)}
      })

    :ok
  end

  defp defer_ambiguous_draft(request, reason) do
    prev_count =
      case get_in(request.review_receipt || %{}, ["defer_count"]) do
        n when is_integer(n) and n >= 0 -> n
        _ -> 0
      end

    next_count = prev_count + 1
    backoff_seconds = min(30 * trunc(:math.pow(2, min(prev_count, 5))), 900)
    defer_until = DateTime.shift(Clock.now(), second: backoff_seconds)

    receipt =
      (request.review_receipt || %{})
      |> Map.put("deferred_reason", Atom.to_string(reason))
      |> Map.put("defer_count", next_count)
      |> Map.put("defer_until", DateTime.to_iso8601(defer_until))

    _ =
      SymmetryControl.PrReview.update_request(request.id, ["awaiting_poster"], %{
        defer_until: defer_until,
        review_receipt: receipt
      })

    :ok
  end

  defp admit_tx(request_id, poster_instance_id) do
    # Canonical lock ordering: task -> pr_review_request -> instance (FOR UPDATE).
    drain_state = Cutover.lock_drain_state!()
    {task, peek} = SymmetryControl.PrReview.lock_task_and_request!(request_id)
    # P1-07: Lock and revalidate dedicated poster capability INSIDE the atomic admission
    # transaction AFTER network preflight so concurrent revocation/rebinding cannot race past!
    poster = PosterAuth.lock_and_verify_poster!(poster_instance_id, peek.provider)
    trigger_ok? = trigger_policy_current?(peek.trigger_id, peek.trigger_policy_rev)

    cond do
      # P1-08 & P1-07: Admitted poster recovers `dispatch_admitted`, `potentially_issued`, and
      # `unknown_needs_readback` via readback-only admission using the FROZEN `admitted_poster_actor`!
      peek.state in @readback_states and peek.admitted_instance_id == poster.id ->
        frozen_actor = peek.admitted_poster_actor || poster.actor
        repository = PosterAuth.repository_coordinates(peek.repository_id, peek.trigger_id, frozen_actor)
        {PosterAuth.submission(peek, repository, "replay_readback_only"), :replay_readback_only}

      peek.state in @readback_states ->
        Repo.rollback(:ownership_lost)

      not poster_authorized_for_request?(peek, poster) ->
        Repo.rollback(:poster_principal_required)

      task.execution_mode != "trigger" ->
        retire_in_tx(peek.id, :superseded)
        {:error_retired, :superseded}

      task.mode_generation != peek.mode_generation ->
        retire_in_tx(peek.id, :superseded)
        {:error_retired, :superseded}

      not trigger_ok? ->
        # R3-P1-01: Permanently rejected by disabled/rotated trigger policy — retire
        # out of `awaiting_poster` so this invalid head never blocks the poster queue!
        retire_in_tx(peek.id, :policy_disabled)
        {:error_retired, :policy_disabled}

      peek.state != "awaiting_poster" ->
        Repo.rollback(:review_not_ready)

      is_nil(peek.reviewed_head_oid) or peek.reviewed_head_oid != peek.head_oid ->
        retire_in_tx(peek.id, :review_stale)
        {:error_retired, :review_stale}

      true ->
        Cutover.ensure_open!(drain_state)

        if SymmetryControl.PrReview.update_request(peek.id, ["awaiting_poster"], %{
             state: "dispatch_admitted",
             assigned_poster_instance_id: Ecto.UUID.dump!(poster.id),
             admitted_instance_id: Ecto.UUID.dump!(poster.id),
             admitted_poster_actor: poster.actor
           }) != 1 do
          Repo.rollback(:superseded)
        end

        repository = PosterAuth.repository_coordinates(peek.repository_id, peek.trigger_id, poster.actor)
        {PosterAuth.submission(peek, repository, "fresh"), :admitted}
    end
  end

  # P2-02: Allow either the assigned poster OR, if the originally assigned poster went
  # offline/revoked before admission, another online dedicated poster in the SAME team!
  defp poster_authorized_for_request?(peek, poster) do
    cond do
      peek.assigned_poster_instance_id == poster.id ->
        true

      not PosterAuth.poster_online?(peek.assigned_poster_instance_id, peek.provider) and
          PosterAuth.poster_online?(poster.id, peek.provider) ->
        same_team?(peek.repository_id, poster.id)

      true ->
        false
    end
  end

  defp same_team?(repository_id, instance_id) do
    Repo.exists?(
      from(r in "repositories",
        join: p in "projects",
        on: p.id == r.project_id,
        join: u in "users",
        on: u.team_id == p.team_id,
        join: i in "instances",
        on: i.owner_user_id == u.id,
        where: r.id == type(^repository_id, :binary_id) and i.id == type(^instance_id, :binary_id)
      )
    )
  end

  @doc "Records a deterministic poster receipt keyed by the request action key."
  @spec record_receipt(String.t(), Credential.t() | String.t(), map()) :: {:ok, map()} | {:error, term()}
  def record_receipt(action_key, %Credential{kind: :instance_token} = credential, body)
      when is_binary(action_key) and is_map(body) do
    with {:ok, poster} <- PosterAuth.verify_poster(credential) do
      do_record_receipt(action_key, poster.id, body)
    end
  end

  def record_receipt(action_key, instance_id, body)
      when is_binary(action_key) and is_binary(instance_id) and is_map(body) do
    with {:ok, poster} <- PosterAuth.verify_poster_id(instance_id) do
      do_record_receipt(action_key, poster.id, body)
    end
  end

  def record_receipt(_action_key, _credential, _body), do: {:error, :poster_principal_required}

  defp do_record_receipt(action_key, instance_id, body) do
    state = Params.get(body, :state)
    receipt = Params.get(body, :remote_receipt) || %{}

    cond do
      state not in @poster_states ->
        {:error, :invalid_state}

      not is_map(receipt) ->
        {:error, :invalid_receipt}

      true ->
        Repo.transaction(fn ->
          case load_receipt_target_id(action_key) do
            nil ->
              Repo.rollback(:request_not_found)

            request_id ->
              {_task, request} = SymmetryControl.PrReview.lock_task_and_request!(request_id)
              apply_receipt!(request, instance_id, state, receipt, body)
          end
        end)
    end
  end

  defp load_receipt_target_id(action_key) do
    case Repo.one(from(r in "pr_review_requests", where: r.action_key == ^action_key, select: r.id)) do
      nil -> nil
      id -> UUID.string(id)
    end
  end

  defp apply_receipt!(request, instance_id, state, receipt, body) do
    body_task = Params.get(body, :task_id)
    body_subject = Params.get(body, :subject_commit_oid)

    cond do
      request.admitted_instance_id != instance_id ->
        Repo.rollback(:unauthorized)

      body_task != request.task_id ->
        Repo.rollback(:idempotency_conflict)

      body_subject not in [request.head_oid, request.reviewed_head_oid] ->
        Repo.rollback(:idempotency_conflict)

      request.state in @final_states and request.state == state and
          CanonicalJson.sha256(request.review_receipt || %{}) == CanonicalJson.sha256(receipt) ->
        %{kind: "pr_review_poster", id: request.action_key, state: state, outcome: :replayed}

      request.state in @final_states ->
        Repo.rollback(:idempotency_conflict)

      state in @success_states and not PosterAuth.valid_positive_receipt?(request, receipt) ->
        Repo.rollback(:unverified_readback)

      request.state in @readback_states ->
        SymmetryControl.PrReview.update_request(request.id, [request.state], %{state: state, review_receipt: receipt})
        %{kind: "pr_review_poster", id: request.action_key, state: state, outcome: :accepted}

      true ->
        Repo.rollback(:not_admitted)
    end
  end

  @doc "Fences requests of a generation superseded by takeover; runs under the task lock."
  @spec fence_for_takeover!(String.t(), integer()) :: [map()]
  def fence_for_takeover!(task_id, fenced_generation) do
    rows =
      Repo.all(
        from(r in "pr_review_requests",
          where:
            r.task_id == type(^task_id, :binary_id) and r.mode_generation < ^fenced_generation and
              r.state in ^@fence_states,
          order_by: [asc: r.id],
          select: %{id: r.id, state: r.state},
          lock: "FOR UPDATE"
        )
      )

    Enum.map(rows, fn %{id: id, state: state} ->
      next = if state == "dispatch_admitted", do: "potentially_issued", else: "superseded"

      Repo.update_all(
        from(r in "pr_review_requests", where: r.id == ^id),
        set: [state: next, updated_at: Clock.now()]
      )

      %{kind: "pr_review", id: Ecto.UUID.load!(id), previous_state: state, state: next}
    end)
  end

  defp trigger_policy_current?(nil, _rev), do: true

  defp trigger_policy_current?(trigger_id, expected_rev) do
    Repo.exists?(
      from(t in "automation_triggers",
        where:
          t.id == type(^trigger_id, :binary_id) and t.enabled == true and
            t.trigger_policy_rev == ^expected_rev
      )
    )
  end

  defp instance_team_id(instance_id) do
    case Repo.one(
           from(i in "instances",
             join: u in "users",
             on: u.id == i.owner_user_id,
             where: i.id == type(^instance_id, :binary_id),
             select: u.team_id
           )
         ) do
      nil -> nil
      id -> UUID.string(id)
    end
  end

  defp retire_in_tx(request_id, reason) do
    SymmetryControl.PrReview.update_request(request_id, ["awaiting_poster"], %{
      state: "superseded",
      review_receipt: %{"retired_before_send" => Atom.to_string(reason)}
    })
  end

  defp unwrap_transaction({:ok, {:error_retired, reason}}), do: {:error, reason}
  defp unwrap_transaction({:ok, {value, tag}}), do: {:ok, value, tag}
  defp unwrap_transaction({:error, reason}), do: {:error, reason}

  defp cast_uuid_string(<<_::128>> = value), do: {:ok, Ecto.UUID.load!(value)}

  defp cast_uuid_string(value) when is_binary(value) do
    case Ecto.UUID.cast(value) do
      {:ok, <<_::128>> = raw} -> {:ok, Ecto.UUID.load!(raw)}
      {:ok, uuid} -> {:ok, uuid}
      :error -> :error
    end
  end

  defp cast_uuid_string(_value), do: :error
end
