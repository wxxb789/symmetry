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
        :telemetry.execute(
          [:symmetry_control, :archive, :dreaming, :before_egress],
          %{count: 1},
          %{claim_id: claim.claim_id, claim_attempt_id: claim.attempt_id}
        )

        case Dreaming.admit_dispatch_egress(claim.claim_id, claim.attempt_id, owner, claim.orient_revisions) do
          :ok ->
            :telemetry.execute(
              [:symmetry_control, :archive, :dreaming, :after_admission],
              %{count: 1},
              %{claim_id: claim.claim_id, claim_attempt_id: claim.attempt_id}
            )

            dispatch_model(claim, owner, validated_prompt)

          {:error, reason} ->
            # Revoked before model egress; zero model spend.
            Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: 0)
        end

      {:error, reason} ->
        # Aborted before model dispatch; zero model spend.
        Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: 0)
    end
  end

  defp dispatch_model(claim, owner, validated_prompt) do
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
        # Never book less than the conservative worst-case reservation when a
        # provider call failed mid-flight unless explicitly zero-call preflight (`spend == 0`).
        booked = if spend == 0, do: 0, else: max(spend, claim.reserved_budget_microusd)
        Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: booked)

      {:error, reason} ->
        # Model call was attempted but failed without verified usage; charge full reserved ceiling.
        spend = if reason == :model_not_configured, do: 0, else: claim.reserved_budget_microusd
        Dreaming.fail(claim.claim_id, claim.attempt_id, owner, reason, actual_spend_microusd: spend)
    end
  end

  # Never allow unverified/missing provider usage to release the reservation below
  # the conservative worst-case ceiling. Only verified usage (`usage_verified == true`
  # computed from trusted token counts with configured worst-case rates) can settle
  # below the worst-case reservation; if actual spend exceeds the reservation, book
  # the higher actual spend.
  defp extract_spend(proposal, reserved_budget) when is_map(proposal) do
    verified_usage_spend =
      if proposal["usage_verified"] == true and is_map(proposal["usage"]) do
        estimate_usage_microusd(proposal["usage"])
      end

    reported_charge =
      if is_integer(proposal["actual_spend_microusd"]) and proposal["actual_spend_microusd"] > 0 do
        proposal["actual_spend_microusd"]
      end

    cond do
      is_integer(verified_usage_spend) and verified_usage_spend > 0 and is_integer(reported_charge) ->
        # NEVER settle a lower token estimate when a higher provider charge was reported.
        max(reported_charge, verified_usage_spend)

      is_integer(verified_usage_spend) and verified_usage_spend > 0 ->
        verified_usage_spend

      is_integer(reported_charge) ->
        max(reported_charge, reserved_budget)

      is_map(proposal["usage"]) ->
        case estimate_usage_microusd(proposal["usage"]) do
          est when is_integer(est) and est > 0 -> max(est, reserved_budget)
          _ -> reserved_budget
        end

      true ->
        reserved_budget
    end
  end

  defp extract_spend(_proposal, reserved_budget), do: reserved_budget

  defp estimate_usage_microusd(usage) do
    input_tokens = usage["prompt_tokens"] || usage["input_tokens"] || 0
    output_tokens = usage["completion_tokens"] || usage["output_tokens"] || 0

    if is_integer(input_tokens) and is_integer(output_tokens) and input_tokens + output_tokens > 0 do
      {in_rate, out_rate} = Dreaming.worst_case_rates()
      input_tokens * in_rate + output_tokens * out_rate
    end
  end
end
