defmodule SymmetryControl.Goals.HarnessSession do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Orchestration.Machine
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime
  alias SymmetryControl.Workspaces.ProjectResource

  @states ["available", "busy", "unavailable", "closed"]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "harness_sessions" do
    belongs_to(:machine, Machine)
    belongs_to(:runtime, Runtime)
    belongs_to(:repository_resource, ProjectResource)
    belongs_to(:active_run, Run)
    field(:harness_kind, :string)
    field(:harness_version, :string)
    field(:adapter_version, :string)
    field(:local_handle_id, Ecto.UUID)
    field(:binding_id, Ecto.UUID)
    field(:binding_verified, :boolean, default: false)
    field(:workspace_fingerprint, :string)
    field(:state, :string, default: "available")
    field(:lock_version, :integer, default: 1)

    timestamps(type: :utc_datetime_usec)
  end

  def changeset(session, attrs) do
    session
    |> cast(attrs, [
      :machine_id,
      :runtime_id,
      :repository_resource_id,
      :harness_kind,
      :harness_version,
      :adapter_version,
      :local_handle_id,
      :binding_id,
      :binding_verified,
      :workspace_fingerprint,
      :state,
      :active_run_id
    ])
    |> validate_required([
      :machine_id,
      :runtime_id,
      :repository_resource_id,
      :harness_kind,
      :harness_version,
      :adapter_version,
      :local_handle_id,
      :binding_id,
      :binding_verified,
      :workspace_fingerprint,
      :state
    ])
    |> validate_length(:harness_kind, min: 1, max: 120)
    |> validate_length(:harness_version, min: 1, max: 240)
    |> validate_length(:adapter_version, min: 1, max: 240)
    |> validate_length(:workspace_fingerprint, min: 1, max: 1_000)
    |> validate_inclusion(:harness_kind, ["codex", "claude_code", "pi", "opencode", "omp", "omo"])
    |> validate_inclusion(:state, @states)
    |> validate_active_run()
    |> foreign_key_constraint(:runtime_id, name: :harness_sessions_runtime_machine_ownership_fkey)
    |> assoc_constraint(:repository_resource)
    |> assoc_constraint(:active_run)
    |> unique_constraint([:machine_id, :local_handle_id],
      name: :harness_sessions_machine_id_local_handle_id_key
    )
    |> unique_constraint(:active_run_id, name: :harness_sessions_active_run_id_key)
    |> check_constraint(:state, name: :harness_sessions_state_check)
    |> check_constraint(:harness_kind, name: :harness_sessions_harness_kind_check)
    |> check_constraint(:active_run_id, name: :harness_sessions_busy_active_run_check)
  end

  def update_changeset(session, attrs) do
    session
    |> cast(attrs, [:state, :active_run_id, :binding_id])
    |> validate_required([:state])
    |> validate_inclusion(:state, @states)
    |> validate_active_run()
    |> assoc_constraint(:active_run)
    |> check_constraint(:state, name: :harness_sessions_state_check)
    |> check_constraint(:active_run_id, name: :harness_sessions_busy_active_run_check)
    |> optimistic_lock(:lock_version)
  end

  defp validate_active_run(changeset) do
    busy? = get_field(changeset, :state) == "busy"
    active_run_id = get_field(changeset, :active_run_id)

    if busy? == is_nil(active_run_id) do
      add_error(changeset, :active_run_id, "must be present exactly when session is busy")
    else
      changeset
    end
  end
end

defmodule SymmetryControl.Goals.HarnessSessionStopReceipt do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.HarnessSession
  alias SymmetryControl.Orchestration.Run

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "harness_session_stop_receipts" do
    belongs_to(:session, HarnessSession)
    belongs_to(:run, Run)
    field(:machine_id, Ecto.UUID)
    field(:binding_id, Ecto.UUID)
    field(:request_hash, :binary)
    field(:response, :map)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(receipt, attrs) do
    receipt
    |> cast(attrs, [:session_id, :run_id, :machine_id, :binding_id, :request_hash, :response])
    |> validate_required([
      :session_id,
      :run_id,
      :machine_id,
      :binding_id,
      :request_hash,
      :response
    ])
    |> ChangesetValidators.validate_digest(:request_hash)
    |> ChangesetValidators.validate_map(:response)
    |> assoc_constraint(:session)
    |> assoc_constraint(:run)
    |> unique_constraint([:session_id, :binding_id],
      name: :harness_session_stop_receipts_session_id_binding_id_key
    )
    |> check_constraint(:request_hash, name: :harness_session_stop_receipts_request_hash_size)
    |> check_constraint(:response, name: :harness_session_stop_receipts_response_object)
  end
