defmodule SymmetryControl.Goals.ReadModel.Completion do
  @moduledoc false

  alias SymmetryControl.Goals.ContractValidation
  alias SymmetryControl.Goals.ReadModel.Support
  alias SymmetryControl.RequestHash

  def completion_projection(projection) do
    required_items =
      Enum.filter(projection.current_work_items, &Support.map_value(&1, :required, true))

    accepted_required =
      Enum.count(required_items, &Map.has_key?(projection.accepted, Support.map_value(&1, :id)))

    # Unfiltered on purpose: any nonterminal task of any revision must keep
    # `no_nonterminal_tasks?` false.
    nonterminal_tasks =
      Enum.filter(
        projection.tasks,
        &(Support.map_value(&1, :state) in Support.nonterminal_task_states())
      )

    final_acceptance_ready? = final_acceptance_ready?(projection)
    revision_number = Support.map_value(projection.revision, :revision)

    %{
      current_revision?: projection.current_revision == revision_number,
      required_items: length(required_items),
      accepted_required_items: accepted_required,
      all_required_accepted?: accepted_required == length(required_items),
      no_open_decisions?:
        not Enum.any?(
          projection.decisions,
          &(Support.map_value(&1, :goal_revision) == projection.current_revision and
              Support.map_value(&1, :state) == "open")
        ),
      no_nonterminal_tasks?: nonterminal_tasks == [],
      # Blockers remain visible, but optional rejected/unsupported work and
      # budget history must not hide an action that the authoritative
      # completion predicate would accept.
      ready?:
        Support.map_value(projection.goal, :state) in ["active", "paused"] and
          accepted_required == length(required_items) and
          not Enum.any?(
            projection.decisions,
            &(Support.map_value(&1, :goal_revision) == projection.current_revision and
                Support.map_value(&1, :state) == "open")
          ) and
          nonterminal_tasks == [] and
          final_acceptance_ready?,
      accepted_outcomes: map_size(projection.accepted),
      rejected_outcomes:
        Enum.count(
          projection.current_outcomes,
          &(Support.map_value(&1, :goal_revision) == projection.current_revision and
              Support.map_value(&1, :disposition) == "rejected")
        )
    }
  end

  def allowed_actions("draft", projection, _completion) do
    actions = ["amend", "cancel"]

    cond do
      projection.current_work_items != [] ->
        ["activate" | actions]

      not pending_planning_task?(projection) and
          not plan_decision_pending_acceptance?(projection) ->
        ["request_plan" | actions]

      true ->
        actions
    end
  end

  def allowed_actions("active", _projection, completion), do: maybe_achieve(["pause", "amend", "cancel"], completion)

  def allowed_actions("paused", _projection, completion), do: maybe_achieve(["resume", "amend", "cancel"], completion)

  def allowed_actions(_state, _projection, _completion), do: []

  def final_acceptance_readiness_blocker(projection) do
    if final_acceptance_ready?(projection) do
      nil
    else
      completion_readiness_blocker(projection)
    end
  end

  def integration_outcome_required_blocker(projection) do
    integration_item_ids = effective_integration_item_ids(projection.current_work_items)

    if completion_readiness_gate?(projection, projection.current_tasks) and
         accepted_integration_outcomes(projection) == [] do
      %{
        reason: "integration_outcome_required",
        count: max(length(integration_item_ids), 1),
        ids: integration_item_ids,
        details:
          integration_outcome_required_details(
            projection.current_work_items,
            integration_item_ids
          )
      }
    end
  end

  def accepted_integration_outcomes(projection) do
    projection.current_work_items
    |> effective_integration_item_ids()
    |> Enum.flat_map(fn work_item_id ->
      case Map.get(projection.accepted, work_item_id) do
        outcome when is_map(outcome) ->
          [
            %{
              work_item_id: work_item_id,
              subject_hash: Support.map_value(outcome, :subject_hash)
            }
          ]

        _ ->
          []
      end
    end)
  end

  def integration_item_dependencies_satisfied?(projection, integration_work_item_id) do
    relevant_ids = completion_relevant_item_ids(projection, integration_work_item_id)
    dependencies_satisfied?(projection, relevant_ids)
  end

  def completion_relevant_item_ids(projection, integration_work_item_id \\ nil) do
    root_ids =
      projection.current_work_items
      |> Enum.filter(&Support.map_value(&1, :required, true))
      |> MapSet.new(&Support.map_value(&1, :id))

    root_ids =
      if integration_work_item_id do
        MapSet.put(root_ids, integration_work_item_id)
      else
        root_ids
      end

    dependency_ids_by_item =
      Enum.group_by(
        projection.current_dependencies,
        &Support.map_value(&1, :work_item_id),
        &Support.map_value(&1, :depends_on_id)
      )

    dependency_closure(root_ids, dependency_ids_by_item)
  end

  defp completion_readiness_blocker(projection) do
    authority = final_acceptance_authority(projection.revision)
    candidates = completion_readiness_candidates(projection)

    candidates_with_unmet_predicates =
      Enum.map(candidates, fn candidate ->
        {candidate, unmet_required_goal_evidence_predicates(projection, candidate.subject_hash)}
      end)

    case authority do
      authority when authority in [:operator, :deterministic] ->
        candidates_with_unmet_predicates
        |> Enum.filter(fn {_candidate, unmet_predicates} -> unmet_predicates != [] end)
        |> required_predicates_unmet_blocker()

      :invalid ->
        nil
    end
  end

  defp completion_readiness_candidates(projection) do
    # Unfiltered like the readiness blocker (every loaded task), unlike the integration
    # blocker below, which gates on current-revision tasks only.
    if completion_readiness_gate?(projection, projection.tasks) do
      projection
      |> accepted_integration_outcomes()
      |> Enum.filter(fn candidate ->
        Support.valid_digest?(candidate.subject_hash) and
          integration_item_dependencies_satisfied?(projection, candidate.work_item_id)
      end)
    else
      []
    end
  end

  # An empty usable-integration set with stored markers means the revision's
  # stored designation contradicts the completion contract: that refusal is a
  # conflict, not a missing integration item.
  defp integration_outcome_required_details(work_items, [] = _integration_item_ids) do
    case marked_integration_item_ids(work_items) do
      [] ->
        [%{reason: "no_integration_work_item"}]

      conflicting_ids ->
        Enum.map(conflicting_ids, fn work_item_id ->
          %{work_item_id: work_item_id, reason: "conflicting_integration_designation"}
        end)
    end
  end

  defp integration_outcome_required_details(_work_items, integration_item_ids) do
    Enum.map(integration_item_ids, fn work_item_id ->
      %{work_item_id: work_item_id, reason: "accepted_outcome_required"}
    end)
  end

  defp completion_readiness_gate?(projection, tasks) do
    required_items =
      Enum.filter(projection.current_work_items, &Support.map_value(&1, :required, true))

    Support.map_value(projection.goal, :state) in ["active", "paused"] and
      Enum.all?(required_items, &Map.has_key?(projection.accepted, Support.map_value(&1, :id))) and
      not Enum.any?(
        tasks,
        &(Support.map_value(&1, :state) in Support.nonterminal_task_states())
      ) and
      not Enum.any?(
        projection.decisions,
        &(Support.map_value(&1, :goal_revision) == projection.current_revision and
            Support.map_value(&1, :state) == "open")
      )
  end

  defp required_predicates_unmet_blocker([]), do: nil

  defp required_predicates_unmet_blocker(candidates_with_unmet_predicates) do
    %{
      reason: "required_predicates_unmet",
      count: length(candidates_with_unmet_predicates),
      ids:
        Enum.map(candidates_with_unmet_predicates, fn {candidate, _} ->
          candidate.work_item_id
        end),
      details:
        Enum.map(candidates_with_unmet_predicates, fn {candidate, unmet_predicates} ->
          %{
            work_item_id: candidate.work_item_id,
            subject_hash: Support.digest(candidate.subject_hash),
            predicate_ids: Enum.map(unmet_predicates, &Support.value(&1, :id)),
            predicate_kinds: Enum.map(unmet_predicates, &Support.value(&1, :kind))
          }
        end)
    }
  end

  defp final_acceptance_ready?(projection) do
    case final_acceptance_authority(projection.revision) do
      authority when authority in [:operator, :deterministic] ->
        candidate_subjects =
          case authority do
            :operator ->
              rejected_subjects = MapSet.new(rejected_completion_subjects(projection))

              projection
              |> accepted_integration_outcomes()
              |> Enum.map(&Support.map_value(&1, :subject_hash))
              |> Enum.reject(&MapSet.member?(rejected_subjects, &1))

            :deterministic ->
              projection.accepted
              |> Map.values()
              |> Enum.map(&Support.map_value(&1, :subject_hash))
          end

        Enum.any?(candidate_subjects, fn subject_hash ->
          Support.valid_digest?(subject_hash) and
            integration_candidate_dependencies_satisfied?(projection, subject_hash) and
            required_goal_predicates_satisfied?(
              projection,
              Atom.to_string(authority),
              subject_hash
            )
        end)

      :invalid ->
        false
    end
  end

  defp final_acceptance_authority(revision) do
    case ContractValidation.final_acceptance_authority(
           Support.map_value(revision, :authority_policy, %{}),
           Support.map_value(revision, :execution_policy, %{}),
           Support.map_value(revision, :acceptance_contract, %{})
         ) do
      {:ok, authority} -> authority
      {:error, _reason} -> :invalid
    end
  end

  defp integration_candidate_dependencies_satisfied?(projection, subject_hash) when is_binary(subject_hash) do
    projection
    |> accepted_integration_outcomes()
    |> Enum.filter(&(&1.subject_hash == subject_hash))
    |> Enum.any?(&integration_item_dependencies_satisfied?(projection, &1.work_item_id))
  end

  defp dependencies_satisfied?(projection, relevant_ids) do
    Enum.all?(projection.current_dependencies, fn dependency ->
      not MapSet.member?(relevant_ids, Support.map_value(dependency, :work_item_id)) or
        Map.has_key?(projection.accepted, Support.map_value(dependency, :depends_on_id))
    end)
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

  # A resolved completion Decision that rejected the exact current
  # goal/revision/Subject keeps that Subject out of the operator acceptance
  # surface.
  defp rejected_completion_subjects(projection) do
    goal_id = Support.map_value(projection.goal, :id)

    projection.decisions
    |> Enum.filter(fn decision ->
      subject_hash = Support.map_value(decision, :subject_hash)

      Support.map_value(decision, :goal_revision) == projection.current_revision and
        Support.map_value(decision, :kind) == "completion" and
        is_nil(Support.map_value(decision, :work_item_id)) and
        Support.map_value(decision, :state) == "resolved" and
        Support.valid_digest?(subject_hash) and
        Support.value(Support.map_value(decision, :resolution, %{}), "option_id") == "reject" and
        Support.map_value(decision, :action_hash) ==
          ContractValidation.completion_action_hash(
            goal_id,
            projection.current_revision,
            subject_hash
          )
    end)
    |> Enum.map(&Support.map_value(&1, :subject_hash))
  end

  # The designation rule lives in ContractValidation.integration_designation/1.
  defp effective_integration_item_ids(work_items) do
    work_items
    |> Enum.map(fn item ->
      {Support.map_value(item, :id), Support.map_value(item, :required, true) == true,
       Support.map_value(item, :integration, false) == true}
    end)
    |> ContractValidation.integration_designation()
    |> case do
      {:derived, id} -> [id]
      {:conflict} -> []
      {:explicit, ids} -> ids
    end
  end

  defp marked_integration_item_ids(work_items) do
    work_items
    |> Enum.filter(&(Support.map_value(&1, :integration, false) == true))
    |> Enum.map(&Support.map_value(&1, :id))
  end

  defp required_goal_predicates_satisfied?(projection, final_acceptance, subject_hash) do
    acceptance_contract = Support.map_value(projection.revision, :acceptance_contract, %{})
    predicates = Support.value(acceptance_contract, :predicates, [])

    predicates != [] and
      unmet_required_goal_evidence_predicates(projection, subject_hash) == [] and
      Enum.all?(predicates, fn predicate ->
        case Support.value(predicate, :kind) do
          "operator_acceptance" -> final_acceptance == "operator"
          _ -> true
        end
      end)
  end

  defp unmet_required_goal_evidence_predicates(projection, subject_hash) do
    eligible_evidence = eligible_goal_evidence(projection)

    projection.revision
    |> Support.map_value(:acceptance_contract, %{})
    |> Support.value(:predicates, [])
    |> Enum.reject(fn predicate ->
      case Support.value(predicate, :kind) do
        "operator_acceptance" ->
          true

        kind when kind in ["check", "artifact", "review"] ->
          Enum.any?(eligible_evidence, fn row ->
            Support.map_value(row, :subject_hash) == subject_hash and
              Support.map_value(row, :verdict) == "passed" and
              Support.value(Support.map_value(row, :payload, %{}), "predicate_id") ==
                Support.value(predicate, :id) and
              goal_predicate_matches_evidence?(predicate, row)
          end)

        _ ->
          false
      end
    end)
  end

  defp eligible_goal_evidence(projection) do
    Enum.filter(projection.evidence, fn row ->
      run = Map.get(projection.runs_by_id, Support.map_value(row, :run_id))
      task = run && Map.get(projection.tasks_by_id, Support.map_value(run, :task_id))

      is_map(task) and Support.map_value(task, :purpose) == "validate" and
        Support.map_value(task, :goal_revision) == projection.current_revision and
        Support.map_value(task, :state) == "completed" and
        Support.map_value(run, :state) == "completed" and
        Support.map_value(run, :generation) == Support.map_value(task, :current_generation) and
        valid_subject_evidence?(row) and
        (Support.map_value(row, :kind) != "review" or
           Support.value(Support.map_value(row, :source_ref, %{}), "review_task_id") ==
             Support.map_value(task, :id))
    end)
  end

  defp valid_subject_evidence?(row) do
    subject_hash = Support.map_value(row, :subject_hash)
    expected_hash = Support.digest(subject_hash)
    payload = Support.map_value(row, :payload, %{})

    Support.valid_digest?(subject_hash) and is_map(Support.value(payload, "subject")) and
      RequestHash.canonical(Support.value(payload, "subject")) == subject_hash and
      Support.value(payload, "subject_hash") == expected_hash and
      Support.value(Support.map_value(row, :source_ref, %{}), "subject_hash") == expected_hash
  end

  defp goal_predicate_matches_evidence?(predicate, evidence) do
    source = Support.map_value(evidence, :source_ref, %{})
    payload = Support.map_value(evidence, :payload, %{})

    case Support.value(predicate, :kind) do
      "check" ->
        Support.map_value(evidence, :kind) == "check" and
          Support.value(source, "validator_profile") == Support.value(predicate, :validator_profile) and
          Support.map_value(evidence, :validator_profile) ==
            Support.value(predicate, :validator_profile)

      "artifact" ->
        subject = Support.value(payload, "subject")

        Support.map_value(evidence, :kind) == "artifact" and
          Support.value(source, "resource_id") == Support.value(predicate, :resource_id) and
          Support.value(source, "path") == Support.value(predicate, :path) and
          Support.value(source, "commit") == Support.value(payload, "commit") and
          Support.value(source, "resource_id") == Support.value(subject, "resource_id") and
          Support.value(source, "commit") == Support.value(subject, "commit") and
          Support.value(payload, "resource_id") == Support.value(predicate, :resource_id) and
          Support.value(payload, "path") == Support.value(predicate, :path)

      "review" ->
        Support.map_value(evidence, :kind) == "review" and
          Support.map_value(evidence, :validator_profile) ==
            Support.value(predicate, :reviewer_profile) and
          Support.value(payload, "verdict") == Support.map_value(evidence, :verdict)

      _ ->
        false
    end
  end

  defp pending_planning_task?(projection) do
    current_revision = projection.current_revision

    settled_task_ids =
      Enum.reduce(projection.task_settled_events, MapSet.new(), fn event, settled ->
        with "task_settled" <- Support.map_value(event, :kind),
             ^current_revision <- Support.map_value(event, :revision),
             {:ok, task_id} <-
               Support.matching_receipt_field(
                 Support.map_value(event, :payload),
                 Support.map_value(event, :response),
                 :task_id
               ),
             %{} = task <-
               Enum.find(projection.current_tasks, &(Support.map_value(&1, :id) == task_id)),
             true <- Support.planning_task?(task, current_revision) do
          MapSet.put(settled, task_id)
        else
          _ -> settled
        end
      end)

    Enum.any?(projection.current_tasks, fn task ->
      Support.planning_task?(task, current_revision) and
        (Support.map_value(task, :state) in Support.nonterminal_task_states() or
           not MapSet.member?(settled_task_ids, Support.map_value(task, :id)))
    end)
  end

  defp plan_decision_pending_acceptance?(projection) do
    Enum.any?(projection.decisions, fn decision ->
      Support.map_value(decision, :goal_revision) == projection.current_revision and
        Support.map_value(decision, :kind) == "plan" and
        (Support.map_value(decision, :state) == "open" or
           (Support.map_value(decision, :state) == "resolved" and
              Support.value(Support.map_value(decision, :resolution, %{}), :option_id) == "accept"))
    end)
  end

  defp maybe_achieve(actions, %{ready?: true}), do: ["achieve" | actions]
  defp maybe_achieve(actions, _completion), do: actions
end
