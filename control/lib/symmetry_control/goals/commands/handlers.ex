defmodule SymmetryControl.Goals.Commands.Handlers do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]
  import SymmetryControl.Goals.EventsReceipts, only: [response_for: 2]

  import SymmetryControl.Goals.Internal,
    only: [
      active_task_for_item?: 1,
      admission_enabled?: 1,
      current_revision!: 1,
      lock_decision!: 1,
      lock_repository_resource!: 1,
      lock_work_item!: 1,
      lock_work_items!: 1,
      now: 1,
      optional_uuid!: 2,
      parse_digest: 1,
      parse_subject!: 1,
      plan_action_hash: 2,
      required_list!: 2,
      required_map!: 2,
      required_safe_positive_integer: 2,
      required_string!: 2,
      required_uuid!: 2,
      rollback: 1,
      stamp_insert: 2,
      stamp_update: 2,
      unwrap!: 1,
      value: 2
    ]

  alias Ecto.Changeset
  alias SymmetryControl.Goals.Admission
  alias SymmetryControl.Goals.Budget
  alias SymmetryControl.Goals.Commands.Envelope
  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.Decisions
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.GoalDecision
  alias SymmetryControl.Goals.GoalRevision
  alias SymmetryControl.Goals.PlanContracts
  alias SymmetryControl.Goals.Recovery
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.WorkItem

  @task_purposes ["implement", "validate", "plan", "observe", "chat"]

  def apply_command!(goal, %{kind: "activate", payload: payload}, _actor_ref, _opts) do
    if goal.state != "draft" or value(payload, :approved_revision) != goal.current_revision,
      do: rollback(:invalid_transition)

    if !Repo.exists?(
         from(item in WorkItem,
           where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision
         )
       ),
       do: rollback(:admitted_work_required)

    transition_goal!(goal, "active")
  end

  def apply_command!(goal, %{kind: "pause", payload: payload}, _actor_ref, _opts) do
    require_reason!(payload)
    if goal.state != "active", do: rollback(:invalid_transition)
    transition_goal!(goal, "paused")
  end

  def apply_command!(goal, %{kind: "resume", payload: payload}, _actor_ref, _opts) do
    require_reason!(payload)

    if goal.state != "paused" or Decisions.unresolved_decisions?(goal.id, goal.current_revision),
      do: rollback(:invalid_transition)

    Recovery.ensure_amendment_controls_settled!(goal)
    Budget.ensure_resume_budget!(goal, current_revision!(goal))
    transition_goal!(goal, "active")
  end

  def apply_command!(goal, %{kind: "cancel", payload: payload}, _actor_ref, _opts) do
    require_reason!(payload)
    if goal.state not in ["draft", "active", "paused"], do: rollback(:invalid_transition)
    transition_goal!(goal, "cancelled")
  end

  def apply_command!(goal, %{kind: "amend", payload: payload}, actor_ref, opts) do
    if goal.state not in ["draft", "active", "paused"], do: rollback(:invalid_transition)

    reason = required_string!(payload, :reason)

    revision_contract =
      payload
      |> required_map!(:revision_contract)
      |> Map.put("reason", reason)

    case Envelope.valid_initial_revision(revision_contract, opts) do
      :ok -> :ok
      {:error, invalid_reason} -> rollback(invalid_reason)
    end

    next_revision = goal.current_revision + 1

    next_revision_attrs =
      Envelope.revision_attrs(
        goal.id,
        next_revision,
        Map.put(revision_contract, :reason, reason),
        actor_ref
      )

    case validate_contract(
           :goal_revision,
           Envelope.goal_revision_wire(next_revision_attrs, now(opts)),
           opts
         ) do
      :ok -> :ok
      {:error, validation_error} -> rollback({:invalid_contract, validation_error})
    end

    %GoalRevision{}
    |> GoalRevision.changeset(next_revision_attrs)
    |> stamp_insert(now(opts))
    |> Repo.insert!()

    Repo.update_all(
      from(decision in GoalDecision,
        where: decision.goal_id == ^goal.id and decision.state == "open"
      ),
      set: [state: "superseded", updated_at: now(opts)],
      inc: [lock_version: 1]
    )

    updated =
      goal
      |> Changeset.change(current_revision: next_revision, state: "paused")
      |> Changeset.optimistic_lock(:lock_version)
      |> stamp_update(now(opts))
      |> Repo.update!()

    {updated,
     response_for(updated, %{
       amendment: %{revision: next_revision, state: "paused", superseded_open_decisions: true}
     })}
  end

  # Planning is an explicit, operator-authorized Goal task. It intentionally
  # has no WorkItem: the proposal remains non-authoritative until the operator
  # resolves its resulting plan Decision and separately accepts that plan.
  def apply_command!(goal, %{kind: "request_plan", payload: payload, mutation_id: mutation_id}, _actor_ref, opts) do
    if !admission_enabled?(opts), do: rollback(:goal_admission_disabled)
    if goal.state != "draft", do: rollback(:invalid_transition)

    model_profile = required_string!(payload, :model_profile)
    repository_resource_id = required_uuid!(payload, :repository_resource_id)
    subject = payload |> required_map!(:subject) |> parse_subject!()
    resource = lock_repository_resource!(repository_resource_id)

    ensure_plan_resource_allowed!(goal, resource, repository_resource_id, subject)
    ensure_no_admitted_work_or_pending_plan!(goal)

    task =
      Admission.admit_plan_task!(
        goal,
        resource,
        model_profile,
        subject,
        payload,
        mutation_id,
        opts
      )

    {goal,
     response_for(goal, %{
       task: %{
         id: task.id,
         work_item_id: nil,
         purpose: task.purpose,
         state: task.state
       }
     })}
  end

  def apply_command!(goal, %{kind: "accept_plan", payload: payload}, _actor_ref, opts) do
    if !admission_enabled?(opts), do: rollback(:goal_admission_disabled)
    if goal.state not in ["draft", "active", "paused"], do: rollback(:invalid_transition)

    proposal = required_map!(payload, :proposal)
    proposal_hash = required_digest!(payload, :proposal_hash)
    decision_id = required_uuid!(payload, :decision_id)

    if !PlanContracts.valid_plan_proposal?(proposal, goal, opts), do: rollback(:invalid_plan)
    if RequestHash.canonical(proposal) != proposal_hash, do: rollback(:invalid_request)

    decision = lock_decision!(decision_id)
    ensure_resolved_plan_decision!(goal, decision, proposal_hash)

    items = required_list!(proposal, :items)
    ensure_plan_items_admissible!(goal, items)

    inserted = Admission.admit_plan_items!(goal, items, opts)

    {goal,
     response_for(goal, %{
       plan: %{decision_id: decision.id, work_item_ids: Enum.map(inserted, & &1.id)}
     })}
  end

  def apply_command!(goal, %{kind: "request_decision", payload: payload}, actor_ref, opts) do
    if goal.state in ["achieved", "cancelled"], do: rollback(:invalid_transition)
    kind = required_string!(payload, :kind)
    work_item_id = optional_uuid!(payload, :work_item_id)
    subject_hash = optional_digest!(payload, :subject_hash)

    {work_item_id, subject_hash, action_hash, question} =
      Decisions.decision_request!(
        goal,
        kind,
        work_item_id,
        subject_hash,
        value(payload, :proposal),
        opts
      )

    decision_changeset =
      %GoalDecision{id: Ecto.UUID.generate()}
      |> GoalDecision.changeset(%{
        goal_id: goal.id,
        goal_revision: goal.current_revision,
        work_item_id: work_item_id,
        kind: kind,
        action_hash: action_hash,
        state: "open",
        question: question,
        options: Decisions.derived_decision_options(kind),
        subject_hash: subject_hash,
        actor_ref: actor_ref,
        expires_at: nil
      })
      |> stamp_insert(now(opts))

    Decisions.validate_decision_changeset!(decision_changeset, opts)
    decision = insert_decision!(decision_changeset)

    {goal,
     response_for(goal, %{
       decision: %{
         id: decision.id,
         state: decision.state,
         action_hash: ContextAssembly.context_digest(action_hash)
       }
     })}
  end

  def apply_command!(goal, %{kind: "resolve_decision", payload: payload}, actor_ref, opts) do
    if goal.state in ["achieved", "cancelled"], do: rollback(:invalid_transition)
    decision_id = required_uuid!(payload, :decision_id)
    expected_version = required_safe_positive_integer!(payload, :expected_decision_version)
    option_id = required_string!(payload, :option_id)
    decision = lock_decision!(decision_id)

    if !(decision.goal_id == goal.id and decision.goal_revision == goal.current_revision and
           decision.state == "open" and decision.lock_version == expected_version and
           Decisions.decision_option?(decision, option_id)) do
      rollback(:invalid_decision)
    end

    if decision.expires_at && DateTime.before?(decision.expires_at, now(opts)),
      do: rollback(:decision_expired)

    resolution = %{
      "option_id" => option_id,
      "comment" => optional_string_strict!(payload, :comment),
      "actor_ref" => actor_ref,
      "resolved_at" => DateTime.to_iso8601(now(opts))
    }

    decision_changeset =
      decision
      |> GoalDecision.resolve_changeset(%{state: "resolved", resolution: resolution})
      |> stamp_update(now(opts))

    Decisions.validate_decision_changeset!(decision_changeset, opts)
    decision = Repo.update!(decision_changeset)

    {goal,
     response_for(goal, %{
       decision: %{id: decision.id, state: decision.state, version: decision.lock_version}
     })}
  end

  def apply_command!(goal, %{kind: "admit_task", payload: payload, mutation_id: mutation_id}, _actor_ref, opts) do
    if !admission_enabled?(opts), do: rollback(:goal_admission_disabled)
    if goal.state != "active", do: rollback(:invalid_transition)
    work_item_id = required_uuid!(payload, :work_item_id)
    purpose = required_string!(payload, :purpose)
    model_profile = required_string!(payload, :model_profile)
    if purpose not in @task_purposes, do: rollback(:invalid_request)

    item = lock_work_item!(work_item_id)
    Admission.ensure_admissible_item!(goal, item)
    Admission.ensure_unaccepted_item!(goal, item)

    server_payload =
      Admission.manual_admission_payload!(goal, item, purpose, payload, mutation_id, opts)

    task =
      Admission.admit_authorized_task!(goal, item, purpose, model_profile, server_payload, opts)

    {goal,
     response_for(goal, %{
       task: %{id: task.id, work_item_id: item.id, purpose: task.purpose, state: task.state}
     })}
  end

  def apply_command!(goal, %{kind: kind, payload: payload}, _actor_ref, opts)
      when kind in ["add_dependency", "remove_dependency"] do
    if goal.state not in ["draft", "active", "paused"], do: rollback(:invalid_transition)
    work_item_id = required_uuid!(payload, :work_item_id)
    depends_on_id = required_uuid!(payload, :depends_on_id)
    decision_id = required_uuid!(payload, :decision_id)
    [item, dependency] = lock_work_items!([work_item_id, depends_on_id])
    Admission.ensure_admissible_item!(goal, item)
    Admission.ensure_admissible_item!(goal, dependency)
    if active_task_for_item?(item.id), do: rollback(:active_task)
    Decisions.ensure_resolved_scope_decision!(goal, item, decision_id, kind, dependency.id)
    mutate_dependency!(kind, goal, item, dependency, opts)

    {goal,
     response_for(goal, %{
       dependency: %{operation: kind, work_item_id: item.id, depends_on_id: dependency.id}
     })}
  end

  def apply_command!(goal, %{kind: "achieve", payload: payload}, _actor_ref, opts) do
    if goal.state not in ["active", "paused"], do: rollback(:invalid_transition)
    Admission.ensure_achievable!(goal, payload)
    transition_goal!(goal, "achieved", opts)
  end

  def apply_command!(_goal, _parsed, _actor_ref, _opts), do: rollback(:invalid_request)

  defp ensure_plan_resource_allowed!(goal, resource, repository_resource_id, subject) do
    allowed? =
      resource.project_id == goal.project_id and
        Admission.resource_allowed?(
          current_revision!(goal).execution_policy,
          repository_resource_id
        ) and subject["resource_id"] == repository_resource_id

    if !allowed?, do: rollback(:resource_not_allowed)
  end

  defp ensure_no_admitted_work_or_pending_plan!(goal) do
    if Repo.exists?(
         from(item in WorkItem,
           where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision
         )
       ) do
      rollback(:invalid_plan)
    end

    if Decisions.pending_plan_task?(goal) or Decisions.plan_decision_pending_acceptance?(goal),
      do: rollback(:plan_pending)
  end

  defp ensure_resolved_plan_decision!(goal, decision, proposal_hash) do
    valid? =
      decision.goal_id == goal.id and decision.goal_revision == goal.current_revision and
        decision.kind == "plan" and decision.state == "resolved" and
        is_nil(decision.work_item_id) and
        value(decision.resolution || %{}, "option_id") == "accept" and
        decision.action_hash == plan_action_hash(goal, proposal_hash)

    if !valid?, do: rollback(:invalid_decision)
  end

  defp ensure_plan_items_admissible!(goal, items) do
    if items == [] or
         Repo.exists?(
           from(item in WorkItem,
             where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision
           )
         ),
       do: rollback(:invalid_plan)
  end

  defp insert_decision!(decision_changeset) do
    case Repo.insert(decision_changeset) do
      {:ok, decision} ->
        decision

      {:error, changeset} ->
        if Keyword.has_key?(changeset.errors, :action_hash),
          do: rollback(:idempotency_conflict),
          else: rollback(:invalid_request)
    end
  end

  defp mutate_dependency!("add_dependency", goal, item, dependency, opts) do
    if Admission.creates_cycle?(goal.id, item.id, dependency.id),
      do: rollback(:dependency_cycle)

    %WorkDependency{}
    |> WorkDependency.changeset(%{
      goal_id: goal.id,
      work_item_id: item.id,
      depends_on_id: dependency.id
    })
    |> stamp_insert(now(opts))
    |> Repo.insert!()
  end

  defp mutate_dependency!("remove_dependency", goal, item, dependency, _opts) do
    # A dependency-backed baseline is part of the immutable admitted work
    # contract. Reject it before the deferred database trigger turns the
    # operator command into an untyped commit error.
    if item.baseline_dependency_id == dependency.id, do: rollback(:invalid_plan)

    Repo.delete_all(
      from(edge in WorkDependency,
        where:
          edge.goal_id == ^goal.id and edge.work_item_id == ^item.id and
            edge.depends_on_id == ^dependency.id
      )
    )
  end

  defp transition_goal!(goal, state, opts \\ []) do
    updated =
      goal
      |> Goal.transition_changeset(%{state: state, next_wake_at: nil})
      |> stamp_update(now(opts))
      |> Repo.update!()

    {updated, response_for(updated, %{transition: state})}
  end

  defp require_reason!(payload), do: required_string!(payload, :reason)

  defp required_safe_positive_integer!(map, key), do: map |> required_safe_positive_integer(key) |> unwrap!()

  defp required_digest!(map, key), do: map |> value(key) |> digest!()

  defp optional_digest!(map, key), do: map |> value(key) |> optional_digest!()

  defp optional_digest!(nil), do: nil
  defp optional_digest!(raw), do: digest!(raw)

  defp digest!(raw) when is_binary(raw) and byte_size(raw) == 32, do: raw
  defp digest!(raw) when is_binary(raw), do: raw |> parse_digest() |> unwrap!()
  defp digest!(_), do: rollback(:invalid_request)

  defp optional_string_strict!(map, key) do
    case value(map, key) do
      nil ->
        nil

      text when is_binary(text) ->
        if String.length(text) in 1..16_384, do: text, else: rollback(:invalid_request)

      _ ->
        rollback(:invalid_request)
    end
  end
end
