defmodule SymmetryControl.Repo.Migrations.DreamInFlightAndRemediation do
  @moduledoc """
  Goal 0014B Round 4:
  - P1-5: Explicit atomic point-of-no-return admission states on
    `dream_claim_attempts` (`in_flight`, `quarantine_pending_abort`, `admitted_at`)
    so pre-admission quarantine revokes cleanly (`revoked`) and post-admission
    quarantine marks `quarantine_pending_abort` without misrepresenting an
    already-admitted egress call as revoked pre-egress.
  - P2-6: Durable `quarantine_remediations` outbox table written inside the
    core redaction transaction so a crash after redaction commit NEVER loses
    credential rotation / lease revocation work.
  """

  use Ecto.Migration

  def up do
    drop constraint(:dream_claim_attempts, :dream_claim_attempts_dispatch_state_check)

    alter table(:dream_claim_attempts) do
      add :admitted_at, :timestamptz
    end

    create constraint(:dream_claim_attempts, :dream_claim_attempts_dispatch_state_check,
             check:
               "dispatch_state IN ('claimed', 'dispatching', 'in_flight', 'quarantine_pending_abort', 'revoked', 'completed')"
           )

    create table(:quarantine_remediations, primary_key: false) do
      add :id, :binary_id, primary_key: true
      add :team_id, :binary_id, null: false
      add :affected_project_ids, {:array, :binary_id}, null: false, default: []
      add :turn_ids, {:array, :binary_id}, null: false, default: []
      add :credential_ids, {:array, :binary_id}, null: false, default: []
      add :status, :string, null: false, default: "pending"
      add :flagged_credential_ids, {:array, :binary_id}, null: false, default: []
      add :revoked_lease_count, :integer, null: false, default: 0
      add :completed_at, :timestamptz
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create constraint(:quarantine_remediations, :quarantine_remediations_status_check,
             check: "status IN ('pending', 'completed')"
           )

    create index(:quarantine_remediations, [:status, :inserted_at],
             where: "status = 'pending'",
             name: :quarantine_remediations_pending_idx
           )
  end

  def down do
    drop table(:quarantine_remediations)

    drop constraint(:dream_claim_attempts, :dream_claim_attempts_dispatch_state_check)

    alter table(:dream_claim_attempts) do
      remove :admitted_at
    end

    create constraint(:dream_claim_attempts, :dream_claim_attempts_dispatch_state_check,
             check: "dispatch_state IN ('claimed', 'dispatching', 'revoked', 'completed')"
           )
  end
end
