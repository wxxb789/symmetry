defmodule SymmetryControl.Goals.RunFence.Evidence do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.ContractValidation, only: [validate_contract: 3]

  import SymmetryControl.Goals.Internal,
    only: [
      is_short_identifier?: 1,
      lock_context_snapshot!: 2,
      normalize_map: 1,
      nullable_string: 2,
      only_known_keys?: 2,
      parse_digest: 1,
      parse_subject: 1,
      required_map: 2,
      required_string: 2,
      required_string!: 2,
      required_uuid: 2,
      rollback: 1,
      settlement_mutation_id: 3,
      stamp_insert: 2,
      valid_uuid?: 1,
      value: 2,
      value: 3
    ]

  alias SymmetryControl.Goals.ContextAssembly
  alias SymmetryControl.Goals.GoalEvent
  alias SymmetryControl.Goals.RunEvidence
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash

  @max_evidence_batch_items 256

  @doc false
  def parse_attrs(evidence, run_id) do
    allowed = [
      "schema_version",
      "evidence_id",
      "run_id",
      "evidence_key",
      "kind",
      "subject",
      "subject_hash",
      "source_ref",
      "source_revision",
      "validator_profile",
      "verdict",
      "payload",
      "observed_at"
    ]

    with true <- only_known_keys?(evidence, allowed),
         "symmetry.evidence.v1" <- value(evidence, :schema_version),
         {:ok, id} <- required_uuid(evidence, :evidence_id),
         ^run_id <- value(evidence, :run_id),
         {:ok, evidence_key} <- required_string(evidence, :evidence_key),
         {:ok, kind} <- required_string(evidence, :kind),
         true <- kind in ["check", "artifact", "review", "observation"],
         {:ok, subject} <- parse_subject(value(evidence, :subject)),
         {:ok, subject_hash} <- required_sha256_digest(evidence, :subject_hash),
         {:ok, source_ref} <- required_map(evidence, :source_ref),
         ^kind <- value(source_ref, :kind),
         {:ok, source_revision} <- required_string(evidence, :source_revision),
         {:ok, validator_profile} <- evidence_validator_profile(evidence, kind),
         {:ok, verdict} <- required_string(evidence, :verdict),
         true <- verdict in ["passed", "failed", "unknown", "not_applicable"],
         {:ok, payload} <- required_map(evidence, :payload),
         {:ok, observed_at} <- required_datetime(evidence, :observed_at),
         true <-
           ContextAssembly.safe_document?(source_ref) and
             ContextAssembly.safe_document?(payload) do
      {:ok,
       %{
         id: id,
         run_id: run_id,
         evidence_key: evidence_key,
         kind: kind,
         subject_hash: subject_hash,
         source_ref: normalize_map(source_ref),
         source_revision: source_revision,
         validator_profile: validator_profile,
         verdict: verdict,
         payload: normalize_map(payload),
         subject: subject,
         observed_at: observed_at
       }}
    else
      _ -> {:error, :invalid_request}
    end
  end

  @doc false
  def parse_batch_attrs(batch, run_id) do
    with true <- only_known_keys?(batch, ["schema_version", "run_id", "items"]),
         "symmetry.evidence_batch.v1" <- value(batch, :schema_version),
         ^run_id <- value(batch, :run_id),
         items when is_list(items) <- value(batch, :items),
         true <- items != [] and length(items) <= @max_evidence_batch_items do
      items
      |> Enum.with_index()
      |> Enum.reduce_while({:ok, []}, fn {item, index}, {:ok, acc} ->
        if is_map(item) do
          case parse_attrs(item, run_id) do
            {:ok, attrs} ->
              {:cont, {:ok, [%{index: index, attrs: attrs, document: item} | acc]}}

            {:error, reason} ->
              {:halt, {:error, reason}}
          end
        else
          {:halt, {:error, :invalid_request}}
        end
      end)
      |> case do
        {:ok, attrs} ->
          attrs = Enum.reverse(attrs)
          keys = Enum.map(attrs, & &1.attrs.evidence_key)
          ids = Enum.map(attrs, & &1.attrs.id)

          cond do
            length(keys) != MapSet.size(MapSet.new(keys)) ->
              {:error, {:invalid_contract, :duplicate_evidence_key}}

            length(ids) != MapSet.size(MapSet.new(ids)) ->
              {:error, {:invalid_contract, :evidence_batch_duplicate_id}}

            true ->
              {:ok, attrs}
          end

        {:error, reason} ->
          {:error, reason}
      end
    else
      _ -> {:error, :invalid_request}
    end
  end

  @doc false
  def append_locked!(goal, task, item, run, runtime, evidence, evidence_attrs, opts) do
    case Repo.one(
           from(row in RunEvidence,
             where: row.run_id == ^run.id and row.evidence_key == ^evidence_attrs.evidence_key,
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        validate_evidence_contract!(evidence, opts)
        snapshot = lock_and_verify_snapshot!(goal, task, item)

        evidence_attrs =
          ensure_evidence_identity!(task, item, run, runtime, snapshot, evidence_attrs)

        if validation_evidence_closed?(goal, task, run, evidence_attrs) do
          rollback(:validation_evidence_closed)
        end

        changeset =
          %RunEvidence{id: evidence_attrs.id}
          |> RunEvidence.changeset(Map.drop(evidence_attrs, [:id, :observed_at]))
          |> stamp_insert(evidence_attrs.observed_at)

        case Repo.insert(changeset) do
          {:ok, row} ->
            {:created, evidence_receipt(row)}

          {:error, _changeset} ->
            row =
              Repo.one(
                from(row in RunEvidence,
                  where: row.run_id == ^run.id and row.evidence_key == ^evidence_attrs.evidence_key,
                  lock: "FOR UPDATE"
                )
              ) || rollback(:idempotency_conflict)

            if evidence_matches?(row, evidence_attrs),
              do: {:replayed, evidence_receipt(row)},
              else: rollback(:idempotency_conflict)
        end

      row ->
        if evidence_matches?(row, evidence_attrs),
          do: {:replayed, evidence_receipt(row)},
          else: rollback(:idempotency_conflict)
    end
  end

  @doc false
  def append_batch_locked!(goal, task, item, run, runtime, evidence_items, opts) do
    keys = Enum.map(evidence_items, & &1.attrs.evidence_key)
    ids = Enum.map(evidence_items, & &1.attrs.id)

    existing_by_key =
      from(row in RunEvidence,
        where: row.run_id == ^run.id and row.evidence_key in ^keys
      )
      |> Repo.all()
      |> Map.new(&{&1.evidence_key, &1})

    existing_by_id =
      from(row in RunEvidence,
        where: row.id in ^ids
      )
      |> Repo.all()
      |> Map.new(&{&1.id, &1})

    classified =
      Enum.map(evidence_items, fn %{index: index, attrs: attrs} = item_data ->
        case Map.get(existing_by_key, attrs.evidence_key) do
          %RunEvidence{} = row ->
            if evidence_matches?(row, attrs) and row.id == attrs.id do
              {:replayed, index, row}
            else
              evidence_batch_conflict!(index, attrs)
            end

          nil ->
            case Map.get(existing_by_id, attrs.id) do
              nil ->
                {:new, index, item_data}

              _row ->
                evidence_batch_conflict!(index, attrs)
            end
        end
      end)

    new_items =
      Enum.flat_map(classified, fn
        {:new, _index, item_data} -> [item_data]
        _ -> []
      end)

    prepared_new_items =
      case new_items do
        [] ->
          []

        new_items ->
          validate_new_evidence_batch!(run.id, new_items, opts)
          snapshot = lock_and_verify_snapshot!(goal, task, item)

          Enum.map(new_items, fn %{attrs: attrs} = item_data ->
            %{
              item_data
              | attrs: ensure_evidence_identity!(task, item, run, runtime, snapshot, attrs)
            }
          end)
      end

    prepared_by_index = Map.new(prepared_new_items, &{&1.index, &1})

    outcomes =
      Enum.map(classified, fn
        {:replayed, _index, row} ->
          {:replayed, row}

        {:new, index, _item_data} ->
          %{attrs: attrs} = Map.fetch!(prepared_by_index, index)

          if validation_evidence_closed?(goal, task, run, attrs) do
            rollback(:validation_evidence_closed)
          end

          changeset =
            %RunEvidence{id: attrs.id}
            |> RunEvidence.changeset(Map.drop(attrs, [:id, :observed_at]))
            |> stamp_insert(attrs.observed_at)

          row_attrs = Map.put(changeset.changes, :id, attrs.id)

          case Repo.insert_all(RunEvidence, [row_attrs], on_conflict: :nothing) do
            {1, _} ->
              {:created, Repo.get!(RunEvidence, attrs.id)}

            {0, _} ->
              row =
                Repo.one(
                  from(row in RunEvidence,
                    where: row.run_id == ^run.id and row.evidence_key == ^attrs.evidence_key
                  )
                )

              if (row && evidence_matches?(row, attrs)) and row.id == attrs.id do
                {:replayed, row}
              else
                evidence_batch_conflict!(index, attrs)
              end
          end
      end)

    disposition =
      if Enum.any?(outcomes, fn {item_disposition, _row} -> item_disposition == :created end),
        do: :created,
        else: :replayed

    response = %{
      evidence_batch: %{
        run_id: run.id,
        receipts: Enum.map(outcomes, &evidence_batch_receipt/1)
      }
    }

    case validate_contract(:evidence_batch_response, response, opts) do
      :ok -> {disposition, response}
      {:error, _reason} -> rollback(:invalid_request)
    end
  end

  @doc false
  def required_datetime(map, key) do
    case value(map, key) do
      %DateTime{} = datetime ->
        {:ok, DateTime.truncate(datetime, :microsecond)}

      value when is_binary(value) ->
        case DateTime.from_iso8601(value) do
          {:ok, datetime, _offset} -> {:ok, DateTime.truncate(datetime, :microsecond)}
          _ -> {:error, :invalid_request}
        end

      _ ->
        {:error, :invalid_request}
    end
  end

  @doc false
  def context_wire_envelope!(snapshot, goal, item, task) do
    case ContextAssembly.context_wire_envelope(snapshot, goal, item, task) do
      {:ok, context} ->
        context

      {:error, reason} ->
        rollback({:invalid_contract, reason})
    end
  end

  defp lock_and_verify_snapshot!(goal, task, item) do
    snapshot = lock_context_snapshot!(goal.id, task.context_snapshot_id || rollback(:not_found))

    if !(snapshot.goal_revision == task.goal_revision and
           snapshot.work_item_id == task.work_item_id) do
      rollback(:ownership_lost)
    end

    context_wire_envelope!(snapshot, goal, item, task)
    snapshot
  end

  defp evidence_batch_receipt({disposition, row}) do
    row
    |> evidence_receipt()
    |> Map.fetch!(:evidence)
    |> Map.put(:disposition, Atom.to_string(disposition))
  end

  defp evidence_batch_conflict!(index, attrs) do
    rollback(
      {:idempotency_conflict,
       %{
         details: %{
           items: [
             %{
               index: index,
               evidence_key: attrs.evidence_key,
               disposition: "conflict"
             }
           ]
         }
       }}
    )
  end

  # RunEvidence stores only the canonical Subject digest. Recompute it from
  # the outer request Subject before treating an old row as an exact replay.
  defp evidence_matches?(row, attrs) do
    row.id == attrs.id and row.kind == attrs.kind and row.subject_hash == attrs.subject_hash and
      row.subject_hash == RequestHash.canonical(attrs.subject) and
      value(row.payload, "subject") == normalize_map(attrs.subject) and
      row.source_ref == attrs.source_ref and row.source_revision == attrs.source_revision and
      row.validator_profile == attrs.validator_profile and row.verdict == attrs.verdict and
      row.payload == attrs.payload and row.inserted_at == attrs.observed_at
  end

  defp validation_evidence_closed?(goal, task, run, evidence) do
    task.purpose == "validate" and not is_nil(task.validation_of_task_id) and
      evidence.kind != "observation" and
      Repo.exists?(
        from(event in GoalEvent,
          where:
            event.goal_id == ^goal.id and
              event.id == ^settlement_mutation_id(task.id, run.id, run.generation) and
              event.kind == "task_settled"
        )
      )
  end

  defp ensure_evidence_identity!(task, item, run, runtime, snapshot, evidence) do
    subject = value(task.input || %{}, "subject")
    predicate_id = value(evidence.payload, "predicate_id")

    if !(is_map(subject) and subject == evidence.subject and
           evidence.subject_hash == RequestHash.canonical(subject) and
           is_binary(predicate_id)) do
      rollback(:invalid_evidence_identity)
    end

    if evidence.kind == "observation" do
      if !source_matches_evidence?(evidence, subject, item, nil),
        do: rollback(:invalid_evidence_identity)

      evidence
    else
      predicate =
        snapshot
        |> snapshot_acceptance_contract!()
        |> value("predicates", [])
        |> Enum.find(&(value(&1, "id") == predicate_id and value(&1, "kind") == evidence.kind))

      if !(is_map(predicate) and source_matches_evidence?(evidence, subject, item, predicate)),
        do: rollback(:invalid_evidence_identity)

      if !(task.purpose == "validate" and not is_nil(task.validation_of_task_id)),
        do: rollback(:invalid_evidence_identity)

      expected_validator_profile = validator_profile_for!(predicate, evidence.kind)

      if evidence.validator_profile != expected_validator_profile,
        do: rollback(:invalid_evidence_identity)

      if evidence.kind in ["check", "review"] do
        ensure_validation_binding!(
          snapshot,
          evidence,
          expected_validator_profile,
          task,
          run,
          runtime
        )
      end

      %{evidence | validator_profile: expected_validator_profile}
    end
  end

  defp snapshot_acceptance_contract!(snapshot) do
    snapshot.payload
    |> value("work_contract", %{})
    |> value("acceptance")
    |> case do
      acceptance when is_map(acceptance) -> acceptance
      _ -> rollback(:invalid_evidence_identity)
    end
  end

  defp ensure_validation_binding!(snapshot, evidence, expected_profile, task, run, runtime) do
    bindings =
      snapshot.payload
      |> value("work_contract", %{})
      |> value("validation_bindings")

    binding =
      if is_list(bindings) do
        Enum.find(bindings, fn candidate ->
          value(candidate, "profile_name") == expected_profile and
            value(candidate, "kind") == evidence.kind
        end)
      end

    if !(is_map(binding) and
           binding_matches_evidence?(binding, evidence, expected_profile, task, run, runtime)) do
      rollback(:invalid_evidence_identity)
    end
  end

  defp binding_matches_evidence?(binding, evidence, expected_profile, task, run, runtime) do
    allowed_runtime_ids = value(binding, "allowed_runtime_ids")
    digest = value(binding, "profile_digest")

    base? =
      only_known_keys?(binding, ["profile_name", "kind", "profile_digest", "allowed_runtime_ids"]) and
        value(binding, "profile_name") == expected_profile and
        value(binding, "kind") == evidence.kind and
        is_binary(digest) and Regex.match?(~r/^sha256:[0-9a-f]{64}$/, digest) and
        is_list(allowed_runtime_ids) and allowed_runtime_ids != [] and
        Enum.all?(allowed_runtime_ids, &valid_uuid?/1) and
        length(allowed_runtime_ids) == MapSet.size(MapSet.new(allowed_runtime_ids)) and
        runtime.id == run.runtime_id and runtime.id in allowed_runtime_ids

    case evidence.kind do
      "check" ->
        base? and value(evidence.payload, "profile_digest") == digest

      "review" ->
        base? and evidence.source_revision == digest and
          value(evidence.source_ref, "review_task_id") == task.id and
          value(evidence.payload, "review_task_id") == task.id

      _ ->
        false
    end
  end

  defp validator_profile_for!(predicate, kind) do
    case kind do
      "check" -> required_string!(predicate, :validator_profile)
      "review" -> required_string!(predicate, :reviewer_profile)
      "artifact" -> "artifact"
      _ -> rollback(:invalid_evidence_identity)
    end
  end

  defp source_matches_evidence?(evidence, subject, item, predicate) do
    source = evidence.source_ref

    payload_subject = value(evidence.payload, "subject")
    payload_hash = value(evidence.payload, "subject_hash")

    if payload_subject == subject and
         payload_hash == "sha256:" <> Base.encode16(evidence.subject_hash, case: :lower) do
      source_matches_evidence_kind?(evidence, subject, item, predicate, source)
    else
      false
    end
  end

  defp source_matches_evidence_kind?(evidence, subject, item, predicate, source) do
    source_hash = "sha256:" <> Base.encode16(evidence.subject_hash, case: :lower)

    case evidence.kind do
      "check" ->
        only_known_keys?(source, ["kind", "ref", "validator_profile", "subject_hash"]) and
          is_short_identifier?(value(source, "ref")) and
          value(source, "validator_profile") == evidence.validator_profile and
          value(source, "subject_hash") == source_hash and
          is_short_identifier?(evidence.validator_profile) and
          evidence.validator_profile == value(predicate, "validator_profile")

      "artifact" ->
        only_known_keys?(source, [
          "kind",
          "ref",
          "resource_id",
          "commit",
          "path",
          "subject_hash"
        ]) and
          is_short_identifier?(value(source, "ref")) and
          value(source, "resource_id") == item.repository_resource_id and
          value(source, "resource_id") == value(subject, "resource_id") and
          value(source, "commit") == value(subject, "commit") and
          value(source, "subject_hash") == source_hash and is_binary(value(source, "path")) and
          value(source, "path") != "" and
          value(predicate, "resource_id") == item.repository_resource_id and
          value(source, "path") == value(predicate, "path") and
          value(evidence.payload, "resource_id") == item.repository_resource_id and
          value(evidence.payload, "commit") == value(subject, "commit") and
          value(evidence.payload, "path") == value(predicate, "path")

      "review" ->
        only_known_keys?(source, ["kind", "ref", "review_task_id", "subject_hash"]) and
          is_short_identifier?(value(source, "ref")) and
          valid_uuid?(value(source, "review_task_id")) and
          value(source, "subject_hash") == source_hash and
          value(evidence.payload, "review_task_id") == value(source, "review_task_id") and
          value(evidence.payload, "verdict") == evidence.verdict and
          is_short_identifier?(evidence.validator_profile) and
          evidence.validator_profile == value(predicate, "reviewer_profile")

      "observation" ->
        only_known_keys?(source, ["kind", "ref", "external_ref", "subject_hash"]) and
          is_short_identifier?(value(source, "ref")) and
          value(source, "subject_hash") == source_hash and
          value(source, "external_ref") == value(evidence.payload, "external_ref") and
          is_binary(value(evidence.payload, "external_ref")) and
          value(evidence.payload, "external_ref") != ""

      _ ->
        false
    end
  end

  defp evidence_receipt(row) do
    %{
      evidence: %{
        id: row.id,
        run_id: row.run_id,
        evidence_key: row.evidence_key,
        kind: row.kind,
        subject_hash: ContextAssembly.context_digest(row.subject_hash),
        verdict: row.verdict,
        observed_at: DateTime.to_iso8601(row.inserted_at)
      }
    }
  end

  defp evidence_validator_profile(evidence, "observation"), do: nullable_string(evidence, :validator_profile)

  defp evidence_validator_profile(evidence, _kind), do: required_string(evidence, :validator_profile)

  defp validate_evidence_batch_contract(batch, opts) do
    case validate_contract(:evidence_batch, batch, opts) do
      :ok -> :ok
      {:error, reason} -> {:error, {:invalid_contract, reason}}
    end
  end

  defp validate_evidence_contract!(evidence, opts) do
    case validate_contract(:evidence, evidence, opts) do
      :ok -> :ok
      {:error, :invalid_commit_path} -> rollback({:invalid_contract, :invalid_commit_path})
      {:error, reason} -> rollback(reason)
    end
  end

  defp validate_new_evidence_batch!(run_id, evidence_items, opts) do
    batch = %{
      "schema_version" => "symmetry.evidence_batch.v1",
      "run_id" => run_id,
      "items" => Enum.map(evidence_items, & &1.document)
    }

    case validate_evidence_batch_contract(batch, opts) do
      :ok -> :ok
      {:error, reason} -> rollback(reason)
    end
  end

  defp required_sha256_digest(map, key) do
    value = value(map, key)

    if is_binary(value) and Regex.match?(~r/^sha256:[0-9a-f]{64}$/, value) do
      parse_digest(value)
    else
      {:error, :invalid_request}
    end
  end
end
