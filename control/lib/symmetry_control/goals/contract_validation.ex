defmodule SymmetryControl.Goals.ContractValidation do
  @moduledoc """
  Boundary validation for the additive Goal v1 control envelopes.

  The caller must pass `schema_root: absolute_path` where `absolute_path` is
  the configured `contracts/v1` directory. There is intentionally no default
  path and no lookup relative to the current working directory.

  The public functions return `:ok` for valid data or
  `{:error, reason}` for an invalid schema root, unavailable validator,
  unreadable canonical schema, or validation failure:

      validate_goal_revision(data, schema_root: contracts_v1_path)
      validate_goal_create(data, schema_root: contracts_v1_path)
      validate_goal_command(data, schema_root: contracts_v1_path)
      validate_plan_proposal(data, schema_root: contracts_v1_path)
      validate_admission(data, schema_root: contracts_v1_path)
      validate_context_snapshot(data, schema_root: contracts_v1_path)
      validate_task_result(data, schema_root: contracts_v1_path)
      validate_evidence(data, schema_root: contracts_v1_path)
      validate_evidence_batch(data, schema_root: contracts_v1_path)
      validate_evidence_batch_response(data, schema_root: contracts_v1_path)
      validate_evidence_batch_conflict_details(data, schema_root: contracts_v1_path)
      validate_decision(data, schema_root: contracts_v1_path)
      validate_usage(data, schema_root: contracts_v1_path)
      validate_adapter_capabilities(data, schema_root: contracts_v1_path)

  Atom map keys are normalized to JSON string keys recursively. Values are
  preserved as-is; atom values are not converted to strings. The canonical
  schema documents are resolved once per absolute root and envelope in an
  immutable `:persistent_term` cache. Context snapshots additionally require
  `content_hash` to match the SHA-256 of canonical JSON with that top-level
  field omitted; required stable sections remain enforced by the canonical
  schema.
  """

  alias SymmetryControl.Goals.ContractValidation.SchemaStore
  alias SymmetryControl.Goals.ContractValidation.Semantics
  alias SymmetryControl.RequestHash

  @type validation_result :: :ok | {:error, term()}

  @contract_kinds [
    :goal_create,
    :goal_command,
    :plan_proposal,
    :admission,
    :context_snapshot,
    :task_result,
    :evidence,
    :evidence_batch_response,
    :usage,
    :decision,
    :goal_revision
  ]

  @spec validate_goal_revision(map() | list(), keyword()) :: validation_result()
  def validate_goal_revision(data, opts \\ []), do: validate(:goal_revision, data, opts)

  @spec validate_goal_create(map() | list(), keyword()) :: validation_result()
  def validate_goal_create(data, opts \\ []), do: validate(:goal_create, data, opts)

  @spec validate_goal_command(map() | list(), keyword()) :: validation_result()
  def validate_goal_command(data, opts \\ []), do: validate(:goal_command, data, opts)

  @spec validate_plan_proposal(map() | list(), keyword()) :: validation_result()
  def validate_plan_proposal(data, opts \\ []), do: validate(:plan_proposal, data, opts)

  @spec validate_admission(map() | list(), keyword()) :: validation_result()
  def validate_admission(data, opts \\ []), do: validate(:admission, data, opts)

  @spec validate_context_snapshot(map() | list(), keyword()) :: validation_result()
  def validate_context_snapshot(data, opts \\ []), do: validate(:context_snapshot, data, opts)

  @spec validate_task_result(map() | list(), keyword()) :: validation_result()
  def validate_task_result(data, opts \\ []), do: validate(:task_result, data, opts)

  @spec validate_evidence(map() | list(), keyword()) :: validation_result()
  def validate_evidence(data, opts \\ []), do: validate(:evidence, data, opts)

  @spec validate_evidence_batch(map(), keyword()) :: validation_result()
  def validate_evidence_batch(data, opts \\ [])

  def validate_evidence_batch(data, opts) when is_list(opts) do
    with {:ok, schema_root, normalized} <- SchemaStore.prepare_validation(data, opts),
         :ok <- validate_evidence_batch_schema(normalized, schema_root) do
      Semantics.validate_evidence_batch_semantics(
        normalized,
        &validate_evidence(&1, schema_root: schema_root)
      )
    end
  end

  def validate_evidence_batch(_data, _opts), do: {:error, :invalid_options}

  @spec validate_evidence_batch_response(map(), keyword()) :: validation_result()
  def validate_evidence_batch_response(data, opts \\ []), do: validate(:evidence_batch_response, data, opts)

  @spec validate_evidence_batch_conflict_details(map(), keyword()) :: validation_result()
  def validate_evidence_batch_conflict_details(data, opts \\ []),
    do: validate(:evidence_batch_conflict_details, data, opts)

  @spec validate_decision(map() | list(), keyword()) :: validation_result()
  def validate_decision(data, opts \\ []), do: validate(:decision, data, opts)

  @spec validate_usage(map() | list(), keyword()) :: validation_result()
  def validate_usage(data, opts \\ []), do: validate(:usage, data, opts)

  @spec validate_workspace_read(map(), keyword()) :: validation_result()
  def validate_workspace_read(data, opts \\ []), do: validate(:workspace_read, data, opts)

  @spec validate_connections_read(map(), keyword()) :: validation_result()
  def validate_connections_read(data, opts \\ []), do: validate(:connections_read, data, opts)

  @spec validate_chat_read(map(), keyword()) :: validation_result()
  def validate_chat_read(data, opts \\ []), do: validate(:chat_read, data, opts)

  @spec validate_adapter_capabilities(map() | list(), keyword()) :: validation_result()
  def validate_adapter_capabilities(data, opts \\ []), do: validate(:adapter_capabilities, data, opts)

  @doc """
  Validate a repository-relative path addressed by a committed artifact.

  CommitPath is bounded by Unicode code points rather than grapheme
  clusters, and must remain valid UTF-8. The path is checked as supplied;
  this function deliberately does not normalize it.
  """
  @spec valid_commit_path?(term()) :: boolean()
  defdelegate valid_commit_path?(value), to: Semantics

  @doc """
  Resolve the effective final-acceptance authority for one immutable revision.

  A revision can require an exact operator completion Decision either directly
  through `execution_policy.final_acceptance` or through the broader
  `authority_policy.operator_required_for_completion` fence. Deterministic
  acceptance is valid only when no operator fence applies and every predicate
  is independently checkable.
  """
  @spec final_acceptance_authority(map(), map(), map()) ::
          {:ok, :operator | :deterministic} | {:error, term()}
  defdelegate final_acceptance_authority(authority_policy, execution_policy, acceptance_contract),
    to: Semantics

  @doc """
  Compute the internal identity of a Goal-level completion Decision.

  The same four-field canonical map and lower-case hex Subject digest are used
  wherever a completion Decision is raised, validated, or matched. This is an
  internal identity helper for the transition and projection owners, not a
  wire envelope.
  """
  @spec completion_action_hash(String.t(), pos_integer(), binary()) :: <<_::256>>
  def completion_action_hash(goal_id, revision, subject_hash) do
    RequestHash.canonical(%{
      kind: "completion",
      goal_id: goal_id,
      revision: revision,
      subject_hash: Base.encode16(subject_hash, case: :lower)
    })
  end

  @doc """
  The completion contract owns the integration designation.

  With exactly one required item that item is the designation: any integration
  mark on another item contradicts the contract and the designation is
  refused. Every other required count keeps the explicit integration marks.
  Callers pass `{ref, required?, integration?}` triples extracted from their
  own representation and map the outcome onto their authority.
  """
  @spec integration_designation([{term(), boolean(), boolean()}]) ::
          {:derived, term()} | {:explicit, [term()]} | {:conflict}
  def integration_designation(items) when is_list(items) do
    case Enum.filter(items, fn {_ref, required?, _integration?} -> required? end) do
      [{required_ref, _required?, _integration?}] ->
        if Enum.any?(items, fn {ref, _required?, integration?} ->
             integration? and ref != required_ref
           end) do
          {:conflict}
        else
          {:derived, required_ref}
        end

      _other_count ->
        {:explicit, for({ref, _required?, true} <- items, do: ref)}
    end
  end

  @doc false
  def validate_contract(_kind, _document, opts) when not is_list(opts), do: {:error, :invalid_request}

  def validate_contract(kind, document, opts) do
    schema_root =
      Keyword.get_lazy(opts, :schema_root, fn ->
        :symmetry_control
        |> Application.fetch_env!(:contracts)
        |> Keyword.fetch!(:directory)
        |> Path.join("v1")
      end)

    case kind do
      :evidence_batch ->
        validate_evidence_batch(document, schema_root: schema_root)

      contract_kind when contract_kind in @contract_kinds ->
        validate(contract_kind, document, schema_root: schema_root)
    end
  end

  defp validate(kind, data, opts) when is_list(opts) do
    with {:ok, normalized} <- SchemaStore.validate_schema(kind, data, opts) do
      Semantics.validate_semantics(kind, normalized)
    end
  end

  defp validate(_kind, _data, _opts), do: {:error, :invalid_options}

  # The batch schema is additive and may be installed alongside this control
  # release. Keep the local envelope and item checks useful while that schema
  # is absent, then defer to the canonical schema as soon as it is available.
  defp validate_evidence_batch_schema(batch, schema_root) do
    if SchemaStore.schema_present?(schema_root, :evidence_batch) do
      validate(:evidence_batch, batch, schema_root: schema_root)
    else
      :ok
    end
  end
end
