defmodule SymmetryControl.Archive.Dreaming.Worker do
  @moduledoc """
  Oban-scheduled per-project Dream run.

  Claim and input freeze happen in one short transaction; immediately before
  model dispatch `Dreaming.prepare_dispatch/1` rehydrates and revalidates the
  frozen snapshot against quarantine so a quarantined turn never leaves the
  control plane. Actual model spend is settled on `dream_claim_attempts` on
  every model outcome regardless of whether commit succeeds or loses a lease.
  """

  use Oban.Worker, queue: :dreaming, max_attempts: 3

  alias SymmetryControl.Archive.Dreaming
  alias SymmetryControl.Archive.Dreaming.Commit

  @impl Oban.Worker
  def perform(%Oban.Job{args: %{"project_id" => project_id}} = job) do
    owner = "oban:#{node()}:#{job.id}"

    case Dreaming.claim(project_id, owner: owner) do
      {:ok, claim} ->
        execute_claim(claim, owner)

      {:error, :claim_held} ->
        :ok

      {:error, _reason} ->
        :ok
    end
  end

  defp execute_claim(claim, owner) do
    case Dreaming.prepare_dispatch(claim) do
      {:ok, validated_prompt} ->
        case Dreaming.model().propose(validated_prompt) do
          {:ok, proposal} ->
            spend = extract_spend(proposal, claim.reserved_budget_microusd)
            Dreaming.settle_spend(claim.attempt_id, spend)

            case Commit.commit(
                   claim.claim_id,
                   claim.attempt_id,
                   owner,
                   proposal,
                   actual_spend_microusd: spend
                 ) do
              {:ok, _result} ->
                :ok

              {:error, reason} ->
                Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: spend)
            end

          {:error, {:spend, spend, reason}} when is_integer(spend) ->
            Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: max(spend, 0))

          {:error, reason} ->
            # Model call was attempted but failed without usage metadata; charge reserved attempt budget.
            spend = if reason == :model_not_configured, do: 0, else: claim.reserved_budget_microusd
            Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: spend)
        end

      {:error, reason} ->
        # Aborted before model dispatch; zero model spend.
        Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: 0)
    end
  end

  defp extract_spend(proposal, reserved_budget) when is_map(proposal) do
    cond do
      is_integer(proposal["actual_spend_microusd"]) and proposal["actual_spend_microusd"] > 0 ->
        proposal["actual_spend_microusd"]

      is_map(proposal["usage"]) ->
        estimate_usage_microusd(proposal["usage"], reserved_budget)

      true ->
        # If the provider returned no cost/usage accounting, conservatively book the reservation.
        reserved_budget
    end
  end

  defp extract_spend(_proposal, reserved_budget), do: reserved_budget

  defp estimate_usage_microusd(usage, fallback) do
    input_tokens = usage["prompt_tokens"] || usage["input_tokens"] || 0
    output_tokens = usage["completion_tokens"] || usage["output_tokens"] || 0

    if is_integer(input_tokens) and is_integer(output_tokens) and input_tokens + output_tokens > 0 do
      # Conservative blended rate ($3 / 1M input + $15 / 1M output in microUSD)
      input_tokens * 3 + output_tokens * 15
    else
      fallback
    end
  end
end
