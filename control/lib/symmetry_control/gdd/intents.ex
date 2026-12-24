defmodule SymmetryControl.Gdd.Intents do
  @moduledoc """
  Durable GDD stage intents and their external-effect state machine.

  Every intent binds `(task_id, mode_generation, contract_rev, check_policy_sha256,
  bundle_revision_id, subject_commit_oid, stage)` through one server-derived
  canonical `action_key`. All mutations lock rows in canonical domain order
  `task -> intent` (and `run -> request -> lease` on admission/settlement).
  """

  import Ecto.Query

  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Cutover
  alias SymmetryControl.Execution.Fence
  alias SymmetryControl.Gdd.Advance
  alias SymmetryControl.Gdd.Grants
  alias SymmetryControl.Gdd.ReceiptValidation
  alias SymmetryControl.Params
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.StateVersion

  require Fence

  @stages ~w(implement simplify review gates publish)
  # Writer stages execute before their settlement intent is admitted; a pre-drain writer run
  # may still record its completion receipt during drain.
  @settlement_stages ~w(implement simplify)
  @admitted_states ~w(dispatch_admitted running)
  @unresolved_states ~w(dispatch_admitted running potentially_issued unknown_needs_readback)
  @final_states ~w(succeeded already_issued potentially_issued aborted_before_send failed unknown_needs_readback superseded)
  @settle_states ~w(succeeded already_issued potentially_issued aborted_before_send failed unknown_needs_readback)
  @positive_states ~w(succeeded already_issued)
  @oid_regex ~r/^([0-9a-f]{40}|[0-9a-f]{64})$/

  @columns [
    :id,
    :task_id,
    :mode_generation,
    :stage,
    :subject_commit_oid,
    :contract_rev,
    :check_policy_sha256,
    :bundle_revision_id,
    :admitted_instance_id,
    :admitted_run_id,
    :action_key,
    :state,
    :destination,
    :remote_receipt
  ]

  @default_check_policy_sha256 :crypto.hash(:sha256, "symmetry:gdd:default-check-policy:v2")

  @doc "Stages accepted by the durable intent state machine."
  @spec stages() :: [String.t()]
  def stages, do: @stages

  @doc "Deterministic server-owned check policy digest when a task has no custom policy."
  @spec default_check_policy_sha256() :: binary()
  def default_check_policy_sha256, do: @default_check_policy_sha256

  @doc "Computes the canonical server-owned idempotency key for one stage intent."
  @spec action_key(map()) :: String.t()
  def action_key(attrs) do
    digest =
      %{
        "task_id" => Params.get(attrs, :task_id),
        "mode_generation" => Params.get(attrs, :mode_generation),
        "contract_rev" => Params.get(attrs, :contract_rev),
        "check_policy_sha256" => hex(Params.get(attrs, :check_policy_sha256)),
        "bundle_revision_id" => Params.get(attrs, :bundle_revision_id),
        "subject_commit_oid" => Params.get(attrs, :subject_commit_oid),
        "stage" => Params.get(attrs, :stage)
      }
      |> CanonicalJson.sha256()
      |> Base.encode16(case: :lower)

    "gdd:stage:#{Params.get(attrs, :stage)}:#{digest}"
  end

  @doc """
  Creates (or replays) a durable stage intent bound to the task's current
  authoritative tuple `(mode_generation, contract_rev, check_policy_sha256,
  bundle_revision_id, subject_commit_oid)`.
  """
  @spec create(map(), Credential.t()) :: {:ok, map(), :created | :replayed} | {:error, term()}
  def create(attrs, credential) do
    with {:ok, attrs} <- normalize_attrs(attrs) do
      Repo.transaction(fn -> create_tx(attrs, credential) end)
      |> unwrap()
      |> notify_room_state()
    end
  end

  defp create_tx(attrs, credential) do
    task = Tasks.lock!(attrs.task_id)
    Grants.authorize_task_instance!(task, credential)

    cond do
      task.execution_mode not in ["gdd", "trigger"] ->
        Repo.rollback(:execution_mode_not_gdd)

      task.mode_generation != attrs.mode_generation ->
        Repo.rollback(:mode_generation_mismatch)

      not authoritative_tuple_matches?(task, attrs) ->
        Repo.rollback(:tuple_mismatch)

      frozen_subject_conflict?(attrs) ->
        Repo.rollback(:subject_frozen)

      true ->
        case insert_or_replay(attrs) do
          {_intent, :created} = created ->
            StateVersion.bump_for_task!(attrs.task_id)
            created

          other ->
            other
        end
    end
  end

  defp frozen_subject_conflict?(attrs) do
    stages =
      if attrs.stage in ["implement", "simplify"],
        do: [attrs.stage, "review", "gates", "publish"],
        else: ["review", "gates", "publish"]

    Repo.exists?(
      from(g in "gdd_stage_intents",
        where:
          g.task_id == type(^attrs.task_id, :binary_id) and g.mode_generation == ^attrs.mode_generation and
            g.stage in ^stages and g.subject_commit_oid != ^attrs.subject_commit_oid
      )
    )
  end

  defp insert_or_replay(attrs) do
    row =
      Map.merge(attrs, %{
        action_key: attrs.action_key,
        state: "pending",
        inserted_at: Clock.now(),
        updated_at: Clock.now()
      })

    case Repo.insert_all("gdd_stage_intents", [dump(row)], returning: @columns, on_conflict: :nothing) do
      {1, [intent]} ->
        {normalize_row(intent), :created}

      {0, _rows} ->
        replay_existing(attrs)
    end
  end

  defp replay_existing(attrs) do
    intent =
      Repo.one(
        from(g in "gdd_stage_intents",
          where: g.task_id == type(^attrs.task_id, :binary_id) and g.action_key == ^attrs.action_key,
          select: map(g, ^@columns),
          lock: "FOR UPDATE"
        )
      )

    cond do
      is_nil(intent) ->
        Repo.rollback(:idempotency_conflict)

      same_binding?(normalize_row(intent), attrs) ->
        {normalize_row(intent), :replayed}

      true ->
        Repo.rollback(:idempotency_conflict)
    end
  end

  defp same_binding?(intent, attrs) do
    intent.task_id == attrs.task_id and
      intent.mode_generation == attrs.mode_generation and
      intent.stage == attrs.stage and
      intent.contract_rev == attrs.contract_rev and
      intent.check_policy_sha256 == attrs.check_policy_sha256 and
      intent.bundle_revision_id == attrs.bundle_revision_id and
      intent.subject_commit_oid == attrs.subject_commit_oid and
      intent.action_key == attrs.action_key and
      normalize_destination(intent.destination) == normalize_destination(attrs.destination)
  end

  @doc """
  Atomically admits one pending intent to `dispatch_admitted` for `(instance_id, run_id)`.

  Verifies under the owning task lock that:
  - the run belongs to `(task_id, instance_id)` with matching stage/kind, active lease,
    and matching `subject_commit_oid` / `bundle_revision_id`;
  - the intent tuple matches the task's current authoritative `(contract_rev,
    check_policy_sha256, active_bundle_revision_id)`;
  - for `publish` in GDD mode, fresh positive `review` and `gates` receipts exist on
    this exact authoritative tuple.

  Same `(instance_id, run_id)` replays return `{:ok, intent, :replay_readback_only}` so
  callers MUST perform readback-only recovery rather than issuing a second external write.
  """
  @spec admit(String.t(), String.t(), String.t() | nil, keyword()) ::
          {:ok, map(), :admitted | :replay_readback_only} | {:error, term()}
  def admit(intent_id, instance_id, run_id \\ nil, opts \\ []) do
    with {:ok, intent_uuid} <- Ecto.UUID.cast(intent_id),
         {:ok, instance_uuid} <- Ecto.UUID.cast(instance_id),
         {:ok, run_uuid} <- optional_uuid(run_id) do
      incoming_destination = Keyword.get(opts, :destination)
      fence_attrs = Keyword.get(opts, :fence)
      credential = Keyword.get(opts, :credential)

      Repo.transaction(fn ->
        admit_tx(intent_uuid, instance_uuid, run_uuid, incoming_destination, fence_attrs, credential)
      end)
      |> unwrap()
      |> notify_room_state()
    else
      :error -> {:error, :intent_not_found}
    end
  end

  defp admit_tx(intent_uuid, instance_uuid, run_uuid, incoming_destination, fence_attrs, credential) do
    drain_state = Cutover.lock_drain_state!()
    {task, intent} = lock_task_and_intent!(intent_uuid)
    normalized_incoming = normalize_destination(incoming_destination)

    cond do
      is_nil(run_uuid) ->
        Repo.rollback(:run_required)

      # P1-05: Destination & expected_author are frozen immutably on Create; Admit MUST NEVER
      # overwrite an existing destination or accept conflicting caller destination fields!
      not is_nil(normalized_incoming) and normalized_incoming != normalize_destination(intent.destination) ->
        Repo.rollback(:destination_immutable)

      intent.state in @admitted_states and intent.admitted_instance_id == instance_uuid and
          intent.admitted_run_id == run_uuid ->
        if task.mode_generation != intent.mode_generation or
             not authoritative_tuple_matches?(task, intent) do
          Repo.rollback(:tuple_mismatch)
        end

        verify_admitted_run!(task, intent, instance_uuid, run_uuid, fence: fence_attrs, credential: credential)
        {Grants.attach_human_grant(intent), :replay_readback_only}

      intent.state in @admitted_states ->
        Repo.rollback(:ownership_lost)

      intent.state != "pending" ->
        Repo.rollback(:not_pending)

      task.execution_mode not in ["gdd", "trigger"] ->
        Repo.rollback(:execution_mode_not_gdd)

      task.mode_generation != intent.mode_generation ->
        Repo.rollback(:mode_generation_mismatch)

      not authoritative_tuple_matches?(task, intent) ->
        Repo.rollback(:tuple_mismatch)

      task.execution_mode == "gdd" and intent.stage == "publish" and missing_fresh_stages(task, intent) != [] ->
        Repo.rollback(:fresh_stages_required)

      true ->
        if intent.stage not in @settlement_stages, do: Cutover.ensure_open!(drain_state)
        verify_admitted_run!(task, intent, instance_uuid, run_uuid, fence: fence_attrs, credential: credential)

        Repo.update_all(
          from(g in "gdd_stage_intents", where: g.id == type(^intent_uuid, :binary_id)),
          set: [
            state: "dispatch_admitted",
            admitted_instance_id: Ecto.UUID.dump!(instance_uuid),
            admitted_run_id: Ecto.UUID.dump!(run_uuid),
            updated_at: Clock.now()
          ]
        )

        result = %{
          intent
          | state: "dispatch_admitted",
            admitted_instance_id: instance_uuid,
            admitted_run_id: run_uuid
        }

        StateVersion.bump_for_task!(task.id)
        {Grants.attach_human_grant(result), :admitted}
    end
  end

  @doc "Stages still missing a positive receipt on the task's current authoritative tuple."
  @spec missing_fresh_stages(map(), map()) :: [String.t()]
  def missing_fresh_stages(task, intent) do
    if authoritative_tuple_matches?(task, intent) do
      satisfied =
        Repo.all(
          from(g in "gdd_stage_intents",
            where:
              g.task_id == type(^intent.task_id, :binary_id) and
                g.mode_generation == ^intent.mode_generation and
                g.contract_rev == ^intent.contract_rev and
                g.check_policy_sha256 == ^intent.check_policy_sha256 and
                g.bundle_revision_id == type(^intent.bundle_revision_id, :binary_id) and
                g.subject_commit_oid == ^intent.subject_commit_oid and
                g.stage in ["review", "gates"] and g.state in ^@positive_states,
            select: g.stage,
            distinct: true
          )
        )

      ["review", "gates"] -- satisfied
    else
      ["review", "gates"]
    end
  end

  @doc """
  Records one production terminal (or conservative) receipt keyed by `action_key`.

  This is the sole **Stage Intent** settlement transition: only the instance bound
  to an admitted intent may record the first receipt, exact terminal replays stay
  idempotent, and every accepted positive receipt advances the pipeline exactly once.
  """
  @spec record_receipt(String.t(), map(), Credential.t()) ::
          {:ok, {:accepted | :replayed, map()}} | {:error, term()}
  def record_receipt(action_key, body, %Credential{kind: :instance_token, instance_id: instance_id} = credential)
      when is_map(body) do
    state = Map.get(body, "state")

    with true <- is_binary(action_key) and body["action_key"] == action_key,
         true <- state in @settle_states,
         true <- is_map(body["remote_receipt"]),
         {:ok, task_uuid} <- Ecto.UUID.cast(body["task_id"] || "") do
      Repo.transaction(fn -> record_receipt_tx(action_key, task_uuid, body, instance_id, credential) end)
      |> notify_room_state(task_uuid)
    else
      false -> {:error, :invalid_receipt}
      :error -> {:error, :receipt_not_found}
    end
  end

  def record_receipt(_action_key, _body, _credential), do: {:error, :unauthorized}

  defp record_receipt_tx(action_key, task_uuid, body, instance_id, credential) do
    task = lock_receipt_task!(task_uuid)
    intent = lock_receipt_intent!(task_uuid, action_key)
    state = body["state"]
    remote_receipt = body["remote_receipt"]

    cond do
      is_nil(intent) ->
        Repo.rollback(:receipt_not_found)

      is_nil(intent.admitted_instance_id) ->
        Repo.rollback(:ownership_lost)

      intent.admitted_instance_id != instance_id ->
        Repo.rollback(:unauthorized)

      intent.stage != body["stage"] or intent.subject_commit_oid != body["subject_commit_oid"] ->
        Repo.rollback(:idempotency_conflict)

      # Readback settlement MUST precede the final-state replay branch: `potentially_issued`
      # and `unknown_needs_readback` are both unresolved and final, so a readback-confirmed
      # terminal would otherwise roll back as an `:idempotency_conflict` and strand the intent.
      intent.state in @admitted_states or
          (intent.state in ["unknown_needs_readback", "potentially_issued"] and
             state in ["succeeded", "already_issued", "failed", "aborted_before_send"]) ->
        accept_receipt!(task, intent, state, remote_receipt, action_key, credential)

      intent.state in @final_states ->
        if equivalent_final_receipt?(intent, state, remote_receipt) do
          {:replayed, receipt_payload(action_key, true)}
        else
          Repo.rollback(:idempotency_conflict)
        end

      true ->
        Repo.rollback(:ownership_lost)
    end
  end

  defp accept_receipt!(task, intent, state, remote_receipt, action_key, credential) do
    if task.mode_generation != intent.mode_generation or not authoritative_tuple_matches?(task, intent) do
      Repo.rollback(:ownership_lost)
    end

    allow_terminal_state = terminal_state_for(intent.stage, state)

    # P1-01: Allow durable replay of a `failed` receipt for a `failed` run, OR a
    # positive `succeeded` receipt for a `succeeded` run (preventing contradictory
    # run/intent state after transient receipt transport loss before commit/ACK!).
    verify_admitted_run!(task, intent, intent.admitted_instance_id, intent.admitted_run_id,
      allow_terminal_state: allow_terminal_state,
      fence: :admitted,
      credential: credential
    )

    case ReceiptValidation.validate(intent.stage, state, intent.subject_commit_oid, remote_receipt) do
      :ok ->
        Repo.update_all(
          from(g in "gdd_stage_intents", where: g.id == type(^intent.id, :binary_id)),
          set: [state: state, remote_receipt: remote_receipt, updated_at: Clock.now()]
        )

        if task.execution_mode == "gdd" and state in @positive_states do
          Advance.advance_stage_tx!(task, intent, state)
        end

        StateVersion.bump_for_task!(task.id)
        {:accepted, receipt_payload(action_key, false)}

      {:error, reason} ->
        Repo.rollback(reason)
    end
  end

  defp terminal_state_for(stage, "failed") when stage in ["implement", "simplify", "review", "gates"], do: "failed"

  defp terminal_state_for(stage, state)
       when state in ["succeeded", "already_issued"] and stage in ["implement", "simplify", "review", "gates"],
       do: "succeeded"

  defp terminal_state_for(_stage, _state), do: nil

  defp receipt_payload(action_key, replayed?) do
    %{
      "kind" => "external_effect",
      "id" => action_key,
      "replayed" => replayed?,
      "outcome" => if(replayed?, do: "replayed", else: "accepted")
    }
  end

  defp lock_receipt_task!(task_uuid) do
    task =
      Repo.one(
        from(t in "tasks",
          where: t.id == type(^task_uuid, :binary_id),
          select: %{
            id: t.id,
            project_id: t.project_id,
            execution_mode: t.execution_mode,
            mode_generation: t.mode_generation,
            current_contract_rev: t.current_contract_rev,
            check_policy_sha256: t.check_policy_sha256,
            gdd_base_branch: t.gdd_base_branch,
            active_bundle_revision_id: t.active_bundle_revision_id
          },
          lock: "FOR UPDATE"
        )
      )

    if is_nil(task), do: Repo.rollback(:receipt_not_found)

    %{
      task
      | id: UUID.string(task.id),
        project_id: UUID.string(task.project_id),
        active_bundle_revision_id: UUID.string(task.active_bundle_revision_id)
    }
  end

  defp lock_receipt_intent!(task_uuid, action_key) do
    case Repo.one(
           from(g in "gdd_stage_intents",
             where: g.task_id == type(^task_uuid, :binary_id) and g.action_key == ^action_key,
             select: map(g, ^@columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> nil
      intent -> normalize_row(intent)
    end
  end

  @doc """
  Fences every intent of a generation superseded by `Pause & Take Over`.

  Must run while the `tasks` row is locked by the caller.
  """
  @spec invalidate_for_takeover!(String.t(), integer()) :: [map()]
  def invalidate_for_takeover!(task_id, fenced_generation) do
    fenced =
      Repo.all(
        from(g in "gdd_stage_intents",
          where:
            g.task_id == type(^task_id, :binary_id) and g.mode_generation < ^fenced_generation and
              g.state in ["pending", "dispatch_admitted", "running"],
          order_by: [asc: g.id],
          select: %{id: g.id, stage: g.stage, state: g.state},
          lock: "FOR UPDATE"
        )
      )

    Enum.map(fenced, fn %{id: id, stage: stage, state: state} ->
      next = takeover_state(state)

      Repo.update_all(
        from(g in "gdd_stage_intents", where: g.id == ^id),
        set: [state: next, updated_at: Clock.now()]
      )

      %{id: Ecto.UUID.load!(id), stage: stage, previous_state: state, state: next}
    end)
  end

  defp takeover_state("pending"), do: "superseded"
  defp takeover_state("dispatch_admitted"), do: "potentially_issued"
  defp takeover_state("running"), do: "unknown_needs_readback"

  @doc """
  Reconciles a fenced intent against provider readback.

  Only `potentially_issued` / `unknown_needs_readback` intents qualify, only the
  admitted instance may report, and positive states must pass `Gdd.ReceiptValidation.validate/4`
  (requiring exact observed `head_oid == subject_commit_oid` and provider proof).
  """
  @spec reconcile(String.t(), String.t(), String.t(), map(), keyword()) ::
          {:ok, map(), :accepted | :replayed} | {:error, term()}
  def reconcile(intent_id, instance_id, state, receipt, opts \\ []) do
    cond do
      state not in ~w(succeeded already_issued failed aborted_before_send unknown_needs_readback) ->
        {:error, :invalid_state}

      not is_map(receipt) ->
        {:error, :invalid_receipt}

      true ->
        with {:ok, intent_uuid} <- UUID.cast(intent_id),
             {:ok, instance_uuid} <- UUID.cast(instance_id) do
          Repo.transaction(fn -> reconcile_tx(intent_uuid, instance_uuid, state, receipt, opts) end)
          |> unwrap()
          |> notify_room_state()
        else
          :error -> {:error, :intent_not_found}
        end
    end
  end

  defp reconcile_tx(intent_uuid, instance_uuid, state, receipt, opts) do
    {_task, intent} = lock_task_and_intent!(intent_uuid)
    envelope = Keyword.get(opts, :envelope)

    cond do
      intent.admitted_instance_id != instance_uuid ->
        Repo.rollback(:unauthorized)

      not envelope_matches_intent?(envelope, intent) ->
        Repo.rollback(:idempotency_conflict)

      intent.state in @final_states and
          equivalent_final_receipt?(intent, state, receipt) ->
        {intent, :replayed}

      # P1-05: Include `dispatch_admitted` so an intent whose daemon crashed after Control
      # admission and before submitting a receipt can reconcile readback-only without resending!
      intent.state in ~w(dispatch_admitted potentially_issued unknown_needs_readback) ->
        case ReceiptValidation.validate(intent.stage, state, intent.subject_commit_oid, receipt) do
          :ok ->
            # P1-05: Monotonic readback convergence — if an active live sender is still
            # holding a fresh `dispatch_admitted` lease and a concurrent readback finds no
            # marker yet (`unknown_needs_readback`), do NOT fence the active sender early!
            if intent.state == "dispatch_admitted" and state == "unknown_needs_readback" and
                 active_sender_lease_live?(intent) do
              {intent, :replayed}
            else
              Repo.update_all(
                from(g in "gdd_stage_intents", where: g.id == type(^intent_uuid, :binary_id)),
                set: [state: state, remote_receipt: receipt, updated_at: Clock.now()]
              )

              StateVersion.bump_for_task!(intent.task_id)
              {%{intent | state: state, remote_receipt: receipt}, :accepted}
            end

          {:error, reason} ->
            Repo.rollback(reason)
        end

      true ->
        Repo.rollback(:not_reconcilable)
    end
  end

  @doc """
  Lists reconcilable publish intents (`dispatch_admitted` / `potentially_issued` /
  `unknown_needs_readback`) or filtered pending intents for an instance.

  R3-P1-01 & P1-05: Applies stage/state eligibility in SQL BEFORE `LIMIT` so pending
  or non-publish intents NEVER starve publish readback recovery, and includes
  `dispatch_admitted` publish intents (whose daemon crashed before receipt).
  """
  @spec list_for_instance(String.t(), keyword()) :: [map()]
  def list_for_instance(instance_id, opts \\ []) do
    limit = Keyword.get(opts, :limit, 20)
    mode = Keyword.get(opts, :mode, :reconcilable_publish)
    now = Clock.now()

    base_query =
      from(g in "gdd_stage_intents",
        join: t in "tasks",
        on: t.id == g.task_id,
        join: p in "projects",
        on: p.id == t.project_id,
        join: u in "users",
        on: u.team_id == p.team_id,
        join: i in "instances",
        on: i.owner_user_id == u.id and i.id == type(^instance_id, :binary_id),
        left_join: r in "runs",
        on: r.id == g.admitted_run_id,
        left_join: l in "leases",
        on: l.run_id == g.admitted_run_id
      )

    filtered =
      case mode do
        :reconcilable_publish ->
          where(
            base_query,
            [g, _t, _p, _u, _i, r, l],
            # P1-05: Single live-owner eligibility predicate — NEVER admit a
            # `dispatch_admitted` intent into readback discovery while the admitted
            # run's lease is STILL live/unexpired!
            g.stage == "publish" and
              g.admitted_instance_id == type(^instance_id, :binary_id) and
              (g.state in ["potentially_issued", "unknown_needs_readback"] or
                 (g.state == "dispatch_admitted" and
                    (is_nil(r.id) or r.state not in ["claimed", "running"] or is_nil(l.run_id) or
                       l.claim_id != r.claim_id or not Fence.live_lease_where(l.expires_at, ^now))))
          )

        :all ->
          where(
            base_query,
            [g, t, _p, _u, _i, r, l],
            (g.state == "pending" and t.execution_mode in ["gdd", "trigger"] and
               t.mode_generation == g.mode_generation) or
              (g.admitted_instance_id == type(^instance_id, :binary_id) and
                 (g.state in ["potentially_issued", "unknown_needs_readback"] or
                    (g.state == "dispatch_admitted" and
                       (is_nil(r.id) or r.state not in ["claimed", "running"] or is_nil(l.run_id) or
                          l.claim_id != r.claim_id or not Fence.live_lease_where(l.expires_at, ^now)))))
          )
      end

    from(g in filtered,
      order_by: [asc: g.updated_at, asc: g.inserted_at, asc: g.id],
      limit: ^limit,
      select: map(g, ^@columns)
    )
    |> Repo.all()
    |> Enum.map(fn row -> row |> normalize_row() |> Grants.attach_human_grant() end)
  end

  @doc "Returns intents for a task in creation order."
  @spec for_task(String.t()) :: [map()]
  def for_task(task_id) do
    from(g in "gdd_stage_intents",
      where: g.task_id == type(^task_id, :binary_id),
      order_by: [asc: g.inserted_at, asc: g.id],
      select: map(g, ^@columns)
    )
    |> Repo.all()
    |> Enum.map(&normalize_row/1)
  end

  @doc "True when any intent or PR review for the task still needs readback or settlement."
  @spec unresolved?(String.t()) :: boolean()
  def unresolved?(task_id) do
    Repo.exists?(
      from(g in "gdd_stage_intents",
        where: g.task_id == type(^task_id, :binary_id) and g.state in ^@unresolved_states
      )
    ) or
      Repo.exists?(
        from(r in "pr_review_requests",
          where: r.task_id == type(^task_id, :binary_id) and r.state in ^@unresolved_states
        )
      )
  end

  @doc "Authoritative run verification shared by admission and effect-receipt settlement."
  @spec verify_admitted_run!(map(), map(), String.t(), String.t() | nil, keyword()) :: :ok
  def verify_admitted_run!(task, intent, instance_id, run_id, opts \\ [])
  def verify_admitted_run!(_task, _intent, _instance_id, nil, _opts), do: Repo.rollback(:ownership_lost)

  def verify_admitted_run!(task, intent, instance_id, run_id, opts) do
    allow_terminal_state = Keyword.get(opts, :allow_terminal_state)

    # The caller already holds the task lock, so the fence re-locks the canonical
    # `task -> room -> run -> request -> lease` head in that same order and owns the
    # owner/lease/epoch checks instead of hand-rolled `FOR UPDATE` joins.
    fence = Fence.lock_and_authorize_instance!(run_id, instance_id, Keyword.take(opts, [:credential]))

    case Keyword.get(opts, :fence) do
      %{} = attrs ->
        fence
        |> Fence.verify_identity!(attrs)
        |> Fence.verify_lease_binding!()
        |> Fence.verify_epoch!(attrs)

      :admitted ->
        # Effect-receipt settlement replays for an intent already bound at admission time
        # (must survive daemon restart where no live fence is re-submitted).
        fence
        |> Fence.verify_request_binding!()
        |> Fence.verify_lease_binding!()

      _ ->
        Repo.rollback(:ownership_lost)
    end

    run = fence.run
    request = fence.request
    now = Clock.now()

    allowed_kinds = allowed_request_kinds_for_stage(intent.stage)

    # P1-02: Require a non-nil frozen bundle_revision_id matching the intent (never nil == nil!).
    bundle_matches? =
      is_binary(intent.bundle_revision_id) and
        not is_nil(run.bundle_revision_id) and
        UUID.string(run.bundle_revision_id) == intent.bundle_revision_id

    # P1-01: Allow durable replay of a stage effect receipt matching the exact terminal
    # state of its owning run (`failed` receipt for a `failed` run, or `succeeded` receipt
    # for a `succeeded` run), preserving instance/task/stage/subject/bundle/generation/claim fences.
    terminal_replay_ok? = is_binary(allow_terminal_state) and run.state == allow_terminal_state

    run_state_ok? = run.state in ["claimed", "running"] or terminal_replay_ok?

    lease_ok? = terminal_replay_ok? or Fence.lease_live?(fence.lease.expires_at, now)

    if (request.task_id || fence.room.task_id) != task.id or
         not run_state_ok? or
         request.kind not in allowed_kinds or
         request.stage != intent.stage or
         request.disposition != "stage" or
         not is_binary(run.subject_commit_oid) or
         run.subject_commit_oid != intent.subject_commit_oid or
         not bundle_matches? or
         not lease_ok? do
      Repo.rollback(:ownership_lost)
    end

    :ok
  end

  @doc false
  def authoritative_tuple_matches?(task, tuple) do
    # P1-02: Mode 2 authority path MUST freeze non-nil contract_rev, check_policy_sha256,
    # AND active_bundle_revision_id (NEVER allowing nil == nil to satisfy bundle equality!).
    contract_ok? =
      is_integer(task.current_contract_rev) and task.current_contract_rev >= 1 and
        task.current_contract_rev == tuple.contract_rev

    policy_ok? =
      is_binary(task.check_policy_sha256) and byte_size(task.check_policy_sha256) == 32 and
        task.check_policy_sha256 == tuple.check_policy_sha256

    bundle_ok? =
      is_binary(task.active_bundle_revision_id) and is_binary(tuple.bundle_revision_id) and
        task.active_bundle_revision_id == tuple.bundle_revision_id

    contract_ok? and policy_ok? and bundle_ok?
  end

  @doc """
  True when an incoming final receipt is idempotently equivalent to the stored final
  state — either byte-identical, OR monotonic readback/fresh-ACK equivalence between
  `succeeded` (`created`) and `already_issued` (`found`) for the EXACT same verified
  effect (`provider`, `pr_number`, `head_oid`/`subject_commit_oid`, `source_ref`, `base_ref`,
  `remote_url`/`actor`) (P1-05).
  """
  @spec equivalent_final_receipt?(map(), String.t(), map()) :: boolean()
  def equivalent_final_receipt?(intent, incoming_state, incoming_receipt) when is_map(incoming_receipt) do
    stored_receipt = intent.remote_receipt || %{}

    cond do
      intent.state == incoming_state and
          CanonicalJson.sha256(stored_receipt) == CanonicalJson.sha256(incoming_receipt) ->
        true

      intent.state in @positive_states and incoming_state in @positive_states and
          ReceiptValidation.validate(intent.stage, incoming_state, intent.subject_commit_oid, incoming_receipt) == :ok ->
        positive_effects_equivalent?(intent.stage, stored_receipt, incoming_receipt)

      true ->
        false
    end
  end

  def equivalent_final_receipt?(_intent, _state, _receipt), do: false

  defp positive_effects_equivalent?("publish", stored, incoming) do
    Enum.all?(
      ~w(provider pr_number head_oid source_ref base_ref remote_url),
      &(Map.get(stored, &1) == Map.get(incoming, &1))
    ) and
      normalized_actor(Map.get(stored, "actor")) == normalized_actor(Map.get(incoming, "actor")) and
      Map.get(stored, "outcome") in ~w(created updated found) and
      Map.get(incoming, "outcome") in ~w(created updated found)
  end

  defp positive_effects_equivalent?(_stage, stored, incoming),
    do: CanonicalJson.sha256(stored) == CanonicalJson.sha256(incoming)

  defp normalized_actor(value) when is_binary(value), do: value |> String.trim() |> String.downcase()
  defp normalized_actor(nil), do: nil
  defp normalized_actor(other), do: other

  defp envelope_matches_intent?(nil, _intent), do: true
  defp envelope_matches_intent?(%{} = env, intent), do: Grants.envelope_matches_intent?(env, intent)
  defp normalize_destination(dest), do: Grants.normalize_destination(dest)
  defp valid_publish_destination?(dest), do: Grants.valid_publish_destination?(dest)

  defp active_sender_lease_live?(%{admitted_run_id: nil}), do: false

  defp active_sender_lease_live?(%{admitted_run_id: run_id}) do
    now = Clock.now()

    Repo.exists?(
      from(r in "runs",
        join: l in "leases",
        on: l.run_id == r.id,
        where:
          r.id == type(^run_id, :binary_id) and
            r.state in ["claimed", "running"] and
            l.claim_id == r.claim_id and
            Fence.live_lease_where(l.expires_at, ^now)
      )
    )
  end

  defp allowed_request_kinds_for_stage("gates"), do: ["gate_check"]
  defp allowed_request_kinds_for_stage("publish"), do: ["external_effect"]
  defp allowed_request_kinds_for_stage(stage) when stage in ["implement", "simplify", "review"], do: ["gdd_stage"]
  defp allowed_request_kinds_for_stage(_stage), do: []

  defp lock_task_and_intent!(intent_uuid) do
    peek =
      Repo.one(
        from(g in "gdd_stage_intents",
          where: g.id == type(^intent_uuid, :binary_id),
          select: %{task_id: g.task_id}
        )
      )

    if is_nil(peek), do: Repo.rollback(:intent_not_found)

    task_id = UUID.string(peek.task_id)
    task = Tasks.lock!(task_id)

    case Repo.one(
           from(g in "gdd_stage_intents",
             where: g.id == type(^intent_uuid, :binary_id) and g.task_id == type(^task_id, :binary_id),
             select: map(g, ^@columns),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> Repo.rollback(:intent_not_found)
      intent -> {task, normalize_row(intent)}
    end
  end

  defp normalize_attrs(attrs) do
    task_id = Params.get(attrs, :task_id)
    check_policy = Params.get(attrs, :check_policy_sha256)
    bundle = Params.get(attrs, :bundle_revision_id)

    with {:ok, task_id} <- UUID.cast(task_id),
         {:ok, bundle_id} <- UUID.cast(bundle),
         {:ok, check_policy} <- normalize_hex32(check_policy),
         mode_generation when is_integer(mode_generation) and mode_generation >= 1 <-
           Params.get(attrs, :mode_generation),
         stage when stage in @stages <- Params.get(attrs, :stage),
         subject when is_binary(subject) <- Params.get(attrs, :subject_commit_oid),
         true <- Regex.match?(@oid_regex, subject),
         contract_rev when is_integer(contract_rev) and contract_rev >= 1 <- Params.get(attrs, :contract_rev),
         destination = normalize_destination(Params.get(attrs, :destination)),
         true <- stage != "publish" or valid_publish_destination?(destination) do
      base = %{
        task_id: task_id,
        mode_generation: mode_generation,
        stage: stage,
        subject_commit_oid: subject,
        contract_rev: contract_rev,
        check_policy_sha256: check_policy,
        bundle_revision_id: bundle_id,
        admitted_instance_id: nil,
        admitted_run_id: nil,
        destination: destination,
        remote_receipt: nil
      }

      # Server ALWAYS derives canonical action_key from normalized server-owned fields.
      derived_key = action_key(base)

      case Params.get(attrs, :action_key) do
        nil ->
          {:ok, Map.put(base, :action_key, derived_key)}

        ^derived_key ->
          {:ok, Map.put(base, :action_key, derived_key)}

        _supplied_mismatch ->
          {:error, :action_key_mismatch}
      end
    else
      _other -> {:error, :invalid_intent}
    end
  end

  defp dump(attrs) do
    %{
      task_id: Ecto.UUID.dump!(attrs.task_id),
      mode_generation: attrs.mode_generation,
      stage: attrs.stage,
      subject_commit_oid: attrs.subject_commit_oid,
      contract_rev: attrs.contract_rev,
      check_policy_sha256: attrs.check_policy_sha256,
      bundle_revision_id: UUID.dump(attrs.bundle_revision_id),
      admitted_instance_id: UUID.dump(attrs.admitted_instance_id),
      admitted_run_id: UUID.dump(attrs.admitted_run_id),
      action_key: attrs.action_key,
      state: attrs.state,
      destination: attrs.destination,
      remote_receipt: attrs.remote_receipt,
      inserted_at: attrs.inserted_at,
      updated_at: attrs.updated_at
    }
  end

  defp normalize_row(intent) when is_map(intent) do
    %{
      id: UUID.string(intent.id),
      task_id: UUID.string(intent.task_id),
      mode_generation: intent.mode_generation,
      stage: intent.stage,
      subject_commit_oid: intent.subject_commit_oid,
      contract_rev: intent.contract_rev,
      check_policy_sha256: intent.check_policy_sha256,
      bundle_revision_id: UUID.string(intent.bundle_revision_id),
      admitted_instance_id: UUID.string(intent.admitted_instance_id),
      admitted_run_id: UUID.string(intent.admitted_run_id),
      action_key: intent.action_key,
      state: intent.state,
      destination: Map.get(intent, :destination),
      human_grant: Map.get(intent, :human_grant),
      remote_receipt: Map.get(intent, :remote_receipt)
    }
  end

  defp unwrap({:ok, {value, tag}}), do: {:ok, value, tag}
  defp unwrap({:error, reason}), do: {:error, reason}

  defp notify_room_state(result, receipt_task_id \\ nil) do
    task_id =
      case result do
        {:ok, %{task_id: task_id}, outcome} when outcome in [:created, :admitted, :accepted] -> task_id
        {:ok, {:accepted, _receipt}} -> receipt_task_id
        _other -> nil
      end

    Notify.room_state_for_task(task_id)
    result
  end

  defp optional_uuid(nil), do: {:ok, nil}
  defp optional_uuid(value) when is_binary(value), do: Ecto.UUID.cast(value)
  defp optional_uuid(_value), do: :error

  defp normalize_hex32(value) when is_binary(value) and byte_size(value) == 32, do: {:ok, value}
  defp normalize_hex32(value) when is_binary(value) and byte_size(value) == 64, do: Base.decode16(value, case: :mixed)
  defp normalize_hex32(_value), do: :error

  defp hex(value) when is_binary(value) and byte_size(value) == 32, do: Base.encode16(value, case: :lower)
  defp hex(value) when is_binary(value), do: String.downcase(value)
end
