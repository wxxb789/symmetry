defmodule SymmetryControl.Execution.ForfeitWorker do
  @moduledoc """
  Durable Oban recovery worker for an authorized instance forfeit.

  The revocation transaction writes the pending `(instance_id, revoke_epoch)` ledger row and
  enqueues this worker in the same transaction, while the caller also settles immediately.
  Both paths use the same idempotent settlement, so a crash between revocation and settlement
  is resumed without a second authority command.
  """

  use Oban.Worker, queue: :runs, max_attempts: 10

  alias SymmetryControl.Execution.Forfeit

  @impl Oban.Worker
  def perform(%Oban.Job{
        args: %{
          "instance_id" => instance_id,
          "revoke_epoch" => revoke_epoch,
          "authority_user_id" => authority_user_id,
          "declared_lost" => declared_lost
        }
      })
      when is_binary(instance_id) and is_integer(revoke_epoch) and is_binary(authority_user_id) and
             is_boolean(declared_lost) do
    case Forfeit.settle_instance(instance_id, revoke_epoch, authority_user_id, declared_lost) do
      {:ok, _receipt} -> :ok
      {:error, :not_found} -> {:discard, :not_found}
      {:error, :stale_revoke_epoch} -> {:discard, :stale_revoke_epoch}
      {:error, reason} -> {:error, reason}
    end
  end

  def perform(%Oban.Job{args: args}), do: {:discard, {:invalid_args, args}}
end
