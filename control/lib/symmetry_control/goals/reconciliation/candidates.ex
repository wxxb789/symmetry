defmodule SymmetryControl.Goals.Reconciliation.Candidates do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      active_task_for_item?: 1,
      allowed_values: 2,
      current_revision!: 1,
      is_short_identifier?: 1,
      lock_external_wait!: 1,
      lock_task!: 1,
      lock_work_item!: 1,
      mutation_id: 2,
      parse_subject: 1,
      required_uuid: 2,
      value: 2
    ]

  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.GoalExternalWait
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Goals.WorkOutcome
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.WorkItem

  @automatic_terminal_settlements [
    "failed",
    "replan_required",
    "no_verified_progress",
    "validation_failed",
    "invalid_task_result",
    "missing_result"
  ]

  @doc false
  def automatic_next_admission(goal, opts) do
    revision = current_revision!(goal)

    goal
    |> automatic_admission_candidates(opts)
    |> Enum.find_value(:none, fn {item, purpose, model_profile, payload, source_identity} ->
      if automatic_action_allowed?(revision, purpose) and
           not automatic_candidate_blocked?(goal, item, purpose, source_identity) do
        {:admit, item, purpose, model_profile, payload, source_identity}
      end
    end)
  end

  @doc false
  def automatic_policy_blocked_candidate(goal, opts) do
    revision = current_revision!(goal)

    Enum.find(
      automatic_admission_candidates(goal, opts),
      fn {item, purpose, _profile, _payload, source_identity} ->
        not automatic_action_allowed?(revision, purpose) and
          not automatic_candidate_blocked?(goal, item, purpose, source_identity)
      end
    )
  end

  @doc false
  def automatic_admission_candidates(goal, opts) do
    goal
    |> automatic_candidates(opts)
    |> Enum.flat_map(fn candidate ->
      case automatic_admission_payload(goal, candidate, opts) do
        {:ok, item, purpose, model_profile, payload, source_identity} ->
          if not accepted_work_item?(goal, item.id) and
               automatic_dependencies_satisfied?(goal, item) and
               not automatic_source_consumed?(goal, item, purpose, source_identity) do
            [{item, purpose, model_profile, payload, source_identity}]
          else
            []
          end

        :none ->
          []
      end
    end)
  end

  @doc false
  def automatic_progress_subject(goal, item, source_task, opts) do
    with %Run{} = run <-
           Repo.one(
             from(run in Run,
               where:
                 run.task_id == ^source_task.id and
                   run.generation == ^source_task.current_generation,
               lock: "FOR UPDATE"
             )
           ),
         true <- run.state == "completed",
         true <- settled_as?(goal, source_task, "progress"),
         task_result when is_map(task_result) <- value(run.result || %{}, "task_result"),
         :ok <- validate_contract(:task_result, task_result, opts),
         {:ok, subject} <- parse_subject(value(task_result, "subject")),
         {:ok, result_id} <- required_uuid(task_result, :result_id),
         subject_hash = RequestHash.canonical(subject),
         true <- value(task_result, "kind") == "progress",
         true <-
           value(task_result, "subject_hash") == ContextAssembly.context_digest(subject_hash),
         true <- value(subject, "resource_id") == item.repository_resource_id do
      {:ok, subject,
       "progress:" <>
         source_task.id <>
         ":" <> run.id <> ":" <> Integer.to_string(run.generation) <> ":" <> result_id}
    else
      _ -> :none
    end
  end

  @doc false
  def automatic_baseline_subject(goal, item) do
    case item.baseline_subject do
      subject when is_map(subject) ->
        with {:ok, parsed} <- parse_subject(subject),
             true <- value(parsed, "resource_id") == item.repository_resource_id do
          {:ok, parsed, baseline_subject_identity(parsed)}
        else
          _ -> :none
        end

      nil when is_binary(item.baseline_dependency_id) ->
        outcome =
          Repo.one(
            from(outcome in WorkOutcome,
              join: edge in WorkDependency,
              on:
                edge.goal_id == outcome.goal_id and
                  edge.work_item_id == ^item.id and
                  edge.depends_on_id == outcome.work_item_id,
              where:
                outcome.goal_id == ^goal.id and
                  outcome.goal_revision == ^goal.current_revision and
                  outcome.work_item_id == ^item.baseline_dependency_id and
                  outcome.disposition == "accepted",
              order_by: [desc: outcome.inserted_at, desc: outcome.id]
            )
          )

        with %WorkOutcome{candidate_subject: candidate_subject} <- outcome,
             {:ok, parsed} <- parse_subject(candidate_subject),
             true <- value(parsed, "resource_id") == item.repository_resource_id do
          {:ok, parsed, "baseline:dependency:" <> item.baseline_dependency_id <> ":" <> outcome.id}
        else
          _ -> :none
        end

      _ ->
        :none
    end
  end

  @doc false
  def accepted_work_item?(goal, work_item_id) do
    Repo.exists?(
      from(outcome in WorkOutcome,
        where:
          outcome.goal_id == ^goal.id and outcome.goal_revision == ^goal.current_revision and
            outcome.work_item_id == ^work_item_id and outcome.disposition == "accepted"
      )
    )
  end

  @doc false
  def automatic_pending_work?(goal) do
    Enum.any?(current_work_items(goal), &(not accepted_work_item?(goal, &1.id)))
  end

  @doc false
  def automatic_recoverable_pending_work?(goal) do
    Enum.any?(current_work_items(goal), fn item ->
      not accepted_work_item?(goal, item.id) and not automatic_fixed_blocked_item?(goal, item)
    end)
  end

  @doc false
  def automatic_candidate_identity(item, purpose, source_identity) do
    item.id <> ":" <> purpose <> ":" <> source_identity
  end

  @doc false
  def automatic_admission_mutation_id(goal, item, purpose, source_identity) do
    mutation_id("automatic-admission", [
      goal.id,
      Integer.to_string(goal.current_revision),
      item.id,
      purpose,
      source_identity
    ])
  end

  # The candidate task/result is a durable source identity. Neither time nor an
  # event sequence participates in this choice, so a repeated wake selects the
  # same admission until its transaction commits.
  defp automatic_candidates(goal, opts) do
    automatic_validation_candidates(goal) ++
      automatic_external_wait_candidates(goal, opts) ++
      automatic_repair_candidates(goal) ++
      automatic_baseline_candidates(goal) ++ automatic_progress_candidates(goal)
  end

  defp automatic_validation_candidates(goal) do
    goal
    |> current_work_items()
    |> Enum.flat_map(fn item ->
      if active_task_for_item?(item.id) do
        []
      else
        from(task in Task,
          where:
            task.goal_id == ^goal.id and task.goal_revision == ^goal.current_revision and
              task.work_item_id == ^item.id and task.purpose != "validate" and
              task.state == "completed" and task.current_generation > 0,
          order_by: [asc: task.inserted_at, asc: task.id]
        )
        |> Repo.all()
        |> Enum.flat_map(fn task ->
          if awaiting_validation_settlement?(goal, task) and
               not Repo.exists?(
                 from(validation in Task,
                   where:
                     validation.goal_id == ^goal.id and
                       validation.validation_of_task_id == ^task.id
                 )
               ) do
            [{:validate, item.id, task.id}]
          else
            []
          end
        end)
      end
    end)
  end

  # An external wait becomes schedulable only with a server-owned Integration
  # checker and exact Subject-bound receipt contract.
  defp automatic_external_wait_candidates(_goal, _opts), do: []

  defp automatic_repair_candidates(goal) do
    automatic_settled_candidates(
      goal,
      dynamic([task], task.purpose != "validate"),
      "repair_required",
      :repair
    )
  end

  defp automatic_progress_candidates(goal) do
    automatic_settled_candidates(
      goal,
      dynamic([task], task.purpose in ["implement", "observe"]),
      "progress",
      :implement
    )
  end

  defp automatic_settled_candidates(goal, purpose_filter, settlement, candidate_tag) do
    goal
    |> current_work_items()
    |> Enum.flat_map(fn item ->
      if active_task_for_item?(item.id) or accepted_work_item?(goal, item.id) do
        []
      else
        from(task in Task,
          where:
            task.goal_id == ^goal.id and task.goal_revision == ^goal.current_revision and
              task.work_item_id == ^item.id and
              task.state == "completed" and task.current_generation > 0,
          where: ^purpose_filter,
          order_by: [desc: task.inserted_at, desc: task.id]
        )
        |> Repo.all()
        |> Enum.flat_map(fn task ->
          if settled_as?(goal, task, settlement),
            do: [{candidate_tag, item.id, task.id}],
            else: []
        end)
      end
    end)
  end

  defp automatic_baseline_candidates(goal) do
    goal
    |> current_work_items()
    |> Enum.filter(fn item ->
      baseline_source_present?(item) and
        not active_task_for_item?(item.id) and
        not current_revision_task?(goal, item.id) and
        not accepted_work_item?(goal, item.id)
    end)
    |> Enum.map(fn item -> {:implement, item.id, :baseline} end)
  end

  defp automatic_admission_payload(goal, {:validate, work_item_id, producer_id}, _opts) do
    item = lock_work_item!(work_item_id)
    producer = lock_task!(producer_id)
    model_profile = producer.agent_profile

    if is_short_identifier?(model_profile) do
      {:ok, item, "validate", model_profile,
       %{
         validation_of_task_id: producer.id,
         admission_key: automatic_admission_mutation_id(goal, item, "validate", producer.id)
       }, producer.id}
    else
      :none
    end
  end

  defp automatic_admission_payload(goal, {:observe, wait_id}, _opts) do
    wait = lock_external_wait!(wait_id)
    item = lock_work_item!(wait.work_item_id)
    source_task = lock_task!(wait.task_id)

    with true <- wait.goal_id == goal.id,
         true <- wait.goal_revision == goal.current_revision,
         true <- wait.state in GoalExternalWait.active_states(),
         true <- source_task.goal_id == goal.id,
         true <- source_task.goal_revision == goal.current_revision,
         true <- source_task.work_item_id == item.id,
         true <- is_short_identifier?(source_task.agent_profile) do
      source_identity = GoalExternalWait.external_wait_identity(wait)

      {:ok, item, "observe", source_task.agent_profile,
       %{
         subject: wait.subject,
         admission_key: automatic_admission_mutation_id(goal, item, "observe", source_identity),
         next_action: %{
           "kind" => "observe",
           "resource_id" => wait.resource_id,
           "external_ref" => wait.external_ref
         }
       }, source_identity}
    else
      _ -> :none
    end
  end

  defp automatic_admission_payload(goal, {:repair, work_item_id, source_task_id}, opts) do
    item = lock_work_item!(work_item_id)
    source_task = lock_task!(source_task_id)

    with true <- source_task.goal_id == goal.id,
         true <- source_task.goal_revision == goal.current_revision,
         true <- source_task.purpose != "validate",
         true <- source_task.state == "completed",
         true <- is_short_identifier?(source_task.agent_profile),
         {:ok, subject, result_id, action} <- automatic_repair_subject(source_task, item, opts) do
      source_identity = "repair:" <> source_task.id <> ":" <> result_id

      {:ok, item, "implement", source_task.agent_profile,
       %{
         subject: subject,
         admission_key: automatic_admission_mutation_id(goal, item, "implement", source_identity),
         next_action: action
       }, source_identity}
    else
      _ -> :none
    end
  end

  defp automatic_admission_payload(goal, {:implement, work_item_id, :baseline}, _opts) do
    item = lock_work_item!(work_item_id)
    model_profile = item.agent_profile

    with true <- is_short_identifier?(model_profile),
         {:ok, subject, source_identity} <- automatic_baseline_subject(goal, item) do
      {:ok, item, "implement", model_profile,
       %{
         subject: subject,
         admission_key: automatic_admission_mutation_id(goal, item, "implement", source_identity)
       }, source_identity}
    else
      _ -> :none
    end
  end

  defp automatic_admission_payload(goal, {:implement, work_item_id, source_task_id}, opts) do
    item = lock_work_item!(work_item_id)
    source_task = lock_task!(source_task_id)

    with true <- source_task.goal_id == goal.id,
         true <- source_task.goal_revision == goal.current_revision,
         true <- source_task.purpose in ["implement", "observe"],
         true <- source_task.state == "completed",
         true <- is_short_identifier?(source_task.agent_profile),
         {:ok, subject, source_identity} <-
           automatic_progress_subject(goal, item, source_task, opts) do
      {:ok, item, "implement", source_task.agent_profile,
       %{
         subject: subject,
         admission_key: automatic_admission_mutation_id(goal, item, "implement", source_identity)
       }, source_identity}
    else
      _ -> :none
    end
  end

  defp automatic_repair_subject(source_task, item, opts) do
    with %Run{} = run <-
           Repo.one(
             from(run in Run,
               where:
                 run.task_id == ^source_task.id and
                   run.generation == ^source_task.current_generation,
               lock: "FOR UPDATE"
             )
           ),
         true <- run.state == "completed",
         task_result when is_map(task_result) <- value(run.result || %{}, "task_result"),
         :ok <- validate_contract(:task_result, task_result, opts),
         "repair_required" <- value(task_result, "kind"),
         {:ok, result_id} <- required_uuid(task_result, :result_id),
         {:ok, subject} <- parse_subject(value(task_result, "subject")),
         true <- value(subject, "resource_id") == item.repository_resource_id,
         %{"kind" => "repair", "work_item_id" => work_item_id} = action <-
           value(task_result, "proposed_next_action"),
         true <- work_item_id == item.id do
      {:ok, subject, result_id, action}
    else
      _ -> :none
    end
  end

  defp baseline_subject_identity(subject) do
    "baseline:subject:" <>
      (subject
       |> RequestHash.canonical()
       |> Base.encode16(case: :lower))
  end

  defp baseline_source_present?(item) do
    is_map(item.baseline_subject) or is_binary(item.baseline_dependency_id)
  end

  defp current_revision_task?(goal, work_item_id) do
    Repo.exists?(
      from(task in Task,
        where:
          task.goal_id == ^goal.id and task.goal_revision == ^goal.current_revision and
            task.work_item_id == ^work_item_id
      )
    )
  end

  defp automatic_action_allowed?(revision, purpose) do
    purpose in allowed_values(revision.execution_policy, "allowed_actions")
  end

  defp automatic_source_consumed?(goal, item, purpose, source_identity) do
    admission_key = automatic_admission_mutation_id(goal, item, purpose, source_identity)

    Repo.exists?(
      from(task in Task,
        where: task.goal_id == ^goal.id and task.admission_key == ^admission_key
      )
    )
  end

  defp automatic_candidate_blocked?(goal, item, purpose, source_identity) do
    candidate_identity = automatic_candidate_identity(item, purpose, source_identity)

    Repo.exists?(
      from(event in GoalEvent,
        where:
          event.goal_id == ^goal.id and event.revision == ^goal.current_revision and
            event.kind == "automatic_admission_blocked" and
            fragment("? ->> 'candidate_identity' = ?", event.payload, ^candidate_identity)
      )
    )
  end

  defp automatic_fixed_blocked_item?(goal, item) do
    missing_baseline? =
      not current_revision_task?(goal, item.id) and not baseline_source_present?(item)

    unsupported_external_wait? =
      Repo.exists?(
        from(wait in GoalExternalWait,
          where:
            wait.goal_id == ^goal.id and wait.goal_revision == ^goal.current_revision and
              wait.work_item_id == ^item.id and wait.state == "unsupported"
        )
      )

    missing_baseline? or unsupported_external_wait? or
      automatic_terminal_settlement_without_candidate?(goal, item)
  end

  defp automatic_terminal_settlement_without_candidate?(goal, item) do
    task =
      Repo.one(
        from(task in Task,
          where:
            task.goal_id == ^goal.id and task.goal_revision == ^goal.current_revision and
              task.work_item_id == ^item.id and
              task.state in ^["completed", "failed", "cancelled"],
          order_by: [desc: task.inserted_at, desc: task.id],
          limit: 1
        )
      )

    task && Enum.any?(@automatic_terminal_settlements, &settled_as?(goal, task, &1))
  end

  defp automatic_dependencies_satisfied?(goal, item) do
    dependency_ids =
      Repo.all(
        from(edge in WorkDependency,
          where: edge.goal_id == ^goal.id and edge.work_item_id == ^item.id,
          select: edge.depends_on_id
        )
      )

    accepted_count =
      Repo.aggregate(
        from(outcome in WorkOutcome,
          where:
            outcome.goal_id == ^goal.id and outcome.goal_revision == ^goal.current_revision and
              outcome.disposition == "accepted" and outcome.work_item_id in ^dependency_ids
        ),
        :count
      )

    accepted_count == length(dependency_ids)
  end

  defp current_work_items(goal) do
    Repo.all(
      from(item in WorkItem,
        where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision,
        order_by: [asc: item.id]
      )
    )
  end

  defp awaiting_validation_settlement?(goal, task), do: settled_as?(goal, task, "awaiting_validation")

  defp settled_as?(goal, task, settlement) do
    case Repo.one(
           from(run in Run,
             where: run.task_id == ^task.id and run.generation == ^task.current_generation
           )
         ) do
      %Run{} = run ->
        Repo.exists?(
          from(event in GoalEvent,
            where:
              event.goal_id == ^goal.id and event.revision == ^goal.current_revision and
                event.kind == "task_settled" and
                fragment("? ->> 'task_id' = CAST(? AS text)", event.payload, ^task.id) and
                fragment("? ->> 'run_id' = CAST(? AS text)", event.payload, ^run.id) and
                fragment(
                  "? ->> 'generation' = CAST(? AS text)",
                  event.payload,
                  type(^run.generation, :integer)
                ) and
                fragment("? ->> 'settlement' = ?", event.response, ^settlement)
          )
        )

      nil ->
        false
    end
  end
end
