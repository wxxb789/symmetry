defmodule SymmetryControl.Repo.Migrations.TurnReceipts do
  use Ecto.Migration

  def up do
    create table(:turn_receipts, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :delete_all),
        primary_key: true,
        null: false

      add :turn_id, :text, primary_key: true, null: false
      add :status, :string, null: false
      add :closed_reason, :string
      add :start_request_sha256, :binary
      add :start_receipt, :map
      add :publish_request_sha256, :binary
      add :publish_receipt, :map
      add :hold_request_sha256, :binary
      add :hold_receipt, :map
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
      add :updated_at, :timestamptz, null: false, default: fragment("now()")
    end

    create constraint(:turn_receipts, :turn_receipts_status_check,
             check: "status IN ('open', 'closed')"
           )

    create constraint(:turn_receipts, :turn_receipts_closed_reason_check,
             check:
               "closed_reason IS NULL OR closed_reason IN ('published', 'held', 'terminal', 'switched', 'expired', 'forfeited')"
           )

    create constraint(:turn_receipts, :turn_receipts_single_result_check,
             check: "publish_receipt IS NULL OR hold_receipt IS NULL"
           )

    create constraint(:turn_receipts, :turn_receipts_closed_has_reason_check,
             check: "status = 'open' OR closed_reason IS NOT NULL"
           )
  end

  def down do
    drop table(:turn_receipts)
  end
end
