defmodule SymmetryControl.Archive.Dreaming.Worker do
  @moduledoc """
  Oban-scheduled per-project Dream run.

  Claim and input freeze happen in one short transaction; the model call runs
  outside every DB lock; commit re-fences ownership and serializes against
  quarantine.
  """

  use Oban.Worker, queue: :dreaming, max_attempts: 3

  alias SymmetryControl.Archive.Dreaming

  @impl Oban.Worker
  def perform(%Oban.Job{args: %{"project_id" => project_id}} = job) do
    owner = "oban:#{node()}:#{job.id}"

    case Dreaming.claim(project_id, owner: owner) do
      {:ok, claim} ->
        case Dreaming.model().propose(claim.prompt) do
          {:ok, proposal} ->
            case SymmetryControl.Archive.Dreaming.Commit.commit(
                   claim.claim_id,
                   claim.attempt_id,
                   owner,
                   proposal,
                   actual_spend_microusd: proposal["actual_spend_microusd"] || 0
                 ) do
              {:ok, _result} -> :ok
              {:error, reason} -> Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason)
            end

          {:error, reason} ->
            Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason)
        end

      {:error, :claim_held} ->
        :ok

      {:error, _reason} ->
        :ok
    end
  end
end
