defmodule SymmetryControl.PrReview do
  @moduledoc """
  Mode 3 external PR review automation.

  - Delivery and semantic deduplication run inside one transaction using the
    shared project-locked task number allocator (`Support.next_project_task_number!/1`).
  - Unbound Azure webhook deliveries defer Task/Workroom creation until authenticated
    live ref/iteration resolution deduplicates the resolved `(provider, repo, pr_number,
    base_oid, head_oid)` tuple (P1-11) — zero orphaned duplicate Tasks!
  - Every review worker attempt is fenced by a unique `attempt_nonce` so a stale rescued
    reviewer can NEVER overwrite a replacement attempt (P2-02).
  - Permanently discarded/exhausted Oban review jobs transition cleanly into human-review
    Inbox fallback (`waiting_for_human_runner`) via durable telemetry & exhaustion sweep (P2-02).
  - Poster discovery, admission, receipt settlement, and takeover fencing live in
    `SymmetryControl.PrReview.Discovery`.
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.PrReview.Discovery
  alias SymmetryControl.PrReview.HumanFallback
  alias SymmetryControl.PrReview.Packet
  alias SymmetryControl.PrReview.PosterAuth
  alias SymmetryControl.PrReview.Reviewer
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms.Support

  @runner_profile "tool_free_api_v1"
  @max_review_attempts 3
  @stale_dispatch_seconds 120
  # Reserve bytes for `<!-- symmetry-action-key: <action_key> -->\n\n` (<= 368 bytes)
  # so daemon's 32,768-byte cap never rejects an admitted Control-rendered draft (P2-01).
  @max_draft_body_bytes 32_400

  @request_columns [
    :id,
    :repository_id,
    :trigger_id,
    :task_id,
    :provider,
    :pr_number,
    :base_oid,
    :head_oid,
    :source_ref_name,
    :target_ref_name,
    :is_draft,
    :trigger_policy_rev,
    :semantic_key,
    :action_key,
    :mode_generation,
    :assigned_poster_instance_id,
    :admitted_instance_id,
    :admitted_poster_actor,
    :state,
    :runner_profile,
    :packet,
    :packet_sha256,
    :review_body,
    :reviewed_head_oid,
    :reviewed_iteration_id,
    :review_attempts,
    :attempt_nonce,
    :dispatched_at,
    :defer_until,
    :review_receipt
  ]

  defdelegate list_pending_for_poster(credential, opts \\ []), to: Discovery
  defdelegate admit(request_id, credential_or_instance_id, opts \\ []), to: Discovery
  defdelegate record_receipt(action_key, credential_or_instance_id, body), to: Discovery
  defdelegate fence_for_takeover!(task_id, fenced_generation), to: Discovery

  @doc "Ingests one verified delivery inside the caller's transaction."
  @spec ingest_delivery!(map(), SymmetryControl.Automation.Trigger.t()) :: {:created | :duplicate, map()}
  def ingest_delivery!(attrs, trigger) do
    repository = repository_context!(trigger.repository_id)
    unbound? = Support.attr(attrs, :unbound) == true
    provider = Support.attr(attrs, :provider)
    online_poster = PosterAuth.find_online_poster(repository.team_id, provider)
    assigned_poster_id = online_poster && online_poster.id

    qualified? = qualified_runner?(provider, repository.team_id) and is_binary(assigned_poster_id)
    profile = if qualified?, do: @runner_profile

    state =
      cond do
        unbound? and qualified? -> "unbound"
        qualified? -> "pending"
        true -> "waiting_for_human_runner"
      end

    # P1-11: When an Azure webhook arrives unbound and no qualified reviewer/poster is
    # available (`waiting_for_human_runner`), coalesce by STABLE PR identity
    # `(repository_id, provider, pr_number)` instead of per-`notificationId` delivery!
    # That way repeated Azure webhook deliveries for the same PR produce ONE Inbox Task!
    if unbound? and state == "waiting_for_human_runner" do
      # P1-11: Route immediate webhook fallback through the EXACT SAME unified human-PR
      # reservation helper & canonical lock order (`pg_advisory_xact_lock(human_key)` ->
      # check/insert canonical request -> lock project for task number) as worker/exhaustion
      # fallback so concurrent ingest vs worker fallback can NEVER deadlock!
      {kind, request_id} = reserve_unbound_human_request_tx!(attrs, trigger, repository)
      {kind, get_request(request_id)}
    else
      semantic_key = semantic_key(attrs, trigger, unbound?)
      action_key = "prreview:submit:" <> String.slice(semantic_key, 0, 40)

      {kind, request_id} =
        case insert_request!(attrs, trigger, semantic_key, action_key, profile, state, assigned_poster_id) do
          {:created, id} -> {:created, id}
          {:duplicate, id} -> {:duplicate, id}
        end

      # P1-11: For unbound Azure deliveries, defer Task/Workroom creation until live ref/OID
      # binding proves this delivery is a NEW unique `(provider, repo, pr_number, base_oid, head_oid)`
      # tuple! Only create Tasks immediately for already-bound deliveries or bound human fallback.
      if kind == :created and state != "unbound" do
        {task_id, _room_id, _seq} = HumanFallback.create_task!(attrs, repository, request_id, state)

        Repo.update_all(
          from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id)),
          set: [task_id: Ecto.UUID.dump!(task_id), mode_generation: 1, updated_at: Support.now()]
        )
      end

      {kind, get_request(request_id)}
    end
  end

  @doc """
  True when `provider` has a complete, validated isolated review profile:
  enabled reviewer with valid endpoint + API key AND configured provider
  evidence credentials (and, when `team_id` is supplied, an eligible online
  operator-authorized dedicated poster instance for `provider`).
  """
  @spec qualified_runner?(String.t(), String.t() | nil) :: boolean()
  def qualified_runner?(provider, team_id \\ nil)

  def qualified_runner?(provider, team_id) when provider in ["github", "azure_devops"] do
    base_ok? = Reviewer.configured?() and Packet.provider_configured?(provider)

    if is_binary(team_id) do
      base_ok? and not is_nil(PosterAuth.find_online_poster(team_id, provider))
    else
      base_ok?
    end
  end

  def qualified_runner?(_provider, _team_id), do: false

  @doc """
  Runs the tool-free reviewer over a pending or stale-dispatched request and
  persists the draft.

  - If configuration was removed after enqueue, durably routes to `waiting_for_human_runner`
    + team Inbox notification instead of silently failing.
  - Each worker attempt is fenced with a fresh `attempt_nonce` so a slow/rescued attempt
    can NEVER overwrite a replacement attempt (P2-02).
  - If the originally assigned poster went offline, automatically reassigns to another
    online dedicated poster for the team before finishing (P2-02).
  """
  @spec run_review(String.t(), keyword()) :: {:ok, map() | :skipped} | {:error, term()}
  def run_review(request_id, opts \\ []) do
    request = get_request(request_id)

    cond do
      is_nil(request) ->
        {:error, :request_not_found}

      not qualified_runner?(request.provider, request_team_id(request)) ->
        # P2-02: Advance/claim attempt ownership monotonically BEFORE routing to human fallback
        # so a newer retry (e.g. attempt 2 after a 503 left attempt 1's nonce on `pending`)
        # claims ownership and transitions cleanly to `waiting_for_human_runner`, while an
        # older stale attempt (attempt 1 vs attempt 2) is rejected strictly!
        route_unqualified_with_monotonic_claim(request, opts)

      request.state == "unbound" ->
        bind_and_run_review(request, opts)

      claimable_for_review?(request, opts) ->
        claim_and_run_review(request, opts)

      request.state == "review_dispatched" and request.review_attempts >= @max_review_attempts ->
        # P2-02: Exhausted stranded `review_dispatched` row routes durably to human-review Inbox!
        route_exhausted_to_human(request, "review_attempts_exhausted", opts)

      true ->
        {:ok, :skipped}
    end
  end

  defp route_unqualified_with_monotonic_claim(request, opts) do
    case HumanFallback.advance_monotonic_attempt_claim(request.id, opts, &lock_request_only!/1) do
      {:ok, :claimed, claimed_request, claimed_nonce} ->
        route_to_human_runner(claimed_request, Keyword.put(opts, :expected_nonce, claimed_nonce))

      {:ok, :stale} ->
        {:ok, :skipped}

      {:error, reason} ->
        {:error, reason}
    end
  end

  @doc false
  def bind_originating_job!(request_id, job_id, job_nonce)
      when is_binary(request_id) and is_integer(job_id) and is_binary(job_nonce) do
    update_request(request_id, ["unbound", "pending"], %{
      attempt_nonce: "#{job_nonce}:attempt:1",
      review_receipt: %{"oban_job_id" => job_id, "attempt_reserved" => true}
    })
  end

  @doc """
  Transitions a permanently discarded/exhausted review request (`pending` / `unbound` /
  `review_dispatched`) cleanly into human-review Inbox fallback (`waiting_for_human_runner`)
  so a final-attempt crash discarded by Oban Lifeline NEVER strands work (P2-02).
  """
  @spec handle_exhausted_job(String.t(), String.t(), keyword()) :: {:ok, map() | :skipped} | {:error, term()}
  def handle_exhausted_job(request_id, reason \\ "oban_job_discarded", opts \\ []) do
    case get_request(request_id) do
      nil ->
        {:ok, :skipped}

      %{state: state} = request when state in ["unbound", "pending", "review_dispatched"] ->
        route_exhausted_to_human(request, reason, opts)

      _other ->
        {:ok, :skipped}
    end
  end

  @doc """
  Periodic sweep for any permanently exhausted `review_dispatched`, `pending`, or
  `unbound` rows whose attempt budget is exhausted (stale) OR whose originating
  `Oban.Job` is already `discarded`/`cancelled` in `oban_jobs` (P2-02).
  """
  @spec sweep_exhausted_dispatches() :: non_neg_integer()
  def sweep_exhausted_dispatches do
    stale_cutoff = DateTime.shift(Support.now(), second: -@stale_dispatch_seconds)

    ids =
      Repo.all(
        from(r in "pr_review_requests",
          where:
            r.state in ["unbound", "pending", "review_dispatched"] and
              ((r.review_attempts >= @max_review_attempts and
                  (is_nil(r.dispatched_at) or r.dispatched_at <= ^stale_cutoff)) or
                 fragment(
                   "EXISTS (SELECT 1 FROM oban_jobs j WHERE j.id = (? ->> 'oban_job_id')::bigint AND j.state IN ('discarded', 'cancelled'))",
                   r.review_receipt
                 )),
          select: r.id
        )
      )

    Enum.count(ids, fn id ->
      match?(
        {:ok, %{state: "waiting_for_human_runner"}},
        handle_exhausted_job(Support.uuid_string(id), "review_attempts_exhausted", verified_stale_sweep: true)
      )
    end)
  end

  defp bind_and_run_review(request, opts) do
    # P2-02: Claim monotonic attempt ownership under row lock BEFORE calling fallible live
    # Azure binding so retryable upstream 503s advance `attempt_nonce` and `review_attempts`
    # monotonically, matching final-attempt exception / Lifeline exhaustion witnesses!
    claim_opts =
      opts
      |> Keyword.put(:allowed_states, ["unbound"])
      |> Keyword.put(:increment_attempt, true)

    case HumanFallback.advance_monotonic_attempt_claim(request.id, claim_opts, &lock_request_only!/1) do
      {:ok, :stale} ->
        {:ok, :skipped}

      {:error, reason} ->
        {:error, reason}

      {:ok, :claimed, claimed_request, claimed_nonce} ->
        full_request = get_request(claimed_request.id)

        case Packet.resolve_azure_live_binding(full_request) do
          {:ok, live} ->
            new_semantic_key =
              semantic_key(
                %{
                  provider: full_request.provider,
                  pr_number: full_request.pr_number,
                  base_oid: live.base_oid,
                  head_oid: live.head_oid,
                  is_draft: live.is_draft,
                  trigger_policy_rev: full_request.trigger_policy_rev
                },
                %{repository_id: full_request.repository_id},
                false
              )

            new_action_key = "prreview:submit:" <> String.slice(new_semantic_key, 0, 40)
            assigned_poster_id = refresh_assigned_poster_id(full_request)

            case bind_unbound_request_tx(
                   full_request,
                   claimed_nonce,
                   live,
                   new_semantic_key,
                   new_action_key,
                   assigned_poster_id
                 ) do
              {:ok, :dispatched} ->
                full_request.id |> get_request() |> continue_review(claimed_nonce)

              {:ok, :duplicate} ->
                {:ok, :skipped}

              {:error, reason} ->
                {:error, reason}
            end

          {:error, reason} ->
            if retryable_error?(reason) do
              {:error, reason}
            else
              Repo.update_all(
                from(r in "pr_review_requests",
                  where:
                    r.id == type(^full_request.id, :binary_id) and r.state == "unbound" and
                      r.attempt_nonce == ^claimed_nonce
                ),
                set: [state: "failed", review_receipt: %{"error" => inspect(reason)}, updated_at: Support.now()]
              )

              {:error, reason}
            end
        end
    end
  end

  # P1-11: Deduplicate resolved `(provider, repo, pr_number, base_oid, head_oid)` BEFORE
  # creating a Task/Workroom! Advisory-lock on the resolved semantic key hash so two
  # concurrent unbound deliveries resolving to the same tuple serialize cleanly, and ONLY
  # the single unique winner creates a Task/Workroom.
  # P2-02: Atomically bind the resolved refs/Task AND transition directly from `unbound`
  # to `review_dispatched` inside ONE transaction (eliminating any intermediate committed
  # `pending` crash window after final attempt 3!).
  defp bind_unbound_request_tx(request, claimed_nonce, live, new_semantic_key, new_action_key, assigned_poster_id) do
    Repo.transaction(fn ->
      <<lock_key::signed-64, _rest::binary>> = :crypto.hash(:sha256, new_semantic_key)
      Repo.query!("SELECT pg_advisory_xact_lock($1)", [lock_key])

      locked = lock_request_only!(request.id)
      now = Support.now()

      cond do
        locked.state != "unbound" or locked.attempt_nonce != claimed_nonce ->
          :duplicate

        Repo.exists?(
          from(r in "pr_review_requests",
            where: r.semantic_key == ^new_semantic_key and r.id != type(^request.id, :binary_id)
          )
        ) ->
          update_request(request.id, ["unbound"], %{
            state: "superseded",
            review_receipt: %{"superseded_by_semantic_key" => new_semantic_key}
          })

          :duplicate

        true ->
          repository = repository_context!(locked.repository_id)

          task_id =
            if is_binary(locked.task_id) do
              locked.task_id
            else
              {tid, _room_id, _seq} =
                HumanFallback.create_task!(%{pr_number: locked.pr_number}, repository, locked.id, "pending")

              tid
            end

          Repo.update_all(
            from(r in "pr_review_requests", where: r.id == type(^request.id, :binary_id) and r.state == "unbound"),
            set: [
              task_id: Ecto.UUID.dump!(task_id),
              mode_generation: 1,
              base_oid: live.base_oid,
              head_oid: live.head_oid,
              is_draft: live.is_draft,
              source_ref_name: live.source_ref_name,
              target_ref_name: live.target_ref_name,
              reviewed_iteration_id: live.iteration_id,
              semantic_key: new_semantic_key,
              action_key: new_action_key,
              assigned_poster_instance_id: Support.dump_uuid(assigned_poster_id),
              state: "review_dispatched",
              dispatched_at: now,
              updated_at: now
            ]
          )

          :dispatched
      end
    end)
  end

  # P1-11 & P2-02: Consolidate ALL human-runner routing (exhausted jobs, stale sweep,
  # early loss of qualification, mid-review loss of poster) around ONE locked attempt-fenced
  # transition AND ONE stable unbound-PR Inbox coalescing boundary!
  defp route_exhausted_to_human(request, reason, opts) do
    route_to_human_runner(request, Keyword.put(opts, :failure_reason, reason))
  end

  defp claimable_for_review?(request, opts) do
    cond do
      request.review_attempts >= @max_review_attempts ->
        false

      request.state == "pending" ->
        true

      request.state == "review_dispatched" ->
        Keyword.get(opts, :recover_stale, false) or stale_dispatch?(request.dispatched_at)

      true ->
        false
    end
  end

  defp stale_dispatch?(nil), do: true

  defp stale_dispatch?(%DateTime{} = dispatched_at) do
    DateTime.diff(Support.now(), dispatched_at, :second) >= @stale_dispatch_seconds
  end

  defp claim_and_run_review(request, opts) do
    now = Support.now()
    stale_cutoff = DateTime.shift(now, second: -@stale_dispatch_seconds)
    recover_stale? = Keyword.get(opts, :recover_stale, false)
    # P2-02: Bind every claimed attempt to the caller's unique per-attempt nonce (when
    # driven by an Oban worker retry) or a fresh UUID so exhaustion & unqualified fallback
    # fence strictly on exact `attempt_nonce` even across retries of the SAME Oban job ID!
    attempt_nonce = Keyword.get(opts, :expected_nonce) || Ecto.UUID.generate()
    oban_job_id = Keyword.get(opts, :oban_job_id)

    # P2-02: Refresh assigned poster if the originally assigned poster went offline!
    assigned_poster_id = refresh_assigned_poster_id(request)

    # P2-02: Enforce STRICT monotonic attempt ownership under row lock (`FOR UPDATE`) so
    # an older paused retry (attempt N < current M) can NEVER reclaim a newer active row!
    claim_result =
      Repo.transaction(fn ->
        locked = lock_request_only!(request.id)
        stored_job_id = get_in(locked.review_receipt || %{}, ["oban_job_id"])

        state_eligible? =
          locked.state == "pending" or
            (locked.state == "review_dispatched" and
               (recover_stale? or is_nil(locked.dispatched_at) or
                  DateTime.compare(locked.dispatched_at, stale_cutoff) != :gt))

        monotonic_ok? =
          HumanFallback.monotonic_claim_allowed?(locked, Keyword.get(opts, :expected_nonce), oban_job_id, stored_job_id)

        attempt_budget_ok? = locked.review_attempts < @max_review_attempts

        if attempt_budget_ok? and state_eligible? and monotonic_ok? do
          claimed_receipt = if is_integer(oban_job_id), do: %{"oban_job_id" => oban_job_id}, else: locked.review_receipt

          Repo.update_all(
            from(r in "pr_review_requests", where: r.id == type(^locked.id, :binary_id)),
            inc: [review_attempts: 1],
            set: [
              state: "review_dispatched",
              attempt_nonce: attempt_nonce,
              assigned_poster_instance_id: Support.dump_uuid(assigned_poster_id),
              dispatched_at: now,
              review_receipt: claimed_receipt,
              updated_at: now
            ]
          )

          :claimed
        else
          :skipped
        end
      end)

    case claim_result do
      {:ok, :claimed} -> continue_review(get_request(request.id), attempt_nonce)
      {:ok, :skipped} -> {:ok, :skipped}
      {:error, reason} -> {:error, reason}
    end
  end

  defp refresh_assigned_poster_id(request) do
    if PosterAuth.poster_online?(request.assigned_poster_instance_id, request.provider) do
      request.assigned_poster_instance_id
    else
      case PosterAuth.find_online_poster(request_team_id(request), request.provider) do
        %{id: id} -> id
        nil -> request.assigned_poster_instance_id
      end
    end
  end

  defp continue_review(request, attempt_nonce) do
    with {:ok, raw_packet} <- Packet.build(request),
         {iteration_id, packet} <- Map.pop(raw_packet, :__iteration_id__),
         {:ok, result} <- Reviewer.run(packet) do
      body = render_body(result)

      # P2-02: Re-check online poster right before entering awaiting_poster; if none online,
      # route to human Inbox instead of stranding a draft on a dead poster!
      team_id = request_team_id(request)

      effective_poster_id =
        if PosterAuth.poster_online?(request.assigned_poster_instance_id, request.provider) do
          request.assigned_poster_instance_id
        else
          case PosterAuth.find_online_poster(team_id, request.provider) do
            %{id: id} -> id
            nil -> nil
          end
        end

      if is_nil(effective_poster_id) do
        # P2-02: Fence human-runner fallback by `attempt_nonce` so an older rescued
        # attempt can NEVER route a replacement attempt into the Inbox!
        route_to_human_runner(request, expected_nonce: attempt_nonce)
      else
        case update_fenced_attempt(request.id, attempt_nonce, %{
               state: "awaiting_poster",
               assigned_poster_instance_id: Ecto.UUID.dump!(effective_poster_id),
               packet: packet,
               packet_sha256: CanonicalJson.sha256(packet),
               review_body: body,
               reviewed_head_oid: request.head_oid,
               reviewed_iteration_id: iteration_id,
               review_receipt: %{"findings" => length(result["findings"]), "packet_id" => packet["packet_id"]}
             }) do
          1 -> {:ok, get_request(request.id)}
          0 -> {:ok, :skipped}
        end
      end
    else
      {:error, reason} when reason in [:reviewer_not_configured, :provider_not_configured] ->
        route_to_human_runner(request, expected_nonce: attempt_nonce)

      {:error, reason} ->
        if retryable_error?(reason) and request.review_attempts < @max_review_attempts do
          preserved_job_id = get_in(request.review_receipt || %{}, ["oban_job_id"])
          transient_receipt = %{"transient_error" => inspect(reason), "attempt" => request.review_attempts}

          transient_receipt =
            if is_integer(preserved_job_id),
              do: Map.put(transient_receipt, "oban_job_id", preserved_job_id),
              else: transient_receipt

          update_fenced_attempt(request.id, attempt_nonce, %{
            state: "pending",
            dispatched_at: nil,
            review_receipt: transient_receipt
          })
        else
          update_fenced_attempt(request.id, attempt_nonce, %{
            state: "failed",
            review_receipt: %{"error" => inspect(reason), "attempt" => request.review_attempts}
          })
        end

        {:error, reason}
    end
  end

  # P2-02: Write review outcome ONLY when BOTH state == "review_dispatched" AND attempt_nonce
  # matches this worker's claimed attempt, preventing a stale rescued attempt from clobbering
  # a replacement attempt!
  defp update_fenced_attempt(request_id, attempt_nonce, changes) do
    {count, _} =
      Repo.update_all(
        from(r in "pr_review_requests",
          where:
            r.id == type(^request_id, :binary_id) and r.state == "review_dispatched" and
              r.attempt_nonce == ^attempt_nonce
        ),
        set: changes |> Map.put(:updated_at, Support.now()) |> Map.to_list()
      )

    count
  end

  defp route_to_human_runner(request, opts) when is_list(opts) do
    expected_nonce = Keyword.get(opts, :expected_nonce)
    expected_job_id = Keyword.get(opts, :oban_job_id)
    verified_stale_sweep? = Keyword.get(opts, :verified_stale_sweep, false)
    failure_reason = Keyword.get(opts, :failure_reason)

    Repo.transaction(fn ->
      # P1-11: Acquire the unified stable-PR advisory lock BEFORE locking rows/projects
      # whenever an unbound request may coalesce into a canonical human-review request,
      # preserving ONE strict canonical lock order across ingest, worker, and exhaustion!
      if is_nil(request.task_id) do
        human_key =
          HumanFallback.human_semantic_key(request.repository_id, request.provider, request.pr_number)

        HumanFallback.lock_human_pr_key!(human_key)
      end

      locked = lock_request_with_optional_task!(request.id)

      if locked.state in ["unbound", "pending", "review_dispatched"] and
           HumanFallback.attempt_witness_matches?(locked, expected_nonce, expected_job_id, verified_stale_sweep?) do
        repository = repository_context!(locked.repository_id)

        receipt =
          if is_binary(failure_reason),
            do: %{"error" => failure_reason, "attempts" => locked.review_attempts},
            else: locked.review_receipt

        if is_nil(locked.task_id) do
          # P1-11: Unbound PR delivery (queued while qualified, then lost qualification or
          # exhausted before semantic binding) MUST coalesce onto ONE stable human-review
          # Inbox Task keyed by `(repository_id, provider, pr_number)` — NEVER allocating
          # duplicate Inbox Tasks per Azure notificationId!
          coalesce_unbound_human_runner_tx!(locked, repository, receipt)
        else
          Repo.update_all(
            from(t in "tasks", where: t.id == type(^locked.task_id, :binary_id)),
            set: [state: "waiting_for_human_runner", updated_at: Support.now()]
          )

          Repo.update_all(
            from(r in "pr_review_requests",
              where:
                r.id == type(^locked.id, :binary_id) and
                  r.state in ["unbound", "pending", "review_dispatched"]
            ),
            set: [
              state: "waiting_for_human_runner",
              runner_profile: nil,
              attempt_nonce: nil,
              review_receipt: receipt,
              updated_at: Support.now()
            ]
          )

          HumanFallback.notify_room_inbox_if_present!(repository.team_id, locked.task_id)
        end
      end

      get_request(request.id)
    end)
  end

  # P2-02: Verify the originating attempt witness under the request lock so an older job's
  defp reserve_unbound_human_request_tx!(attrs, trigger, repository) do
    provider = Support.attr(attrs, :provider)
    pr_number = Support.attr(attrs, :pr_number)
    human_key = HumanFallback.human_semantic_key(trigger.repository_id, provider, pr_number)
    action_key = "prreview:submit:" <> String.slice(human_key, 0, 40)
    HumanFallback.lock_human_pr_key!(human_key)

    case HumanFallback.find_canonical(trigger.repository_id, provider, pr_number, human_key) do
      %{id: existing_id} ->
        {:duplicate, Support.uuid_string(existing_id)}

      nil ->
        case insert_request!(attrs, trigger, human_key, action_key, nil, "waiting_for_human_runner", nil) do
          {:created, request_id} ->
            {task_id, _room_id, _seq} =
              HumanFallback.create_task!(attrs, repository, request_id, "waiting_for_human_runner")

            Repo.update_all(
              from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id)),
              set: [task_id: Ecto.UUID.dump!(task_id), mode_generation: 1, updated_at: Support.now()]
            )

            {:created, request_id}

          {:duplicate, existing_id} ->
            {:duplicate, existing_id}
        end
    end
  end

  defp coalesce_unbound_human_runner_tx!(locked, repository, receipt) do
    human_key = HumanFallback.human_semantic_key(locked.repository_id, locked.provider, locked.pr_number)

    case HumanFallback.find_canonical(locked.repository_id, locked.provider, locked.pr_number, human_key, locked.id) do
      %{id: existing_id, task_id: existing_task_bin} when not is_nil(existing_task_bin) ->
        Repo.update_all(
          from(r in "pr_review_requests",
            where:
              r.id == type(^locked.id, :binary_id) and
                r.state in ["unbound", "pending", "review_dispatched"]
          ),
          set: [
            task_id: existing_task_bin,
            state: "superseded",
            runner_profile: nil,
            attempt_nonce: nil,
            review_receipt: Map.put(receipt || %{}, "coalesced_into_request_id", Support.uuid_string(existing_id)),
            updated_at: Support.now()
          ]
        )

      _none ->
        {task_id, _room_id, _seq} =
          HumanFallback.create_task!(%{pr_number: locked.pr_number}, repository, locked.id, "waiting_for_human_runner")

        Repo.update_all(
          from(r in "pr_review_requests",
            where:
              r.id == type(^locked.id, :binary_id) and
                r.state in ["unbound", "pending", "review_dispatched"]
          ),
          set: [
            task_id: Ecto.UUID.dump!(task_id),
            semantic_key: human_key,
            state: "waiting_for_human_runner",
            runner_profile: nil,
            attempt_nonce: nil,
            review_receipt: receipt,
            updated_at: Support.now()
          ]
        )
    end
  end

  @doc "True when a review failure is transient and eligible for Oban retry."
  @spec retryable_error?(term()) :: boolean()
  def retryable_error?({:upstream_status, status}) when status >= 500 or status == 429, do: true
  def retryable_error?({:reviewer_status, status}) when status >= 500 or status == 429, do: true
  def retryable_error?({:upstream_transport, _reason}), do: true
  def retryable_error?({:reviewer_transport, _reason}), do: true
  def retryable_error?(_reason), do: false

  @doc "Returns one review request with repository and trigger coordinates."
  @spec get_request(String.t()) :: map() | nil
  def get_request(request_id) do
    case Ecto.UUID.cast(request_id) do
      {:ok, uuid} ->
        from(r in "pr_review_requests",
          join: repo in "repositories",
          on: repo.id == r.repository_id,
          left_join: p in "projects",
          on: p.id == repo.project_id,
          left_join: tr in "automation_triggers",
          on: tr.id == r.trigger_id,
          where: r.id == type(^uuid, :binary_id),
          select: map(r, ^@request_columns),
          select_merge: %{
            repository: repo.full_name,
            repository_external_id: repo.external_id,
            project: p.slug,
            organization: tr.organization,
            project_name: tr.project_name
          }
        )
        |> Repo.one()
        |> normalize_request()

      :error ->
        nil
    end
  end

  @doc false
  def update_request(request_id, from_states, changes) when is_list(from_states) do
    {count, _} =
      Repo.update_all(
        from(r in "pr_review_requests",
          where: r.id == type(^request_id, :binary_id) and r.state in ^from_states
        ),
        set: changes |> Map.put(:updated_at, Support.now()) |> Map.to_list()
      )

    count
  end

  @doc false
  def lock_task_and_request!(request_id) do
    peek =
      Repo.one(
        from(r in "pr_review_requests",
          where: r.id == type(^request_id, :binary_id),
          select: %{task_id: r.task_id}
        )
      )

    if is_nil(peek) or is_nil(peek.task_id), do: Repo.rollback(:request_not_found)

    task = Support.lock_task!(Support.uuid_string(peek.task_id))
    {task, lock_request_only!(request_id)}
  end

  defp lock_request_with_optional_task!(request_id) do
    peek =
      Repo.one(
        from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id), select: %{task_id: r.task_id})
      )

    if is_nil(peek), do: Repo.rollback(:request_not_found)
    if not is_nil(peek.task_id), do: Support.lock_task!(Support.uuid_string(peek.task_id))
    lock_request_only!(request_id)
  end

  defp lock_request_only!(request_id) do
    case Repo.one(
           from(r in "pr_review_requests",
             where: r.id == type(^request_id, :binary_id),
             select: map(r, ^@request_columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:request_not_found)
      request -> normalize_request(request)
    end
  end

  defp normalize_request(nil), do: nil

  defp normalize_request(row) do
    Map.new(row, fn
      {:id, value} -> {:id, Ecto.UUID.load!(value)}
      {:repository_id, value} -> {:repository_id, Ecto.UUID.load!(value)}
      {:trigger_id, value} -> {:trigger_id, Support.uuid_string(value)}
      {:assigned_poster_instance_id, value} -> {:assigned_poster_instance_id, Support.uuid_string(value)}
      {:admitted_instance_id, value} -> {:admitted_instance_id, Support.uuid_string(value)}
      {:task_id, value} -> {:task_id, Support.uuid_string(value)}
      {key, value} -> {key, value}
    end)
  end

  defp request_team_id(%{repository_id: repository_id}) when is_binary(repository_id) do
    case Repo.one(
           from(r in "repositories",
             join: p in "projects",
             on: p.id == r.project_id,
             where: r.id == type(^repository_id, :binary_id),
             select: p.team_id
           )
         ) do
      nil -> nil
      id -> Support.uuid_string(id)
    end
  end

  defp request_team_id(_request), do: nil

  defp insert_request!(attrs, trigger, semantic_key, action_key, profile, state, assigned_poster_id) do
    row = %{
      repository_id: Ecto.UUID.dump!(trigger.repository_id),
      trigger_id: Ecto.UUID.dump!(trigger.id),
      provider: Support.attr(attrs, :provider),
      pr_number: Support.attr(attrs, :pr_number),
      base_oid: Support.attr(attrs, :base_oid),
      head_oid: Support.attr(attrs, :head_oid),
      source_ref_name: Support.attr(attrs, :source_ref_name),
      target_ref_name: Support.attr(attrs, :target_ref_name),
      is_draft: Support.attr(attrs, :is_draft) == true,
      trigger_policy_rev: Support.attr(attrs, :trigger_policy_rev) || 1,
      semantic_key: semantic_key,
      action_key: action_key,
      mode_generation: 1,
      assigned_poster_instance_id: Support.dump_uuid(assigned_poster_id),
      state: state,
      runner_profile: profile,
      reviewed_iteration_id: Support.attr(attrs, :iteration_id),
      review_attempts: 0,
      inserted_at: Support.now(),
      updated_at: Support.now()
    }

    case Repo.insert_all("pr_review_requests", [row], returning: [:id], on_conflict: :nothing) do
      {1, [%{id: id}]} -> {:created, Ecto.UUID.load!(id)}
      {0, _rows} -> {:duplicate, existing_request_id!(semantic_key)}
    end
  end

  defp existing_request_id!(semantic_key) do
    Ecto.UUID.load!(Repo.one(from(r in "pr_review_requests", where: r.semantic_key == ^semantic_key, select: r.id)))
  end

  defp repository_context!(repository_id) do
    case Repo.one(
           from(r in "repositories",
             join: p in "projects",
             on: p.id == r.project_id,
             where: r.id == type(^repository_id, :binary_id),
             select: %{project_id: p.id, team_id: p.team_id, full_name: r.full_name, external_id: r.external_id}
           )
         ) do
      nil ->
        Repo.rollback(:repository_not_found)

      context ->
        %{
          project_id: Support.uuid_string(context.project_id),
          team_id: Support.uuid_string(context.team_id),
          full_name: context.full_name,
          external_id: context.external_id
        }
    end
  end

  defp semantic_key(attrs, trigger, true) do
    key_hash(%{
      "unbound" => true,
      "repository_id" => trigger.repository_id,
      "provider" => Support.attr(attrs, :provider),
      "pr_number" => Support.attr(attrs, :pr_number),
      "delivery_id" => Support.attr(attrs, :delivery_id) || Ecto.UUID.generate()
    })
  end

  defp semantic_key(attrs, trigger, false) do
    key_hash(%{
      "repository_id" => trigger.repository_id,
      "provider" => Support.attr(attrs, :provider),
      "pr_number" => Support.attr(attrs, :pr_number),
      "base_oid" => Support.attr(attrs, :base_oid),
      "head_oid" => Support.attr(attrs, :head_oid),
      "is_draft" => Support.attr(attrs, :is_draft) == true,
      "trigger_policy_rev" => Support.attr(attrs, :trigger_policy_rev) || 1
    })
  end

  defp key_hash(map), do: map |> CanonicalJson.sha256() |> Base.encode16(case: :lower)

  defp render_body(result) do
    findings =
      Enum.map_join(result["findings"], "\n", fn finding ->
        "* [#{finding["severity"]}] `#{finding["path"]}:#{finding["line"]}` — #{finding["body"]}"
      end)

    body = result["summary_markdown"] <> "\n\n" <> findings <> "\n\n_Symmetry automated review._"
    Support.truncate_utf8_bytes(body, @max_draft_body_bytes)
  end
end
