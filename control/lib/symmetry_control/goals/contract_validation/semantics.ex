defmodule SymmetryControl.Goals.ContractValidation.Semantics do
  @moduledoc false

  alias SymmetryControl.RequestHash

  @task_result_terminal_failure_reasons ~w(
    auth
    quota
    rate_limit
    network
    unsupported_version
    resume_rejected
    handoff_unsupported
    context_overflow
    missing_result
    process_failure
    cancelled
    unknown_outcome
  )

  @spec valid_commit_path?(term()) :: boolean()
  def valid_commit_path?(value) when is_binary(value) do
    String.valid?(value) and
      length(String.codepoints(value)) in 1..1024 and
      not String.starts_with?(value, "/") and
      not Enum.any?(["\\", "//", <<0>>], &String.contains?(value, &1)) and
      Enum.all?(String.split(value, "/"), &(&1 != ".."))
  end

  def valid_commit_path?(_value), do: false

  @spec final_acceptance_authority(map(), map(), map()) ::
          {:ok, :operator | :deterministic} | {:error, term()}
  def final_acceptance_authority(authority_policy, execution_policy, acceptance_contract)
      when is_map(authority_policy) and is_map(execution_policy) and is_map(acceptance_contract) do
    predicates = value(acceptance_contract, "predicates")
    final_acceptance = value(execution_policy, "final_acceptance")
    operator_required? = value(authority_policy, "operator_required_for_completion", true) == true

    cond do
      final_acceptance == "operator" or operator_required? ->
        {:ok, :operator}

      final_acceptance == "deterministic" and is_list(predicates) and predicates != [] and
          Enum.all?(predicates, &deterministic_predicate?/1) ->
        {:ok, :deterministic}

      final_acceptance == "deterministic" ->
        {:error, :deterministic_acceptance_contract}

      true ->
        {:error, :invalid_final_acceptance}
    end
  end

  def final_acceptance_authority(_, _, _), do: {:error, :invalid_final_acceptance}

  def validate_semantics(:goal_revision, revision) do
    with :ok <- validate_acceptance_predicate_ids(revision["acceptance_contract"]) do
      validate_goal_revision_semantics(revision)
    end
  end

  def validate_semantics(:goal_create, %{"initial_revision" => revision}) do
    with :ok <- validate_acceptance_predicate_ids(revision["acceptance_contract"]) do
      validate_goal_revision_semantics(revision)
    end
  end

  def validate_semantics(:plan_proposal, %{"items" => items}) when is_list(items) do
    Enum.reduce_while(items, :ok, fn item, :ok ->
      with :ok <- validate_acceptance_predicate_ids(item["acceptance"]),
           :ok <- validate_provider_change_target(item["change_target"]) do
        {:cont, :ok}
      else
        error -> {:halt, error}
      end
    end)
  end

  def validate_semantics(:plan_proposal, _proposal), do: :ok

  def validate_semantics(:goal_command, command) do
    validate_goal_command_semantics(command["kind"], command["payload"])
  end

  def validate_semantics(:admission, admission) do
    with :ok <- validate_admission_provider_scope_purpose(admission) do
      validate_provider_scope(admission["provider_scope"])
    end
  end

  def validate_semantics(:context_snapshot, snapshot) do
    work_contract = Map.get(snapshot, "work_contract", %{})

    with :ok <- validate_context_snapshot_hash(snapshot),
         :ok <- validate_provider_change_target(Map.get(work_contract, "change_target")) do
      validate_acceptance_predicate_ids(Map.get(work_contract, "acceptance"))
    end
  end

  def validate_semantics(:task_result, task_result), do: validate_task_result_semantics(task_result)

  def validate_semantics(:evidence, evidence), do: validate_evidence_semantics(evidence)

  def validate_semantics(:usage, usage), do: validate_usage_semantics(usage)

  def validate_semantics(:decision, decision), do: validate_decision_semantics(decision)

  def validate_semantics(:evidence_batch_response, response), do: validate_evidence_batch_response_semantics(response)

  def validate_semantics(_kind, _data), do: :ok

  def validate_evidence_batch_semantics(batch, validate_item) when is_map(batch) do
    case batch do
      %{
        "schema_version" => "symmetry.evidence_batch.v1",
        "run_id" => run_id,
        "items" => items
      }
      when is_binary(run_id) and is_list(items) and items != [] and length(items) <= 256 ->
        with :ok <- validate_batch_envelope_keys(batch),
             :ok <- validate_batch_uuid(run_id),
             :ok <- validate_batch_keys(items) do
          validate_batch_items(items, run_id, validate_item)
        end

      _ ->
        {:error, :invalid_evidence_batch}
    end
  end

  def validate_evidence_batch_semantics(_batch, _validate_item), do: {:error, :invalid_evidence_batch}

  defp validate_goal_command_semantics("amend", %{"revision_contract" => revision}) do
    with :ok <- validate_acceptance_predicate_ids(revision["acceptance_contract"]) do
      validate_goal_revision_semantics(revision)
    end
  end

  defp validate_goal_command_semantics("accept_plan", %{"proposal" => proposal, "proposal_hash" => proposal_hash}) do
    with :ok <- validate_semantics(:plan_proposal, proposal) do
      validate_plan_proposal_hash(proposal, proposal_hash)
    end
  end

  defp validate_goal_command_semantics("request_decision", %{"kind" => "plan", "proposal" => proposal}),
    do: validate_semantics(:plan_proposal, proposal)

  defp validate_goal_command_semantics("request_plan", %{
         "repository_resource_id" => repository_resource_id,
         "subject" => %{"resource_id" => subject_resource_id}
       })
       when repository_resource_id == subject_resource_id, do: :ok

  defp validate_goal_command_semantics("request_plan", _payload), do: {:error, :request_plan_subject_resource_mismatch}

  defp validate_goal_command_semantics(_kind, _payload), do: :ok

  defp validate_evidence_batch_response_semantics(%{"evidence_batch" => %{"run_id" => run_id, "receipts" => receipts}})
       when is_binary(run_id) and is_list(receipts) do
    if Enum.all?(receipts, &(Map.get(&1, "run_id") == run_id)) do
      :ok
    else
      {:error, :evidence_batch_response_run_id_mismatch}
    end
  end

  defp validate_evidence_batch_response_semantics(_response), do: :ok

  defp validate_batch_uuid(raw) do
    case Ecto.UUID.cast(raw) do
      {:ok, _uuid} -> :ok
      :error -> {:error, :invalid_evidence_batch_run_id}
    end
  end

  defp validate_batch_keys(evidence) do
    if Enum.any?(evidence, &(not is_map(&1))) do
      {:error, :invalid_evidence_batch_item}
    else
      validate_unique_batch_keys_and_ids(evidence)
    end
  end

  defp validate_unique_batch_keys_and_ids(evidence) do
    keys = Enum.map(evidence, &Map.get(&1, "evidence_key"))
    ids = Enum.map(evidence, &Map.get(&1, "evidence_id"))

    cond do
      Enum.any?(keys, &(not is_binary(&1))) -> {:error, :invalid_evidence_batch_item}
      Enum.uniq(keys) != keys -> {:error, :duplicate_evidence_key}
      Enum.any?(ids, &(not is_binary(&1))) -> {:error, :invalid_evidence_batch_item}
      Enum.uniq(ids) != ids -> {:error, :evidence_batch_duplicate_id}
      true -> :ok
    end
  end

  defp validate_batch_envelope_keys(batch) do
    batch
    |> Map.keys()
    |> Enum.all?(fn
      key when is_atom(key) or is_binary(key) ->
        to_string(key) in ["schema_version", "run_id", "items"]

      _ ->
        false
    end)
    |> case do
      true -> :ok
      false -> {:error, :invalid_evidence_batch}
    end
  end

  defp validate_batch_items(evidence, run_id, validate_item) do
    Enum.reduce_while(evidence, :ok, fn item, :ok ->
      validate_batch_item(item, run_id, validate_item)
    end)
  end

  defp validate_batch_item(item, run_id, validate_item) do
    if Map.get(item, "run_id") == run_id do
      case validate_item.(item) do
        :ok -> {:cont, :ok}
        {:error, reason} -> {:halt, {:error, {:evidence_batch_item_invalid, reason}}}
      end
    else
      {:halt, {:error, :evidence_batch_run_id_mismatch}}
    end
  end

  defp validate_task_result_semantics(task_result) do
    with :ok <- validate_subject_hash(task_result),
         :ok <- validate_task_result_reason(task_result),
         :ok <- validate_task_result_blocker(task_result) do
      validate_task_result_proposal(task_result)
    end
  end

  defp validate_task_result_proposal(%{"kind" => "plan_proposed", "proposal" => proposal}),
    do: validate_semantics(:plan_proposal, proposal)

  defp validate_task_result_proposal(_task_result), do: :ok

  defp validate_task_result_reason(%{"kind" => "failed", "reason" => reason})
       when reason in @task_result_terminal_failure_reasons, do: :ok

  defp validate_task_result_reason(%{"kind" => "failed"}), do: {:error, :failed_result_requires_terminal_reason}

  defp validate_task_result_reason(%{"kind" => kind, "reason" => nil})
       when kind in ["progress", "candidate_completion", "blocked", "repair_required", "replan_required", "plan_proposed"],
       do: :ok

  defp validate_task_result_reason(%{"kind" => kind, "reason" => reason}),
    do: {:error, {:unexpected_task_result_reason, kind, reason}}

  defp validate_task_result_reason(_task_result), do: :ok

  defp validate_provider_change_target(nil), do: :ok

  defp validate_provider_change_target(%{
         "kind" => "branches",
         "source_branch" => source_branch,
         "target_branch" => target_branch
       })
       when is_binary(source_branch) and is_binary(target_branch) do
    if source_branch == target_branch do
      {:error, :provider_change_target_branches_must_differ}
    else
      :ok
    end
  end

  defp validate_provider_change_target(_target), do: :ok

  defp validate_task_result_blocker(%{"kind" => "blocked", "blocker" => blocker}) when is_map(blocker), do: :ok

  defp validate_task_result_blocker(%{"kind" => "blocked"}), do: {:error, :blocked_result_requires_blocker}

  defp validate_task_result_blocker(%{"kind" => kind, "blocker" => nil}) when kind != "blocked", do: :ok

  defp validate_task_result_blocker(%{"kind" => kind}), do: {:error, {:unexpected_blocker, kind}}

  defp validate_task_result_blocker(_task_result), do: :ok

  defp validate_context_snapshot_hash(snapshot) do
    expected = snapshot |> Map.delete("content_hash") |> canonical_sha256()

    if snapshot["content_hash"] == expected do
      :ok
    else
      {:error, {:content_hash_mismatch, expected}}
    end
  end

  defp validate_acceptance_predicate_ids(%{"predicates" => predicates}) when is_list(predicates) do
    predicates
    |> Enum.reduce_while({:ok, MapSet.new()}, &check_acceptance_predicate/2)
    |> case do
      {:ok, _seen} -> :ok
      {:error, _reason} = error -> error
    end
  end

  defp validate_acceptance_predicate_ids(_acceptance), do: {:error, :invalid_acceptance_contract}

  defp check_acceptance_predicate(%{"id" => id} = predicate, {:ok, seen}) when is_binary(id) do
    with :ok <- validate_acceptance_predicate_semantics(predicate),
         false <- MapSet.member?(seen, id) do
      {:cont, {:ok, MapSet.put(seen, id)}}
    else
      true -> {:halt, {:error, {:duplicate_predicate_id, id}}}
      {:error, _reason} = error -> {:halt, error}
    end
  end

  defp check_acceptance_predicate(_predicate, _acc), do: {:halt, {:error, :invalid_acceptance_contract}}

  defp validate_acceptance_predicate_semantics(%{"kind" => "artifact", "path" => path}) do
    if valid_commit_path?(path), do: :ok, else: {:error, :invalid_commit_path}
  end

  defp validate_acceptance_predicate_semantics(_predicate), do: :ok

  defp validate_subject_hash(document) do
    expected = canonical_sha256(document["subject"])

    if document["subject_hash"] == expected do
      :ok
    else
      {:error, {:subject_hash_mismatch, expected}}
    end
  end

  defp validate_evidence_semantics(evidence) do
    source_ref = evidence["source_ref"]
    payload = evidence["payload"]

    with :ok <- validate_subject_hash(evidence),
         :ok <- ensure_equal(evidence["subject"], payload["subject"], :payload_subject),
         :ok <-
           ensure_equal(
             evidence["subject_hash"],
             source_ref["subject_hash"],
             :source_ref_subject_hash
           ),
         :ok <-
           ensure_equal(
             evidence["subject_hash"],
             payload["subject_hash"],
             :payload_subject_hash
           ),
         :ok <- ensure_equal(evidence["kind"], source_ref["kind"], :source_ref_kind),
         :ok <- validate_evidence_validator_profile(evidence),
         :ok <- validate_evidence_verdict(evidence) do
      validate_evidence_kind_identity(
        evidence["kind"],
        evidence["subject"],
        source_ref,
        payload
      )
    end
  end

  defp validate_evidence_verdict(%{"kind" => "review", "verdict" => verdict, "payload" => payload}),
    do: ensure_equal(verdict, payload["verdict"], :review_verdict)

  defp validate_evidence_verdict(_evidence), do: :ok

  defp validate_evidence_validator_profile(%{"validator_profile" => validator_profile, "source_ref" => source_ref}) do
    case Map.fetch(source_ref, "validator_profile") do
      {:ok, source_profile} when source_profile != validator_profile ->
        {:error, {:evidence_identity_mismatch, :validator_profile}}

      _ ->
        :ok
    end
  end

  defp validate_evidence_kind_identity("artifact", subject, source_ref, payload) do
    with :ok <- validate_commit_path(source_ref["path"]),
         :ok <- validate_commit_path(payload["path"]),
         :ok <-
           ensure_equal(
             source_ref["resource_id"],
             payload["resource_id"],
             :artifact_resource_id
           ),
         :ok <- ensure_equal(source_ref["commit"], payload["commit"], :artifact_commit),
         :ok <- ensure_equal(source_ref["path"], payload["path"], :artifact_path),
         :ok <-
           ensure_equal(
             subject["resource_id"],
             payload["resource_id"],
             :artifact_subject_resource_id
           ) do
      ensure_equal(subject["commit"], payload["commit"], :artifact_subject_commit)
    end
  end

  defp validate_evidence_kind_identity("review", _subject, source_ref, payload),
    do: ensure_equal(source_ref["review_task_id"], payload["review_task_id"], :review_task_id)

  defp validate_evidence_kind_identity("observation", _subject, source_ref, payload),
    do: ensure_equal(source_ref["external_ref"], payload["external_ref"], :external_ref)

  defp validate_evidence_kind_identity(_kind, _subject, _source_ref, _payload), do: :ok

  defp validate_commit_path(path) do
    if valid_commit_path?(path), do: :ok, else: {:error, :invalid_commit_path}
  end

  defp validate_usage_semantics(%{"cost_basis" => cost_basis, "cost_microusd" => cost_microusd}) do
    case {cost_basis, cost_microusd} do
      {"unknown", nil} ->
        :ok

      {"unknown", _amount} ->
        {:error, {:usage_cost_basis_mismatch, cost_basis}}

      {basis, nil} when basis in ["reported", "estimated"] ->
        {:error, {:usage_cost_basis_mismatch, cost_basis}}

      _ ->
        :ok
    end
  end

  defp validate_usage_semantics(_usage), do: :ok

  defp validate_decision_semantics(decision) do
    with :ok <- validate_unique_ids(decision["options"], :duplicate_decision_option_id) do
      validate_decision_resolution(decision)
    end
  end

  defp validate_unique_ids(values, error_tag) do
    ids = Enum.map(values, & &1["id"])

    if length(ids) == MapSet.size(MapSet.new(ids)) do
      :ok
    else
      {:error, error_tag}
    end
  end

  defp validate_decision_resolution(decision) do
    state = decision["state"]
    resolution = decision["resolution"]
    options = decision["options"]

    case {state, resolution} do
      {state, nil} when state in ["open", "superseded"] ->
        :ok

      {"resolved", %{"option_id" => option_id}} ->
        if Enum.any?(options, &(&1["id"] == option_id)) do
          :ok
        else
          {:error, {:decision_resolution_unknown_option, option_id}}
        end

      {state, _resolution} when state in ["open", "superseded"] ->
        {:error, {:decision_resolution_shape, state}}

      {"resolved", nil} ->
        {:error, {:decision_resolution_shape, "resolved"}}

      _ ->
        :ok
    end
  end

  defp validate_goal_revision_semantics(%{
         "acceptance_contract" => %{"predicates" => predicates},
         "authority_policy" => authority_policy,
         "execution_policy" => execution_policy
       }) do
    case final_acceptance_authority(authority_policy, execution_policy, %{
           "predicates" => predicates
         }) do
      {:ok, _authority} -> :ok
      {:error, reason} -> {:error, reason}
    end
  end

  defp validate_goal_revision_semantics(_revision), do: :ok

  defp validate_admission_provider_scope_purpose(%{"purpose" => purpose, "provider_scope" => provider_scope})
       when purpose in ["validate", "plan", "observe", "chat"] and not is_nil(provider_scope),
       do: {:error, :provider_scope_not_allowed_for_purpose}

  defp validate_admission_provider_scope_purpose(_admission), do: :ok

  defp validate_provider_scope(nil), do: :ok

  defp validate_provider_scope(%{
         "resource_ids" => resource_ids,
         "operations_by_resource" => operations_by_resource,
         "change_target" => change_target
       })
       when is_list(resource_ids) and is_map(operations_by_resource) do
    resource_ids = MapSet.new(resource_ids)

    if MapSet.size(resource_ids) > 0 and
         MapSet.equal?(resource_ids, MapSet.new(Map.keys(operations_by_resource))) and
         Enum.all?(operations_by_resource, fn {_resource_id, operations} ->
           is_list(operations) and operations != [] and
             length(operations) == length(Enum.uniq(operations))
         end) do
      validate_provider_change_target(change_target)
    else
      {:error, :provider_scope_resource_operations_mismatch}
    end
  end

  defp validate_provider_scope(_scope), do: {:error, :provider_scope_invalid}

  defp validate_plan_proposal_hash(proposal, proposal_hash) when is_binary(proposal_hash) do
    expected = proposal |> apply_plan_proposal_defaults() |> canonical_sha256()

    if proposal_hash == expected,
      do: :ok,
      else: {:error, :plan_proposal_hash_mismatch}
  end

  defp validate_plan_proposal_hash(_proposal, _proposal_hash), do: {:error, :plan_proposal_hash_mismatch}

  def apply_plan_proposal_defaults(%{"items" => items} = proposal) when is_list(items) do
    Map.put(proposal, "items", Enum.map(items, &apply_plan_item_defaults/1))
  end

  def apply_plan_proposal_defaults(proposal), do: proposal

  def apply_plan_item_defaults(item) when is_map(item) do
    item
    |> Map.put_new("integration", false)
    |> Map.put_new("change_target", nil)
  end

  def apply_plan_item_defaults(item), do: item

  defp deterministic_predicate?(predicate) when is_map(predicate), do: value(predicate, "kind") in ["check", "artifact"]

  defp deterministic_predicate?(_predicate), do: false

  defp value(map, key, default \\ nil)

  defp value(map, "predicates", default), do: Map.get(map, "predicates", Map.get(map, :predicates, default))

  defp value(map, "final_acceptance", default),
    do: Map.get(map, "final_acceptance", Map.get(map, :final_acceptance, default))

  defp value(map, "operator_required_for_completion", default),
    do: Map.get(map, "operator_required_for_completion", Map.get(map, :operator_required_for_completion, default))

  defp value(map, "kind", default), do: Map.get(map, "kind", Map.get(map, :kind, default))

  defp ensure_equal(left, right, _field) when left == right, do: :ok
  defp ensure_equal(_left, _right, field), do: {:error, {:evidence_identity_mismatch, field}}

  defp canonical_sha256(term) do
    "sha256:" <> (term |> RequestHash.canonical() |> Base.encode16(case: :lower))
  end
end
