defmodule SymmetryControl.Repo.Migrations.TerminalRunAndRequestStates do
  use Ecto.Migration

  def up do
    create constraint(:runs, :runs_state_check,
             check:
               "state IN ('claimed', 'running', 'stopping', 'succeeded', 'failed', 'stopped')"
           )

    create constraint(:execution_requests, :execution_requests_state_check,
             check:
               "state IN ('pending', 'running', 'applied', 'superseded', 'done', 'held_for_human')"
           )
  end

  def down do
    drop constraint(:execution_requests, :execution_requests_state_check)
    drop constraint(:runs, :runs_state_check)
  end
end