end

defmodule SymmetryControl.Goals.HarnessSessionAttachReceipt do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.HarnessSession
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Runtime

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "harness_session_attach_receipts" do
    belongs_to(:session, HarnessSession)
    belongs_to(:run, Run)
    belongs_to(:runtime, Runtime)
    field(:machine_id, Ecto.UUID)
    field(:runtime_epoch, :integer)
    field(:generation, :integer)
    field(:claim_id, Ecto.UUID)
    field(:lease_token, Ecto.UUID)
    field(:request_hash, :binary)
    field(:response, :map)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(receipt, attrs) do
    receipt
    |> cast(attrs, [
      :session_id,
      :run_id,
      :runtime_id,
      :machine_id,
      :runtime_epoch,
      :generation,
      :claim_id,
      :lease_token,
      :request_hash,
      :response
    ])
    |> validate_required([
      :session_id,
      :run_id,
      :runtime_id,
      :machine_id,
      :runtime_epoch,
      :generation,
      :claim_id,
      :lease_token,
      :request_hash,
      :response
    ])
    |> validate_number(:runtime_epoch, greater_than: 0)
    |> validate_number(:generation, greater_than: 0)
    |> ChangesetValidators.validate_digest(:request_hash)
    |> ChangesetValidators.validate_map(:response)
    |> assoc_constraint(:session)
    |> assoc_constraint(:run)
    |> assoc_constraint(:runtime)
    |> unique_constraint(:run_id, name: :harness_session_attach_receipts_run_id_index)
    |> check_constraint(:request_hash, name: :harness_session_attach_receipts_request_hash_size)
    |> check_constraint(:response, name: :harness_session_attach_receipts_response_object)
  end
end

defmodule SymmetryControl.Goals.RunEvidence do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Orchestration.Run

  @kinds ["check", "artifact", "review", "observation"]
  @verdicts ["passed", "failed", "unknown", "not_applicable"]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "run_evidence" do
    belongs_to(:run, Run)
    field(:evidence_key, :string)
    field(:kind, :string)
    field(:subject_hash, :binary)
    field(:source_ref, :map)
    field(:source_revision, :string)
    field(:validator_profile, :string)
    field(:verdict, :string)
    field(:payload, :map)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(evidence, attrs) do
    evidence
    |> cast(attrs, [
      :run_id,
      :evidence_key,
      :kind,
      :subject_hash,
      :source_ref,
      :source_revision,
      :validator_profile,
      :verdict,
      :payload
    ])
    |> validate_required([
      :run_id,
      :evidence_key,
      :kind,
      :subject_hash,
      :source_ref,
      :source_revision,
      :verdict,
      :payload
    ])
    |> validate_length(:evidence_key, min: 1, max: 240)
    |> validate_length(:source_revision, min: 1, max: 1_000)
    |> validate_length(:validator_profile, max: 240)
    |> validate_inclusion(:kind, @kinds)
    |> validate_inclusion(:verdict, @verdicts)
    |> ChangesetValidators.validate_digest(:subject_hash)
    |> ChangesetValidators.validate_map(:source_ref)
    |> ChangesetValidators.validate_map(:payload)
    |> assoc_constraint(:run)
    |> unique_constraint(:id, name: :run_evidence_pkey)
    |> unique_constraint([:run_id, :evidence_key])
    |> check_constraint(:kind, name: :run_evidence_kind_check)
    |> check_constraint(:verdict, name: :run_evidence_verdict_check)
    |> check_constraint(:subject_hash, name: :run_evidence_subject_hash_size)
    |> check_constraint(:source_ref, name: :run_evidence_payloads_are_objects)
  end

  def immutable_changeset(evidence, attrs) do
    evidence
    |> change()
    |> cast(attrs, [
      :run_id,
      :evidence_key,
      :kind,
      :subject_hash,
      :source_ref,
      :source_revision,
      :validator_profile,
      :verdict,
      :payload
    ])
    |> ChangesetValidators.reject_changes("run evidence")
  end
