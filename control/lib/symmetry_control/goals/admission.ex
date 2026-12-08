defmodule SymmetryControl.Goals.Admission do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      active_task_for_item?: 1,
      allowed_values: 2,
      current_revision!: 1,
      lock_task!: 1,
      map_has_key?: 2,
      now: 1,
      optional_uuid!: 2,
      parse_digest: 1,
      parse_subject: 1,
      parse_subject!: 1,
      policy_integer: 2,
      policy_integer: 3,
      required_map!: 2,
      required_uuid!: 2,
      rollback: 1,
      stamp_insert: 2,
      stamp_update: 2,
      unwrap!: 1,
      valid_uuid?: 1,
      value: 2,
      value: 3
    ]

  alias Ecto.Changeset
  alias SymmetryControl.Goals.Admission.Completion
  alias SymmetryControl.Goals.Admission.Plan
  alias SymmetryControl.Goals.Admission.ProviderScope
  alias SymmetryControl.Goals.Budget
  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.ContextSnapshot
  alias SymmetryControl.Goals.GoalBudgetReservation
  alias SymmetryControl.Goals.GoalExternalWait
  alias SymmetryControl.Goals.Handoff
  alias SymmetryControl.Goals.Reconciliation.Candidates
  alias SymmetryControl.Goals.ValidationProfiles
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.Project

  @nonterminal_task_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "waiting_for_input",
    "paused",
    "cancelling"
  ]
  @default_max_parallel_tasks 1
  @default_max_run_attempts 2

  @doc false
  defdelegate admit_plan_items!(goal, items, opts), to: Plan

  @doc false
  defdelegate resource_allowed?(policy, resource_id), to: ProviderScope

  @doc false
  defdelegate goal_predicate_matches_evidence?(predicate, evidence), to: Completion

  @doc false
  defdelegate creates_cycle?(goal_id, work_item_id, depends_on_id), to: Completion

  @doc false
  def ensure_achievable!(goal, payload), do: Completion.ensure_achievable!(goal, payload, @nonterminal_task_states)

  @doc false
  def admit_plan_task!(goal, resource, model_profile, subject, payload, admission_key, opts) do
    revision = current_revision!(goal)
    profiles = allowed_values(revision.execution_policy, "allowed_model_profiles")

    if profiles != [] and model_profile not in profiles, do: rollback(:model_not_allowed)

    ensure_admission_capacity!(goal, revision)

    requested_session_id = optional_uuid!(payload, :requested_session_id)
    session_mode = Handoff.admission_session_mode!(payload, requested_session_id)
    Handoff.ensure_plan_requested_session_available!(resource, requested_session_id, session_mode)

    if session_mode == "handoff", do: rollback(:unsupported_capability)

    limits = Budget.admission_limits!(%{}, opts)

    {limits, reservation_amount, required_capabilities} =
      Budget.server_admission_budget!(goal, revision, limits)

    snapshot_id = Ecto.UUID.generate()

    snapshot_document =
      ContextAssembly.planning_context_snapshot_document(
        goal,
        revision,
        resource,
        subject,
        snapshot_id,
        now(opts),
        nil
      )

    snapshot = insert_context_snapshot!(goal, nil, snapshot_id, snapshot_document, opts)

    admission = %{
      "schema_version" => "symmetry.admission.v1",
      "admission_id" => admission_key,
      "goal_id" => goal.id,
      "goal_revision" => goal.current_revision,
      "work_item_id" => nil,
      "purpose" => "plan",
      "context_snapshot_id" => snapshot.id,
      "context_hash" => snapshot_document["content_hash"],
      "model_profile" => model_profile,
      "session_mode" => session_mode,
      "requested_session_id" => requested_session_id,
      "subject" => subject,
      "limits" => limits,
      "validation_of_task_id" => nil,
      "provider_scope" => nil
    }

    project = Repo.get(Project, goal.project_id) || rollback(:not_found)

    insert_admitted_task_and_reservation!(
      goal,
      revision,
      %{
        admission: admission,
        admission_key: admission_key,
        model_profile: model_profile,
        workspace: project.default_workspace,
        required_capabilities: required_capabilities,
        work_item_id: nil,
        snapshot_id: snapshot.id,
        purpose: "plan",
        validation_of_task_id: nil,
        requested_session_id: requested_session_id,
        handoff_source_run_id: nil,
        reservation_amount: reservation_amount
      },
      opts
    )
  end

  @doc false
  def admit_authorized_task!(goal, item, purpose, model_profile, payload, opts) do
    ensure_admissible_item!(goal, item)
    ensure_unaccepted_item!(goal, item)
    Completion.ensure_dependencies_satisfied!(goal, item)
    ensure_task_policy!(goal, item, purpose, model_profile, payload)
    admit_task!(goal, item, purpose, model_profile, payload, opts)
  end

  @doc false
  def ensure_admissible_item!(goal, item) do
    if !(item.goal_id == goal.id and item.admitted_revision == goal.current_revision),
      do: rollback(:stale_revision)
  end

  @doc false
  def ensure_unaccepted_item!(goal, item) do
    if Candidates.accepted_work_item?(goal, item.id), do: rollback(:already_accepted)
  end

  @doc false
  def manual_admission_payload!(goal, item, purpose, payload, mutation_id, opts) do
    reject_caller_derived_admission_fields!(payload)

    case {purpose, value(payload, :session_mode, "fresh")} do
      {"observe", "handoff"} ->
        rollback(:unsupported_capability)

      {_purpose, "handoff"} ->
        Map.put(payload, :admission_key, mutation_id)

      {"observe", _session_mode} ->
        manual_external_observation_payload!(goal, item, payload)

      {"validate", _session_mode} ->
        Map.put(payload, :admission_key, mutation_id)

      _ ->
        payload
        |> Map.put(:admission_key, mutation_id)
        |> Map.put(:subject, manual_admission_subject!(goal, item, opts))
    end
  end

  defp admit_task!(goal, item, purpose, model_profile, payload, opts) do
    revision = current_revision!(goal)
    admission_key = optional_uuid!(payload, :admission_key) || Ecto.UUID.generate()

    ensure_admission_capacity!(goal, revision)

    if active_task_for_item?(item.id), do: rollback(:active_task)

    requested_session_id = optional_uuid!(payload, :requested_session_id)
    session_mode = Handoff.admission_session_mode!(payload, requested_session_id)
    Handoff.ensure_requested_session_available!(item, requested_session_id, session_mode)

    handoff_source =
      Handoff.handoff_source!(
        goal,
        item.id,
        item.repository_resource_id,
        payload,
        session_mode,
        opts
      )

    subject =
      case handoff_source do
        nil -> admission_subject!(goal, item, purpose, payload, opts)
        source -> Handoff.handoff_admission_subject!(goal, item, purpose, payload, source, opts)
      end

    limits = Budget.admission_limits!(payload, opts)

    {limits, reservation_amount, required_capabilities} =
      Budget.server_admission_budget!(goal, revision, limits)

    provider_scope = ProviderScope.admission_provider_scope!(goal, revision, item, purpose)

    required_capabilities =
      ProviderScope.require_provider_access(required_capabilities, provider_scope)

    validation_bindings =
      admission_validation_bindings!(
        item.acceptance_contract,
        revision.execution_policy,
        purpose,
        opts
      )

    snapshot_id = Ecto.UUID.generate()

    snapshot_document =
      ContextAssembly.context_snapshot_document(
        goal,
        revision,
        item,
        purpose,
        model_profile,
        subject,
        validation_bindings,
        snapshot_id,
        admission_next_action(payload, purpose, model_profile),
        now(opts),
        handoff_source
      )

    snapshot = insert_context_snapshot!(goal, item.id, snapshot_id, snapshot_document, opts)

    validation_of_task_id = optional_uuid!(payload, :validation_of_task_id)

    admission = %{
      "schema_version" => "symmetry.admission.v1",
      "admission_id" => admission_key,
      "goal_id" => goal.id,
      "goal_revision" => goal.current_revision,
      "work_item_id" => item.id,
      "purpose" => purpose,
      "context_snapshot_id" => snapshot.id,
      "context_hash" => snapshot_document["content_hash"],
      "model_profile" => model_profile,
      "session_mode" => session_mode,
      "requested_session_id" => requested_session_id,
      "subject" => subject,
      "limits" => limits,
      "validation_of_task_id" => validation_of_task_id,
      "provider_scope" => provider_scope
    }

    admission =
      if handoff_source,
        do: Map.put(admission, "handoff_source_run_id", handoff_source.run_id),
        else: admission

    task =
      insert_admitted_task_and_reservation!(
        goal,
        revision,
        %{
          admission: admission,
          admission_key: admission_key,
          model_profile: model_profile,
          workspace: item.workspace,
          required_capabilities: required_capabilities,
          work_item_id: item.id,
          snapshot_id: snapshot.id,
          purpose: purpose,
          validation_of_task_id: validation_of_task_id,
          requested_session_id: requested_session_id,
          handoff_source_run_id: handoff_source && handoff_source.run_id,
          reservation_amount: reservation_amount
        },
        opts
      )

    item
    |> Changeset.change(orchestration_task_id: task.id)
    |> Changeset.optimistic_lock(:lock_version)
    |> stamp_update(now(opts))
    |> Repo.update!()

    task
  end

  defp ensure_admission_capacity!(goal, revision) do
    task_count = Repo.aggregate(from(task in Task, where: task.goal_id == ^goal.id), :count)
    max_admissions = policy_integer(revision.execution_policy, "max_task_admissions")
    if max_admissions && task_count >= max_admissions, do: rollback(:admission_limit_reached)

    active_count =
      Repo.aggregate(
        from(task in Task,
          where: task.goal_id == ^goal.id and task.state in ^@nonterminal_task_states
        ),
        :count
      )

    if active_count >=
         policy_integer(
           revision.execution_policy,
           "max_parallel_tasks",
           @default_max_parallel_tasks
         ),
       do: rollback(:parallel_limit_reached)
  end

  defp insert_context_snapshot!(goal, work_item_id, snapshot_id, snapshot_document, opts) do
    case validate_contract(:context_snapshot, snapshot_document, opts) do
      :ok -> :ok
      {:error, reason} -> rollback({:invalid_contract, reason})
    end

    content_hash = snapshot_document["content_hash"] |> parse_digest() |> unwrap!()

    %ContextSnapshot{id: snapshot_id}
    |> ContextSnapshot.changeset(%{
      goal_id: goal.id,
      goal_revision: goal.current_revision,
      work_item_id: work_item_id,
      schema_version: 1,
      content_hash: content_hash,
      payload: snapshot_document
    })
    |> stamp_insert(now(opts))
    |> Repo.insert!()
  end

  defp insert_admitted_task_and_reservation!(goal, revision, spec, opts) do
    case validate_contract(:admission, spec.admission, opts) do
      :ok -> :ok
      {:error, reason} -> rollback({:invalid_contract, reason})
    end

    {request_hash, request_hash_version} = RequestHash.write(spec.admission)

    task =
      %Task{}
      |> Task.changeset(%{
        idempotency_key: "goal:#{goal.id}:#{spec.admission_key}",
        request_hash: request_hash,
        request_hash_version: request_hash_version,
        goal: goal.title,
        agent_profile: spec.model_profile,
        workspace: spec.workspace,
        input: spec.admission,
        required_capabilities: spec.required_capabilities,
        state: "queued",
        current_generation: 0,
        attempt_generation: 1,
        work_item_id: spec.work_item_id,
        goal_id: goal.id,
        goal_revision: goal.current_revision,
        context_snapshot_id: spec.snapshot_id,
        purpose: spec.purpose,
        validation_of_task_id: spec.validation_of_task_id,
        admission_key: spec.admission_key,
        allowed_runtime_ids: admission_allowed_runtime_ids!(revision),
        max_run_attempts:
          policy_integer(
            revision.execution_policy,
            "max_run_attempts_per_task",
            @default_max_run_attempts
          ),
        requested_session_id: spec.requested_session_id,
        handoff_source_run_id: spec.handoff_source_run_id
      })
      |> Changeset.force_change(:request_hash_version, request_hash_version)
      |> stamp_insert(now(opts))
      |> Repo.insert!()

    %GoalBudgetReservation{}
    |> GoalBudgetReservation.changeset(%{
      goal_id: goal.id,
      goal_revision: goal.current_revision,
      task_id: task.id,
      admission_key: spec.admission_key,
      reserved_microusd: spec.reservation_amount,
      state: "held"
    })
    |> stamp_insert(now(opts))
    |> Repo.insert!()

    task
  end

  defp manual_external_observation_payload!(goal, item, _payload) do
    case Repo.one(
           from(wait in GoalExternalWait,
             where:
               wait.goal_id == ^goal.id and wait.goal_revision == ^goal.current_revision and
                 wait.work_item_id == ^item.id and
                 wait.state in ^(GoalExternalWait.active_states() ++ ["unsupported"]),
             lock: "FOR UPDATE"
           )
         ) do
      nil -> rollback(:external_wait_required)
      %GoalExternalWait{} -> rollback(:unsupported_external_check)
    end
  end

  defp reject_caller_derived_admission_fields!(payload) do
    if Enum.any?(
         ["subject", "limits", "reserved_microusd", "admission_key"],
         &map_has_key?(payload, &1)
       ) do
      rollback(:invalid_request)
    end
  end

  defp manual_admission_subject!(goal, item, opts) do
    case Candidates.automatic_baseline_subject(goal, item) do
      {:ok, subject, _source_identity} ->
        subject

      :none ->
        manual_predecessor_subject!(goal, item, opts)
    end
  end

  defp manual_predecessor_subject!(goal, item, opts) do
    from(task in Task,
      where:
        task.goal_id == ^goal.id and task.goal_revision == ^goal.current_revision and
          task.work_item_id == ^item.id and task.purpose == "implement" and
          task.state == "completed" and task.current_generation > 0,
      order_by: [desc: task.inserted_at, desc: task.id]
    )
    |> Repo.all()
    |> Enum.find_value(fn task ->
      case Candidates.automatic_progress_subject(goal, item, task, opts) do
        {:ok, subject, _source_identity} -> subject
        :none -> nil
      end
    end)
    |> case do
      nil -> rollback(:baseline_subject_required)
      subject -> subject
    end
  end

  defp ensure_task_policy!(goal, item, purpose, model_profile, payload) do
    revision = current_revision!(goal)
    profiles = allowed_values(revision.execution_policy, "allowed_model_profiles")
    if profiles != [] and model_profile not in profiles, do: rollback(:model_not_allowed)

    if purpose != "validate" and optional_uuid!(payload, :validation_of_task_id),
      do: rollback(:invalid_request)

    if purpose == "validate" do
      producer_id = optional_uuid!(payload, :validation_of_task_id) || rollback(:invalid_request)
      producer = lock_task!(producer_id)

      if !(producer.goal_id == goal.id and producer.work_item_id == item.id and
             producer.goal_revision == goal.current_revision and
             producer.state == "completed" and producer.purpose != "validate") do
        rollback(:invalid_validation)
      end
    end
  end

  defp admission_validation_bindings!(acceptance_contract, execution_policy, purpose, opts) do
    registry_opts =
      case Keyword.fetch(opts, :validation_profiles) do
        {:ok, profiles} -> [profiles: profiles]
        :error -> []
      end

    case ValidationProfiles.bindings_for_acceptance(acceptance_contract, registry_opts) do
      {:ok, bindings} ->
        policy_runtime_ids = allowed_values(execution_policy, "allowed_runtime_ids")

        bindings
        |> Enum.map(fn binding ->
          runtime_ids = binding["allowed_runtime_ids"]

          effective_runtime_ids =
            if policy_runtime_ids == [] do
              runtime_ids
            else
              Enum.filter(runtime_ids, &(&1 in policy_runtime_ids))
            end

          if effective_runtime_ids == [], do: rollback(:validation_runtime_not_allowed)
          %{binding | "allowed_runtime_ids" => effective_runtime_ids}
        end)
        |> constrain_validation_runtime_intersection!(purpose)

      {:error, reason} ->
        rollback({:invalid_validation_profile, reason})
    end
  end

  defp constrain_validation_runtime_intersection!(bindings, purpose) when purpose != "validate", do: bindings

  defp constrain_validation_runtime_intersection!([], "validate"), do: []

  defp constrain_validation_runtime_intersection!([first | rest] = bindings, "validate") do
    common_runtime_ids =
      Enum.filter(first["allowed_runtime_ids"], fn runtime_id ->
        Enum.all?(rest, &(runtime_id in &1["allowed_runtime_ids"]))
      end)

    if common_runtime_ids == [], do: rollback(:validation_runtime_not_allowed)

    Enum.map(bindings, &%{&1 | "allowed_runtime_ids" => common_runtime_ids})
  end

  defp candidate_subject_from_result!(run, opts, error) do
    task_result = value(run.result || %{}, "task_result")

    if !is_map(task_result), do: rollback(error)

    case validate_contract(:task_result, task_result, opts) do
      :ok -> :ok
      {:error, _reason} -> rollback(error)
    end

    subject = parse_subject!(value(task_result, "subject"))
    subject_hash = RequestHash.canonical(subject)
    result_id = required_uuid!(task_result, :result_id)

    if !(value(task_result, "kind") == "candidate_completion" and
           value(task_result, "subject_hash") == ContextAssembly.context_digest(subject_hash)),
       do: rollback(error)

    {subject, subject_hash, result_id}
  end

  defp ensure_subject_resource!(subject, item, error) do
    if value(subject, "resource_id") != item.repository_resource_id, do: rollback(error)
  end

  defp admission_allowed_runtime_ids!(revision) do
    case value(revision.execution_policy || %{}, "allowed_runtime_ids") do
      runtime_ids when is_list(runtime_ids) ->
        if length(runtime_ids) <= 256 and
             length(runtime_ids) == length(Enum.uniq(runtime_ids)) and
             Enum.all?(runtime_ids, &valid_uuid?/1),
           do: runtime_ids,
           else: rollback(:invalid_request)

      _ ->
        rollback(:invalid_request)
    end
  end

  defp admission_subject!(goal, item, "validate", payload, opts) do
    if Map.has_key?(payload, :subject) or Map.has_key?(payload, "subject"),
      do: rollback(:invalid_validation)

    producer_id = optional_uuid!(payload, :validation_of_task_id) || rollback(:invalid_request)
    producer = lock_task!(producer_id)

    if !(producer.goal_id == goal.id and producer.work_item_id == item.id and
           producer.goal_revision == goal.current_revision and producer.state == "completed" and
           producer.current_generation > 0),
       do: rollback(:invalid_validation)

    run =
      Repo.one(
        from(run in Run,
          where:
            run.task_id == ^producer.id and run.generation == ^producer.current_generation and
              run.state == "completed",
          lock: "FOR UPDATE"
        )
      ) || rollback(:invalid_validation)

    {subject, _subject_hash, _result_id} =
      candidate_subject_from_result!(run, opts, :invalid_validation)

    ensure_subject_resource!(subject, item, :invalid_validation)
    subject
  end

  defp admission_subject!(_goal, item, _purpose, payload, _opts) do
    subject = required_map!(payload, :subject)

    case parse_subject(subject) do
      {:ok, %{"resource_id" => resource_id} = parsed}
      when resource_id == item.repository_resource_id ->
        parsed

      _ ->
        rollback(:invalid_subject)
    end
  end

  defp admission_next_action(payload, purpose, model_profile) do
    case value(payload, :next_action) do
      action when is_map(action) ->
        action

      nil ->
        %{
          "kind" => "replan",
          "reason" => "Execute the admitted #{purpose} task with model profile #{model_profile}."
        }

      _ ->
        rollback(:invalid_request)
    end
  end
end
