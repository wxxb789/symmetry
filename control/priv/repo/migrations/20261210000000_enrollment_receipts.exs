defmodule SymmetryControl.Repo.Migrations.EnrollmentReceipts do
  use Ecto.Migration

  def change do
    create table(:enrollment_receipts, primary_key: false) do
      add :id, :uuid, primary_key: true, default: fragment("uuidv7()")
      add :proof_sha256, :binary, null: false
      add :enrolling_user_id, references(:users, type: :uuid, on_delete: :delete_all), null: false
      add :instance_id, references(:instances, type: :uuid, on_delete: :delete_all), null: false
      add :issued_token_ciphertext, :binary, null: false
      add :proof_expires_at, :timestamptz, null: false
      add :inserted_at, :timestamptz, null: false, default: fragment("now()")
    end

    create unique_index(:enrollment_receipts, [:proof_sha256])
    create index(:enrollment_receipts, [:enrolling_user_id, :inserted_at])
  end
end