end

defmodule SymmetryControl.Goals.WorkOutcome do
  @moduledoc false
  use Ecto.Schema

  import Ecto.Changeset

  alias SymmetryControl.Goals.ChangesetValidators
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.JsonDocument
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Workspaces.WorkItem

  @dispositions ["accepted", "rejected"]

  @primary_key {:id, :binary_id, autogenerate: true}
  @foreign_key_type :binary_id
  schema "work_outcomes" do
    belongs_to(:goal, Goal)
    belongs_to(:work_item, WorkItem)
    belongs_to(:producing_task, Task)
    belongs_to(:producing_run, Run)
    belongs_to(:validation_task, Task)
    field(:goal_revision, :integer)
    field(:candidate_subject, JsonDocument)
    field(:subject_hash, :binary)
    field(:producing_result_id, Ecto.UUID)
    field(:evidence_ids, JsonDocument, default: [])
    field(:disposition, :string)
    field(:reason, :string)
    field(:decision_id, Ecto.UUID)

    timestamps(type: :utc_datetime_usec, updated_at: false)
  end

  def changeset(outcome, attrs) do
    outcome
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :work_item_id,
      :producing_task_id,
      :producing_run_id,
      :validation_task_id,
      :candidate_subject,
      :subject_hash,
      :producing_result_id,
      :evidence_ids,
      :disposition,
      :reason,
      :decision_id
    ])
    |> validate_required([
      :goal_id,
      :goal_revision,
      :work_item_id,
      :producing_task_id,
      :producing_run_id,
      :candidate_subject,
      :subject_hash,
      :producing_result_id,
      :evidence_ids,
      :disposition,
      :reason
    ])
    |> validate_number(:goal_revision, greater_than: 0)
    |> validate_length(:reason, min: 1, max: 4_000)
    |> validate_inclusion(:disposition, @dispositions)
    |> ChangesetValidators.validate_map(:candidate_subject)
    |> ChangesetValidators.validate_digest(:subject_hash)
    |> validate_evidence_ids()
    |> foreign_key_constraint(:goal_id, name: :work_outcomes_goal_revision_fkey)
    |> foreign_key_constraint(:work_item_id, name: :work_outcomes_work_item_ownership_fkey)
    |> foreign_key_constraint(:producing_task_id,
      name: :work_outcomes_producing_task_identity_fkey
    )
    |> foreign_key_constraint(:producing_run_id, name: :work_outcomes_producing_run_task_fkey)
    |> foreign_key_constraint(:validation_task_id,
      name: :work_outcomes_validation_task_identity_fkey
    )
    |> foreign_key_constraint(:decision_id, name: :work_outcomes_decision_identity_fkey)
    |> unique_constraint([:work_item_id, :goal_revision],
      name: :work_outcomes_one_accepted_per_revision
    )
    |> check_constraint(:disposition, name: :work_outcomes_disposition_check)
    |> check_constraint(:subject_hash, name: :work_outcomes_subject_hash_size)
    |> check_constraint(:evidence_ids, name: :work_outcomes_evidence_ids_array)
    |> check_constraint(:reason, name: :work_outcomes_reason_present)
  end

  def immutable_changeset(outcome, attrs) do
    outcome
    |> change()
    |> cast(attrs, [
      :goal_id,
      :goal_revision,
      :work_item_id,
      :producing_task_id,
      :producing_run_id,
      :validation_task_id,
      :candidate_subject,
      :subject_hash,
      :producing_result_id,
      :evidence_ids,
      :disposition,
      :reason,
      :decision_id
    ])
    |> ChangesetValidators.reject_changes("work outcome")
  end

  defp validate_evidence_ids(changeset) do
    validate_change(changeset, :evidence_ids, fn :evidence_ids, evidence_ids ->
      if is_list(evidence_ids) and Enum.all?(evidence_ids, &valid_uuid?/1),
        do: [],
        else: [evidence_ids: "must be an array of UUIDs"]
    end)
  end

  defp valid_uuid?(value) when is_binary(value), do: match?({:ok, _}, Ecto.UUID.cast(value))
  defp valid_uuid?(_value), do: false
end
