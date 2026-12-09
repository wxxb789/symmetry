defmodule SymmetryControl.Repo.Migrations.ArchiveReviewHardening do
  @moduledoc """
  Goal 0014B Round 1A hardening:
  - Durable `(instance_id, batch_id)` ingest receipts with canonical request body digest
  - Stable source-to-Control incarnation mapping per session
  - Explicit `memory_revisions.disposition` for human review lifecycle
  - `collected_turns` truncation metadata fields
  - `team_credential_leases` / `team_credential_alerts` for matched credential rotation remediation
  """

  use Ecto.Migration

  def change do
    create table(:collected_ingest_receipts, primary_key: false) do
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :batch_id, :uuid, null: false, primary_key: true
      add :request_body_sha256, :binary, null: false
      add :response_json, :map, null: false
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create constraint(:collected_ingest_receipts, :collected_ingest_receipts_sha_check,
             check: "octet_length(request_body_sha256) = 32"
           )

    create table(:collected_session_incarnations, primary_key: false) do
      add :session_id, references(:collected_sessions, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :source_incarnation_seq, :integer, null: false, primary_key: true
      add :control_incarnation_seq, :integer, null: false
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create constraint(:collected_session_incarnations, :collected_session_incarnations_pos_check,
             check: "source_incarnation_seq > 0 AND control_incarnation_seq > 0"
           )

    alter table(:collected_turns) do
      add :content_truncated, :boolean, null: false, default: false
      add :omitted_bytes, :integer, null: false, default: 0
    end

    create constraint(:collected_turns, :collected_turns_omitted_bytes_check,
             check: "omitted_bytes >= 0"
           )

    alter table(:memory_revisions) do
      add :disposition, :string, null: false, default: "proposed"
    end

    create constraint(:memory_revisions, :memory_revisions_disposition_check,
             check: "disposition IN ('proposed', 'approved', 'rejected', 'superseded')"
           )

    execute """
            UPDATE memory_revisions
            SET disposition = 'approved'
            WHERE human_verified = true
            """,
            ""

    create table(:team_credential_grants, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :team_credential_id, references(:team_credentials, type: :uuid, on_delete: :delete_all),
        null: false,
        primary_key: true

      add :granted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create index(:team_credential_grants, [:team_credential_id])

    create table(:operator_alerts, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :team_id, references(:teams, type: :uuid, on_delete: :delete_all), null: false
      add :project_id, references(:projects, type: :uuid, on_delete: :nilify_all)
      add :kind, :string, null: false
      add :payload, :map, null: false, default: fragment("'{}'::jsonb")
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create index(:operator_alerts, [:team_id, :inserted_at])
  end
end
