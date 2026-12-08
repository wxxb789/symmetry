defmodule SymmetryControl.Goals.Settlement.ResultEvaluation do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      normalize_map: 1,
      now: 1,
      only_known_keys?: 2,
      parse_subject: 1,
      plan_action_hash: 2,
      plan_task?: 1,
      required_string: 2,
      required_uuid: 2,
      rollback: 1,
      stamp_insert: 2,
      valid_uuid?: 1,
      value: 2
    ]

  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.Decisions
  alias SymmetryControl.Goals.GoalDecision
  alias SymmetryControl.Goals.PlanContracts
  alias SymmetryControl.Goals.RunEvidence
  alias SymmetryControl.Goals.ValidationOutcome
  alias SymmetryControl.Goals.WorkDependency
  alias SymmetryControl.Goals.WorkOutcome
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash
  alias SymmetryControl.Workspaces.WorkItem

  @terminal_semantic_failure_reasons [
    "auth",
    "quota",
    "rate_limit",
    "network",
    "unsupported_version",
    "resume_rejected",
    "handoff_unsupported",
    "context_overflow",
    "missing_result",
    "process_failure",
    "cancelled",
    "unknown_outcome",
    "lease_expired",
    "attempt_limit",
    "supervised_worker_lost"
  ]

  # A terminal Run is durable execution history. A completed validation candidate
  # may derive accepted or rejected work from its frozen Subject and persisted
  # evidence; other typed results remain immutable receipts only.
  def terminal_settlement!(goal, item, task, %Run{state: "completed"} = run, producer, producing_run, opts) do
    task_result = value(run.result || %{}, "task_result")

    if is_nil(task_result) do
      invalid_terminal_settlement("missing_result")
    else
      evaluate_completed_task_result!(
        goal,
        item,
        task,
        run,
        producer,
        producing_run,
        task_result,
        opts
      )
    end
  end

  def terminal_settlement!(_goal, _item, _task, %Run{state: "failed"} = run, _producer, _producing_run, opts),
    do: process_terminal_settlement("failed", failed_terminal_reason(run, opts))

  def terminal_settlement!(_goal, _item, _task, %Run{state: "cancelled"}, _producer, _producing_run, _opts),
    do: process_terminal_settlement("cancelled", "cancelled")

  def terminal_plan_settlement!(goal, task, %Run{state: "completed"} = run, opts) do
    task_result = value(run.result || %{}, "task_result")
    admitted_subject = value(task.input || %{}, "subject")

    with true <- is_map(task_result),
         :ok <- validate_contract(:task_result, task_result, opts),
         {:ok, result_id} <- required_uuid(task_result, :result_id),
         "plan_proposed" <- value(task_result, :kind),
         true <- task_result_matches_task?(task, "plan_proposed"),
         {:ok, subject} <- parse_subject(value(task_result, :subject)),
         true <- subject == admitted_subject,
         subject_hash = RequestHash.canonical(subject),
         digest = ContextAssembly.context_digest(subject_hash),
         true <- value(task_result, :subject_hash) == digest,
         {:ok, evidence_refs} <-
           verified_result_evidence_refs(run, subject, subject_hash, task_result),
         proposal when is_map(proposal) <- value(task_result, :proposal),
         proposal = PlanContracts.canonical_plan_proposal(proposal),
         true <-
           PlanContracts.valid_plan_proposal?(
             proposal,
             %{goal | current_revision: task.goal_revision},
             opts
           ) do
      decision_id =
        if plan_result_authorized?(goal, task) do
          create_plan_decision!(goal, proposal, opts).id
        end

      %{
        settlement: if(decision_id, do: "plan_proposed", else: "historical_result"),
        result_id: result_id,
        result_kind: "plan_proposed",
        reason: nil,
        blocker: nil,
        decision_id: decision_id,
        proposed_next_action: nil,
        subject_hash: digest,
        evidence_refs: evidence_refs,
        wake_at: nil
      }
    else
      _ -> invalid_terminal_settlement("invalid_task_result")
    end
  end

  def terminal_plan_settlement!(_goal, _task, %Run{state: "failed"} = run, opts),
    do: process_terminal_settlement("failed", failed_terminal_reason(run, opts))

  def terminal_plan_settlement!(_goal, _task, %Run{state: "cancelled"}, _opts),
    do: process_terminal_settlement("cancelled", "cancelled")

  defp evaluate_completed_task_result!(goal, item, task, run, producer, producing_run, task_result, opts) do
    with true <- is_map(task_result),
         :ok <- validate_contract(:task_result, task_result, opts),
         {:ok, result_id} <- required_uuid(task_result, :result_id),
         {:ok, kind} <- required_string(task_result, :kind),
         true <- task_result_matches_task?(task, kind),
         {:ok, subject} <- parse_subject(value(task_result, "subject")),
         true <- value(subject, "resource_id") == item.repository_resource_id,
         subject_hash = RequestHash.canonical(subject),
         digest = ContextAssembly.context_digest(subject_hash),
         true <- value(task_result, "subject_hash") == digest,
         {:ok, evidence_refs} <-
           verified_result_evidence_refs(run, subject, subject_hash, task_result),
         {:ok, blocker, blocker_wake_at} <-
           validate_result_blocker(goal, item, task, task_result, opts),
         {:ok, proposed_next_action} <-
           validate_proposed_next_action(goal, item, task, task_result, opts) do
      validation_outcome =
        ValidationOutcome.derive_validation_outcome!(
          goal,
          item,
          task,
          run,
          producer,
          producing_run,
          kind,
          subject,
          subject_hash,
          opts
        )

      {:ok, settlement, wake_at} =
        dispatch_result(
          %{
            goal: goal,
            task: task,
            run: run,
            kind: kind,
            blocker_wake_at: blocker_wake_at,
            subject_hash: subject_hash,
            evidence_refs: evidence_refs,
            outcome: validation_outcome
          },
          opts
        )

      %{
        settlement: settlement,
        result_id: result_id,
        result_kind: kind,
        reason: validation_outcome_reason(validation_outcome, task_result),
        blocker: blocker,
        decision_id: nil,
        proposed_next_action: proposed_next_action,
        subject_hash: digest,
        evidence_refs: evidence_refs,
        wake_at: wake_at
      }
    else
      {:error, reason} ->
        invalid_terminal_settlement(terminal_error_reason(reason))

      _ ->
        invalid_terminal_settlement("invalid_task_result")
    end
  end

  defp plan_result_authorized?(goal, task) do
    task.goal_revision == goal.current_revision and goal.state == "draft" and
      not Decisions.pending_plan_task?(goal, task.id) and
      not Repo.exists?(
        from(item in WorkItem,
          where: item.goal_id == ^goal.id and item.admitted_revision == ^goal.current_revision
        )
      ) and not Decisions.plan_decision_pending_acceptance?(goal)
  end

  defp create_plan_decision!(goal, proposal, opts) do
    proposal_hash = RequestHash.canonical(proposal)

    decision_changeset =
      %GoalDecision{id: Ecto.UUID.generate()}
      |> GoalDecision.changeset(%{
        goal_id: goal.id,
        goal_revision: goal.current_revision,
        work_item_id: nil,
        kind: "plan",
        action_hash: plan_action_hash(goal, proposal_hash),
        state: "open",
        question: "Accept the proposed plan?",
        options: Decisions.derived_decision_options("plan"),
        subject_hash: nil,
        actor_ref: "system:plan_settlement",
        expires_at: nil
      })
      |> stamp_insert(now(opts))

    Decisions.validate_decision_changeset!(decision_changeset, opts)

    case Repo.insert(decision_changeset) do
      {:ok, decision} ->
        decision

      {:error, changeset} ->
        if Keyword.has_key?(changeset.errors, :action_hash),
          do: rollback(:idempotency_conflict),
          else: rollback(:invalid_request)
    end
  end

  defp failed_terminal_reason(run, opts) do
    task_result = value(run.result || %{}, "task_result")

    task_result_failure_reason(task_result, opts) ||
      terminal_payload_failure_reason(run.failure || %{}) || "process_failure"
  end

  defp task_result_failure_reason(task_result, opts) do
    with true <- is_map(task_result),
         :ok <- validate_contract(:task_result, task_result, opts),
         true <- value(task_result, "kind") == "failed",
         reason when reason in @terminal_semantic_failure_reasons <- value(task_result, "reason") do
      reason
    else
      _ -> nil
    end
  end

  defp terminal_payload_failure_reason(payload) when is_map(payload) do
    summary = value(payload, "summary")
    task_result = value(payload, "task_result")
    error = value(payload, "error")
    reason = value(payload, "reason")

    if only_known_keys?(payload, ["summary", "task_result", "reason", "error"]) and
         is_binary(summary) and (is_nil(task_result) or is_map(task_result)) and
         (is_nil(error) or is_binary(error)) and reason in @terminal_semantic_failure_reasons do
      reason
    end
  end

  # Arm order = settlement evaluation order: validation outcome, revision guard, then
  # the TaskResult kind; no catch-all, so an unexpected kind raises instead of settling.
  defp dispatch_result(%{outcome: %WorkOutcome{disposition: "rejected", reason: "historical_result"}}, _opts),
    do: {:ok, "historical_result", nil}

  defp dispatch_result(%{outcome: %WorkOutcome{disposition: "rejected"}, goal: %{state: "active"}}, _opts),
    do: {:ok, "validation_failed", nil}

  defp dispatch_result(%{outcome: %WorkOutcome{disposition: "rejected"}, goal: %{state: "paused"}}, _opts),
    do: {:ok, "historical_result", nil}

  defp dispatch_result(%{outcome: %WorkOutcome{disposition: "accepted"}, goal: %{state: "active"}}, _opts),
    do: {:ok, "accepted", :immediate}

  defp dispatch_result(%{outcome: %WorkOutcome{disposition: "accepted"}, goal: %{state: "paused"}}, _opts),
    do: {:ok, "accepted", nil}

  defp dispatch_result(%{goal: goal, task: task}, _opts)
       when task.goal_revision != goal.current_revision or goal.state != "active" do
    {:ok, "historical_result", nil}
  end

  defp dispatch_result(%{kind: "candidate_completion"}, _opts), do: {:ok, "awaiting_validation", :immediate}

  defp dispatch_result(%{kind: "progress"} = ctx, opts) do
    %{
      goal: goal,
      task: task,
      run: run,
      subject_hash: subject_hash,
      evidence_refs: evidence_refs
    } = ctx

    if progress_has_new_verification?(goal, task, run, subject_hash, evidence_refs, opts),
      do: {:ok, "progress", :immediate},
      else: {:ok, "no_verified_progress", nil}
  end

  defp dispatch_result(%{kind: "blocked", blocker_wake_at: wake_at}, _opts), do: {:ok, "blocked", wake_at}

  defp dispatch_result(%{kind: "repair_required"}, _opts), do: {:ok, "repair_required", :immediate}

  defp dispatch_result(%{kind: "replan_required"}, _opts), do: {:ok, "replan_required", nil}

  defp dispatch_result(%{kind: "failed"}, _opts), do: {:ok, "failed", nil}

  defp validation_outcome_reason(%WorkOutcome{disposition: "rejected", reason: "historical_result"}, _task_result),
    do: "historical_result"

  defp validation_outcome_reason(%WorkOutcome{disposition: "rejected"}, _task_result), do: "validation_failed"

  defp validation_outcome_reason(%WorkOutcome{disposition: "accepted"}, _task_result), do: "validation_passed"

  defp validation_outcome_reason(_validation_outcome, task_result), do: value(task_result, "reason")

  defp invalid_terminal_settlement(reason) do
    settlement = if(reason == "missing_result", do: "missing_result", else: "invalid_task_result")
    process_terminal_settlement(settlement, reason)
  end

  defp terminal_error_reason(reason) when is_binary(reason), do: reason
  defp terminal_error_reason(_reason), do: "invalid_task_result"

  defp process_terminal_settlement(settlement, reason) do
    %{
      settlement: settlement,
      result_id: nil,
      result_kind: nil,
      reason: reason,
      blocker: nil,
      decision_id: nil,
      proposed_next_action: nil,
      subject_hash: nil,
      evidence_refs: [],
      wake_at: nil
    }
  end

  defp verified_result_evidence_refs(run, subject, subject_hash, task_result) do
    with refs when is_list(refs) <- value(task_result, "evidence_refs"),
         true <- Enum.all?(refs, &valid_uuid?/1),
         true <- length(refs) == MapSet.size(MapSet.new(refs)) do
      digest = ContextAssembly.context_digest(subject_hash)

      evidence =
        Repo.all(
          from(row in RunEvidence,
            where: row.id in ^refs and row.run_id == ^run.id and row.kind != "observation",
            select: %{
              id: row.id,
              subject_hash: row.subject_hash,
              payload: row.payload,
              source_ref: row.source_ref
            }
          )
        )

      if length(evidence) == length(refs) and
           Enum.all?(evidence, &evidence_matches_subject?(&1, subject, subject_hash, digest)) do
        {:ok, Enum.sort(refs)}
      else
        {:error, "invalid_evidence_refs"}
      end
    else
      _ -> {:error, "invalid_evidence_refs"}
    end
  end

  defp evidence_matches_subject?(row, subject, subject_hash, digest) do
    row.subject_hash == subject_hash and value(row.payload, "subject") == subject and
      value(row.payload, "subject_hash") == digest and
      value(row.source_ref, "subject_hash") == digest
  end

  defp validate_result_blocker(goal, item, task, task_result, opts) do
    blocker = value(task_result, "blocker")
    kind = value(task_result, "kind")

    cond do
      kind == "blocked" and not is_map(blocker) ->
        {:error, "invalid_blocker"}

      kind != "blocked" and not is_nil(blocker) ->
        {:error, "unexpected_blocker"}

      is_nil(blocker) ->
        {:ok, nil, nil}

      task.goal_revision != goal.current_revision or goal.state != "active" ->
        {:ok, normalize_map(blocker), nil}

      true ->
        validate_current_blocker(goal, item, task, blocker, now(opts))
    end
  end

  defp validate_current_blocker(goal, item, task, blocker, current) do
    case value(blocker, "kind") do
      "decision" -> validate_decision_blocker(goal, item, task, blocker, current)
      "external" -> validate_external_blocker(item, blocker, current)
      "dependency" -> validate_dependency_blocker(goal, item, task, blocker)
      "environment" -> {:ok, normalize_map(blocker), nil}
      _ -> {:error, "invalid_blocker"}
    end
  end

  defp validate_decision_blocker(goal, item, task, blocker, current) do
    with {:ok, decision_id} <- required_uuid(blocker, :decision_id),
         %GoalDecision{} = decision <-
           Repo.one(
             from(decision in GoalDecision,
               where: decision.id == ^decision_id,
               lock: "FOR UPDATE"
             )
           ),
         true <-
           decision.goal_id == goal.id and decision.goal_revision == task.goal_revision and
             decision.state == "open" and decision.work_item_id in [nil, item.id] and
             (is_nil(decision.expires_at) or DateTime.after?(decision.expires_at, current)) do
      {:ok, %{"kind" => "decision", "decision_id" => decision.id}, nil}
    else
      _ -> {:error, "invalid_blocker"}
    end
  end

  defp validate_external_blocker(item, blocker, current) do
    with {:ok, resource_id} <- required_uuid(blocker, :resource_id),
         true <- resource_id == item.repository_resource_id,
         {:ok, external_ref} <- required_string(blocker, :external_ref),
         true <- byte_size(external_ref) <= 1_000,
         {:ok, next_check_at} <- future_utc_datetime(value(blocker, "next_check_at"), current) do
      {:ok,
       %{
         "kind" => "external",
         "resource_id" => resource_id,
         "external_ref" => external_ref,
         "next_check_at" => DateTime.to_iso8601(next_check_at)
       }, next_check_at}
    else
      _ -> {:error, "invalid_blocker"}
    end
  end

  defp validate_dependency_blocker(goal, item, task, blocker) do
    with ids when is_list(ids) <- value(blocker, "work_item_ids"),
         true <- Enum.all?(ids, &valid_uuid?/1),
         true <- length(ids) == MapSet.size(MapSet.new(ids)) do
      dependency_ids =
        Repo.all(
          from(dependency in WorkDependency,
            where: dependency.goal_id == ^goal.id and dependency.work_item_id == ^item.id,
            select: dependency.depends_on_id
          )
        )

      unresolved? =
        Enum.all?(ids, fn dependency_id ->
          not Repo.exists?(
            from(outcome in WorkOutcome,
              where:
                outcome.goal_id == ^goal.id and outcome.goal_revision == ^task.goal_revision and
                  outcome.work_item_id == ^dependency_id and outcome.disposition == "accepted"
            )
          )
        end)

      if MapSet.equal?(MapSet.new(ids), MapSet.new(dependency_ids)) and unresolved? do
        {:ok, %{"kind" => "dependency", "work_item_ids" => Enum.sort(ids)}, nil}
      else
        {:error, "invalid_blocker"}
      end
    else
      _ -> {:error, "invalid_blocker"}
    end
  end

  defp validate_proposed_next_action(goal, item, task, task_result, opts) do
    case value(task_result, "proposed_next_action") do
      nil ->
        {:ok, nil}

      action when is_map(action) ->
        validate_current_next_action(goal, item, task, action, now(opts))

      _ ->
        {:error, "invalid_next_action"}
    end
  end

  defp validate_current_next_action(goal, _item, task, action, _current)
       when task.goal_revision != goal.current_revision or goal.state != "active", do: {:ok, normalize_map(action)}

  defp validate_current_next_action(goal, item, task, action, current) do
    validate_active_next_action(value(action, "kind"), goal, item, task, action, current)
  end

  defp validate_active_next_action("validate", _goal, _item, task, action, _current) do
    if value(action, "producing_task_id") == task.id,
      do: {:ok, normalize_map(action)},
      else: {:error, "invalid_next_action"}
  end

  defp validate_active_next_action("repair", _goal, item, _task, action, _current) do
    if value(action, "work_item_id") == item.id,
      do: {:ok, normalize_map(action)},
      else: {:error, "invalid_next_action"}
  end

  defp validate_active_next_action("observe", _goal, item, _task, action, _current) do
    if value(action, "resource_id") == item.repository_resource_id,
      do: {:ok, normalize_map(action)},
      else: {:error, "invalid_next_action"}
  end

  defp validate_active_next_action("replan", _goal, _item, _task, action, _current), do: {:ok, normalize_map(action)}

  defp validate_active_next_action("wait", goal, item, task, action, current) do
    case validate_current_blocker(goal, item, task, value(action, "blocker"), current) do
      {:ok, _blocker, _wake_at} -> {:ok, normalize_map(action)}
      {:error, _reason} -> {:error, "invalid_next_action"}
    end
  end

  defp validate_active_next_action(_kind, _goal, _item, _task, _action, _current), do: {:error, "invalid_next_action"}

  defp progress_has_new_verification?(goal, task, run, subject_hash, evidence_refs, opts) do
    previous_progress =
      from(previous_run in Run,
        join: previous_task in Task,
        on: previous_task.id == previous_run.task_id,
        where:
          previous_run.id != ^run.id and previous_run.state == "completed" and
            previous_task.goal_id == ^goal.id and
            previous_task.goal_revision == ^task.goal_revision and
            previous_task.work_item_id == ^item_id(task),
        select: %{run: previous_run, task: previous_task}
      )
      |> Repo.all()
      |> Enum.flat_map(&extract_previous_progress(&1.run, opts))

    previous_subject_hashes = MapSet.new(previous_progress, & &1.subject_hash)

    previous_evidence_fingerprints =
      previous_progress
      |> Enum.flat_map(& &1.evidence_refs)
      |> evidence_fingerprints()

    current_evidence_fingerprints = evidence_fingerprints(evidence_refs)

    not MapSet.member?(previous_subject_hashes, subject_hash) or
      not MapSet.subset?(current_evidence_fingerprints, previous_evidence_fingerprints)
  end

  defp extract_previous_progress(previous_run, opts) do
    previous_result = value(previous_run.result || %{}, "task_result")

    with true <- is_map(previous_result),
         :ok <- validate_contract(:task_result, previous_result, opts),
         "progress" <- value(previous_result, "kind"),
         {:ok, previous_subject} <- parse_subject(value(previous_result, "subject")),
         previous_subject_hash = RequestHash.canonical(previous_subject),
         true <-
           value(previous_result, "subject_hash") ==
             ContextAssembly.context_digest(previous_subject_hash),
         {:ok, previous_refs} <-
           verified_result_evidence_refs(
             previous_run,
             previous_subject,
             previous_subject_hash,
             previous_result
           ) do
      [%{subject_hash: previous_subject_hash, evidence_refs: previous_refs}]
    else
      _ -> []
    end
  end

  defp item_id(%Task{work_item_id: item_id}), do: item_id

  defp evidence_fingerprints([]), do: MapSet.new()

  defp evidence_fingerprints(evidence_ids) do
    from(evidence in RunEvidence,
      where: evidence.id in ^evidence_ids,
      select: %{
        kind: evidence.kind,
        source_ref: evidence.source_ref,
        source_revision: evidence.source_revision,
        validator_profile: evidence.validator_profile,
        verdict: evidence.verdict,
        payload: evidence.payload
      }
    )
    |> Repo.all()
    |> MapSet.new(&RequestHash.canonical/1)
  end

  defp future_utc_datetime(value, current) when is_binary(value) do
    case DateTime.from_iso8601(value) do
      {:ok, datetime, 0} ->
        if DateTime.after?(datetime, current),
          do: {:ok, datetime},
          else: {:error, :invalid_datetime}

      _ ->
        {:error, :invalid_datetime}
    end
  end

  defp future_utc_datetime(_value, _current), do: {:error, :invalid_datetime}

  # `plan_proposed` is a scoped planning result, never a generic Task result.
  # Other purpose/result combinations remain intentionally open until a full
  # purpose matrix is part of the approved contract.
  defp task_result_matches_task?(task, "plan_proposed"), do: plan_task?(task)

  defp task_result_matches_task?(task, kind)
       when kind in ["progress", "candidate_completion", "blocked", "repair_required", "replan_required", "failed"],
       do: not plan_task?(task)

  defp task_result_matches_task?(_task, _kind), do: false
end
