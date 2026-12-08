defmodule SymmetryControl.Goals.Admission.Completion do
  @moduledoc false

  import Ecto.Query

  import SymmetryControl.Goals.Internal,
    only: [
      current_revision!: 1,
      optional_uuid!: 2,
      parse_subject!: 1,
      required_list!: 2,
      required_map!: 2,
      required_string!: 2,
      rollback: 1,
      valid_uuid?: 1,
      value: 2,
      value: 3
    ]

  alias Ecto.Adapters.SQL
  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.ContractValidation
  alias SymmetryControl.Goals.Decisions
  alias SymmetryControl.Goals.GoalDecision
  alias SymmetryControl.Goals.RunEvidence
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Goals.WorkOutcome
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.WorkItem

  @doc false
  def ensure_dependencies_satisfied!(goal, item) do
    dependency_ids =
      Repo.all(
        from(edge in WorkDependency,
          where: edge.goal_id == ^goal.id and edge.work_item_id == ^item.id,
          select: edge.depends_on_id
        )
      )

    accepted_ids =
      from(outcome in WorkOutcome,
        where:
          outcome.goal_id == ^goal.id and outcome.goal_revision == ^goal.current_revision and
            outcome.disposition == "accepted" and outcome.work_item_id in ^dependency_ids,
        select: outcome.work_item_id
      )
      |> Repo.all()
      |> MapSet.new()

    if !Enum.all?(dependency_ids, &MapSet.member?(accepted_ids, &1)),
      do: rollback(:waiting_dependency)
  end

  @doc false
  def ensure_achievable!(goal, payload, nonterminal_task_states) do
    revision = current_revision!(goal)
    final_acceptance = ensure_goal_final_acceptance!(revision)
    subject = payload |> required_map!(:subject) |> parse_subject!()
    subject_hash = RequestHash.canonical(subject)
    evidence_ids = required_list!(payload, :evidence_ids)
    integration_work_item_id = optional_uuid!(payload, :integration_work_item_id)

    current_items =
      Repo.all(
        from(item in WorkItem,
          where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision,
          order_by: [asc: item.id],
          lock: "FOR UPDATE"
        )
      )

    required_items = Enum.filter(current_items, & &1.required)

    integration_item =
      resolve_integration_item!(current_items, required_items, integration_work_item_id)

    current_items
    |> completion_relevant_items(goal, required_items, integration_item)
    |> Enum.each(&ensure_dependencies_satisfied!(goal, &1))

    accepted_outcomes =
      from(outcome in WorkOutcome,
        where:
          outcome.goal_id == ^goal.id and outcome.goal_revision == ^goal.current_revision and
            outcome.disposition == "accepted",
        select: {outcome.work_item_id, outcome.subject_hash}
      )
      |> Repo.all()
      |> Map.new()

    if Enum.any?(required_items, &(not Map.has_key?(accepted_outcomes, &1.id))),
      do: rollback(:incomplete_work)

    if !integration_outcome?(goal, integration_item.id, subject, subject_hash),
      do: rollback(:integration_outcome_required)

    if Decisions.unresolved_decisions?(goal.id, goal.current_revision),
      do: rollback(:unresolved_decision)

    if Repo.exists?(
         from(task in Task,
           where: task.goal_id == ^goal.id and task.state in ^nonterminal_task_states
         )
       ),
       do: rollback(:nonterminal_task)

    decision_id = optional_uuid!(payload, :decision_id)
    evidence = goal_evidence_for!(goal, evidence_ids)
    ensure_evidence_subject!(evidence, subject, subject_hash)
    ensure_final_acceptance_authority!(goal, final_acceptance, decision_id, subject_hash)

    ensure_required_evidence!(revision.acceptance_contract, evidence, subject_hash)
  end

  @doc false
  def goal_predicate_matches_evidence?(predicate, evidence) do
    source = evidence.source_ref

    case value(predicate, "kind") do
      "check" ->
        evidence.kind == "check" and
          value(source, "validator_profile") == value(predicate, "validator_profile") and
          evidence.validator_profile == value(predicate, "validator_profile")

      "artifact" ->
        subject = value(evidence.payload, "subject")

        evidence.kind == "artifact" and
          value(source, "resource_id") == value(predicate, "resource_id") and
          value(source, "path") == value(predicate, "path") and
          value(source, "commit") == value(evidence.payload, "commit") and
          value(source, "resource_id") == value(subject, "resource_id") and
          value(source, "commit") == value(subject, "commit") and
          value(evidence.payload, "resource_id") == value(predicate, "resource_id") and
          value(evidence.payload, "path") == value(predicate, "path")

      "review" ->
        evidence.kind == "review" and
          evidence.validator_profile == value(predicate, "reviewer_profile") and
          value(evidence.payload, "verdict") == evidence.verdict

      _ ->
        false
    end
  end

  @doc false
  def creates_cycle?(goal_id, work_item_id, depends_on_id) do
    # Commands already hold the Goal row lock. Keep the traversal in PostgreSQL
    # so that check and insert observe the same serialized Goal mutation stream.
    result =
      SQL.query!(
        Repo,
        """
        WITH RECURSIVE reachable(id) AS (
          SELECT $1::uuid

          UNION

          SELECT dependency.depends_on_id
          FROM work_dependencies AS dependency
          INNER JOIN reachable ON dependency.work_item_id = reachable.id
          WHERE dependency.goal_id = $2::uuid
        )
        SELECT EXISTS (SELECT 1 FROM reachable WHERE id = $3::uuid)
        """,
        Enum.map([depends_on_id, goal_id, work_item_id], &Ecto.UUID.dump!/1)
      )

    match?(%{rows: [[true]]}, result)
  end

  # The designation rule lives in ContractValidation.integration_designation/1.
  defp resolve_integration_item!(current_items, required_items, integration_work_item_id) do
    case required_items do
      [required_item] ->
        designation =
          current_items
          |> Enum.map(fn item ->
            {item.id, item.id == required_item.id, item.integration == true}
          end)
          |> ContractValidation.integration_designation()

        case designation do
          {:conflict} ->
            rollback(:invalid_plan)

          _designation ->
            case integration_work_item_id do
              nil -> required_item
              id when id == required_item.id -> required_item
              _other -> rollback(:integration_outcome_required)
            end
        end

      _other_count ->
        id = integration_work_item_id || rollback(:invalid_request)

        Enum.find(current_items, &(&1.id == id and &1.integration)) ||
          rollback(:integration_outcome_required)
    end
  end

  defp completion_relevant_items(current_items, goal, required_items, integration_item) do
    item_ids = Enum.map(current_items, & &1.id)

    dependency_ids_by_item =
      from(edge in WorkDependency,
        where: edge.goal_id == ^goal.id and edge.work_item_id in ^item_ids,
        select: {edge.work_item_id, edge.depends_on_id}
      )
      |> Repo.all()
      |> Enum.group_by(&elem(&1, 0), &elem(&1, 1))

    root_ids = MapSet.new(Enum.map(required_items, & &1.id) ++ [integration_item.id])
    relevant_ids = dependency_closure(root_ids, dependency_ids_by_item)

    Enum.filter(current_items, &MapSet.member?(relevant_ids, &1.id))
  end

  defp dependency_closure(ids, dependency_ids_by_item) do
    next_ids =
      ids
      |> Enum.flat_map(&Map.get(dependency_ids_by_item, &1, []))
      |> MapSet.new()
      |> MapSet.difference(ids)

    if MapSet.size(next_ids) == 0 do
      ids
    else
      dependency_closure(MapSet.union(ids, next_ids), dependency_ids_by_item)
    end
  end

  defp integration_outcome?(goal, work_item_id, subject, subject_hash) do
    Repo.exists?(
      from(outcome in WorkOutcome,
        where:
          outcome.goal_id == ^goal.id and outcome.goal_revision == ^goal.current_revision and
            outcome.work_item_id == ^work_item_id and outcome.disposition == "accepted" and
            outcome.subject_hash == ^subject_hash and outcome.candidate_subject == ^subject,
        lock: "FOR UPDATE"
      )
    )
  end

  defp ensure_evidence_subject!(evidence, subject, subject_hash) do
    expected_hash = ContextAssembly.context_digest(subject_hash)

    if !Enum.all?(evidence, fn row ->
         row.subject_hash == subject_hash and value(row.payload, "subject") == subject and
           value(row.payload, "subject_hash") == expected_hash and
           value(row.source_ref, "subject_hash") == expected_hash
       end),
       do: rollback(:missing_evidence)
  end

  defp goal_evidence_for!(goal, evidence_ids) do
    if !Enum.all?(evidence_ids, &valid_uuid?(&1)), do: rollback(:invalid_request)

    rows =
      Repo.all(
        from(evidence in RunEvidence,
          join: run in Run,
          on: run.id == evidence.run_id,
          join: task in Task,
          on: task.id == run.task_id,
          where:
            evidence.id in ^evidence_ids and task.goal_id == ^goal.id and
              task.goal_revision == ^goal.current_revision and task.purpose == "validate" and
              task.state == "completed" and
              run.generation == task.current_generation and run.state == "completed" and
              (evidence.kind != "review" or
                 fragment("? ->> 'review_task_id' = ?::text", evidence.source_ref, task.id)),
          lock: "FOR UPDATE"
        )
      )

    if length(rows) != length(Enum.uniq(evidence_ids)), do: rollback(:missing_evidence)
    rows
  end

  defp ensure_required_evidence!(contract, evidence, subject_hash) do
    predicates = value(contract || %{}, "predicates", [])
    if predicates == [], do: rollback(:missing_evidence)

    Enum.each(predicates, fn predicate ->
      predicate_id = required_string!(predicate, :id)
      kind = required_string!(predicate, :kind)

      case kind do
        "operator_acceptance" ->
          # Enforced by the preceding ensure_final_acceptance_authority!/4 call.
          :ok

        _ ->
          found =
            Enum.any?(evidence, fn row ->
              row.subject_hash == subject_hash and row.verdict == "passed" and
                value(row.payload, "predicate_id") == predicate_id and
                goal_predicate_matches_evidence?(predicate, row)
            end)

          if !found, do: rollback(:missing_evidence)
      end
    end)
  end

  defp ensure_goal_final_acceptance!(revision) do
    case ContractValidation.final_acceptance_authority(
           revision.authority_policy || %{},
           revision.execution_policy || %{},
           revision.acceptance_contract || %{}
         ) do
      {:ok, authority} -> authority
      {:error, _reason} -> rollback(:invalid_contract)
    end
  end

  # The authenticated operator command is itself the Goal-level acceptance act,
  # so no separate completion Decision has to be raised and resolved first. A
  # supplied completion Decision is still validated exactly, and a Subject this
  # revision already rejected stays rejected.
  defp ensure_final_acceptance_authority!(goal, :operator, decision_id, subject_hash) do
    case decision_id do
      nil ->
        ensure_completion_subject_not_rejected!(goal, subject_hash)

      decision_id ->
        Decisions.ensure_resolved_completion_decision!(goal, decision_id, subject_hash)
    end
  end

  defp ensure_final_acceptance_authority!(_goal, :deterministic, _decision_id, _subject_hash), do: :ok

  defp ensure_completion_subject_not_rejected!(goal, subject_hash) do
    expected_action_hash =
      ContractValidation.completion_action_hash(goal.id, goal.current_revision, subject_hash)

    decision =
      Repo.one(
        from(decision in GoalDecision,
          where:
            decision.goal_id == ^goal.id and decision.goal_revision == ^goal.current_revision and
              decision.state == "resolved" and decision.kind == "completion" and
              is_nil(decision.work_item_id) and decision.subject_hash == ^subject_hash and
              decision.action_hash == ^expected_action_hash,
          lock: "FOR UPDATE"
        )
      )

    if decision && value(decision.resolution || %{}, "option_id") == "reject",
      do: rollback(:invalid_decision)
  end
end
