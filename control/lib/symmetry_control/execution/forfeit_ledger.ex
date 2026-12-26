defmodule SymmetryControl.Execution.ForfeitLedger do
  @moduledoc """
  Durable `(instance_id, revoke_epoch)` ledger intent and settlement locks.

  Revocation records the pending intent row and its recovery job inside the revocation
  transaction. Settlement locks the ledger row before taking the canonical scope locks, so
  replay, immediate settlement, worker recovery, and re-enrollment preparation serialize on
  one fact and cannot double-settle or skip a pending revocation.
  """

  import Ecto.Query

  alias SymmetryControl.Execution.ForfeitWorker
  alias SymmetryControl.Repo

  @spec record_pending!(binary(), non_neg_integer(), binary(), boolean(), DateTime.t()) :: :ok
  def record_pending!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now) do
    insert_intent!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now)

    args = %{
      "instance_id" => Ecto.UUID.load!(instance_uuid),
      "revoke_epoch" => revoke_epoch,
      "authority_user_id" => Ecto.UUID.load!(authority_uuid),
      "declared_lost" => declared_lost?
    }

    case args |> ForfeitWorker.new() |> Oban.insert() do
      {:ok, _job} -> :ok
      {:error, reason} -> Repo.rollback({:forfeit_enqueue_failed, reason})
    end
  end

  @spec ensure_and_lock!(binary(), non_neg_integer(), binary(), boolean(), DateTime.t()) :: map()
  def ensure_and_lock!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now) do
    insert_intent!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now)

    Repo.one!(
      from(f in "instance_forfeits",
        where: f.instance_id == ^instance_uuid and f.revoke_epoch == ^revoke_epoch,
        select: %{
          revoke_epoch: f.revoke_epoch,
          authority_user_id: f.authority_user_id,
          declared_lost: f.declared_lost,
          forfeited_runs: f.forfeited_runs,
          administrative_stops: f.administrative_stops,
          preserved_terminals: f.preserved_terminals,
          recorded_at: f.recorded_at,
          settled_at: f.settled_at
        },
        lock: "FOR UPDATE"
      )
    )
  end

  @spec mark_settled!(binary(), non_neg_integer(), map(), DateTime.t()) :: :ok
  def mark_settled!(instance_uuid, revoke_epoch, state, now) do
    {1, _rows} =
      Repo.update_all(
        from(f in "instance_forfeits",
          where: f.instance_id == ^instance_uuid and f.revoke_epoch == ^revoke_epoch
        ),
        set: [
          forfeited_runs: state.forfeited_runs,
          administrative_stops: state.administrative_stops,
          preserved_terminals: state.preserved_terminals,
          settled_at: now
        ]
      )

    :ok
  end

  defp insert_intent!(instance_uuid, revoke_epoch, authority_uuid, declared_lost?, now) do
    Repo.insert_all(
      "instance_forfeits",
      [
        %{
          instance_id: instance_uuid,
          revoke_epoch: revoke_epoch,
          authority_user_id: authority_uuid,
          declared_lost: declared_lost?,
          forfeited_runs: 0,
          administrative_stops: 0,
          preserved_terminals: 0,
          recorded_at: now,
          settled_at: nil
        }
      ],
      on_conflict: :nothing
    )

    :ok
  end
end
