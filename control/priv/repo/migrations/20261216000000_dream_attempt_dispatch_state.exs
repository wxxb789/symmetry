defmodule SymmetryControl.Repo.Migrations.DreamAttemptDispatchState do
  @moduledoc """
  Goal 0014B Round 3A: explicit pre-dispatch admission/revocation boundary on
  `dream_claim_attempts` (`dispatch_state` + `dispatched_at`) so Quarantine
  can atomically revoke an in-flight attempt before model egress without
  holding DB locks over network I/O.
  """

  use Ecto.Migration

  def change do
    alter table(:dream_claim_attempts) do
      add :dispatch_state, :string, null: false, default: "claimed"
      add :dispatched_at, :timestamptz
    end

    create constraint(:dream_claim_attempts, :dream_claim_attempts_dispatch_state_check,
             check: "dispatch_state IN ('claimed', 'dispatching', 'revoked', 'completed')"
           )
  end
end
