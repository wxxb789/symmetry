defmodule SymmetryControl.Gdd.ReceiptValidation do
  @moduledoc """
  Unified receipt validator shared by `Intents.record_receipt/3`, `Intents.reconcile/4`,
  and `Runs.record_effect_receipt/3`.

  Rejects empty `{}` receipts and bare booleans on positive outcomes:

  - `publish` positive states require provider identity, observed `head_oid == subject_commit_oid`,
    positive `pr_number`, and `verified_head_oid == true` or `verified_source_ref == true`.
  - `review` / `gates` / `implement` / `simplify` positive states require `subject_commit_oid`
    or `verified_head_oid` matching the intent's exact `subject_commit_oid` plus non-empty
    stage proof (`outcome` / `passed` / `findings` / `provider`).
  """

  @positive_states ~w(succeeded already_issued)

  @spec validate(String.t(), String.t(), String.t(), term()) :: :ok | {:error, atom()}
  def validate(_stage, _state, _subject_oid, receipt) when not is_map(receipt), do: {:error, :invalid_receipt}

  def validate("publish", state, subject_oid, receipt) when state in @positive_states do
    provider = Map.get(receipt, "provider")
    outcome = Map.get(receipt, "outcome")
    pr_number = Map.get(receipt, "pr_number")
    head_oid = Map.get(receipt, "head_oid")
    verified? = Map.get(receipt, "verified_head_oid") == true or Map.get(receipt, "verified_source_ref") == true

    cond do
      provider not in ["github", "azure_devops"] ->
        {:error, :unverified_readback}

      outcome not in ["created", "updated", "found"] ->
        {:error, :unverified_readback}

      not (is_integer(pr_number) and pr_number >= 1) ->
        {:error, :unverified_readback}

      not verified? ->
        {:error, :unverified_readback}

      head_oid != subject_oid ->
        {:error, :head_oid_mismatch}

      true ->
        :ok
    end
  end

  def validate(stage, state, subject_oid, receipt)
      when stage in ["implement", "simplify", "review", "gates"] and state in @positive_states do
    observed_oid =
      Map.get(receipt, "verified_head_oid") || Map.get(receipt, "head_oid") || Map.get(receipt, "subject_commit_oid")

    cond do
      map_size(receipt) == 0 ->
        {:error, :invalid_receipt}

      not stage_positive_proof?(stage, receipt) ->
        {:error, :unverified_readback}

      observed_oid != subject_oid ->
        {:error, :head_oid_mismatch}

      true ->
        :ok
    end
  end

  def validate(_stage, "aborted_before_send", _subject_oid, receipt) when is_map(receipt) do
    aborted_phase = Map.get(receipt, "aborted_phase")
    outcome = Map.get(receipt, "outcome")
    detail = Map.get(receipt, "detail")

    valid_phase? =
      aborted_phase in ["pre_push", "pre_post", "preflight", "journal_error", "auth_blocked", "credential_error"]

    valid_outcome? =
      outcome in ["aborted_before_send", "rejected", "human_confirmation_required", "transport_failed"]

    if map_size(receipt) > 0 and valid_phase? and valid_outcome? and is_binary(detail) and
         String.trim(detail) != "" do
      :ok
    else
      {:error, :unverified_readback}
    end
  end

  def validate(_stage, _state, _subject_oid, receipt) when is_map(receipt), do: :ok

  # P1-02: Strict stage-specific positive proof; `review` ALWAYS requires explicit
  # `verdict == "approved"` (NEVER accepting bare `passed: true` or `outcome: "clean"`).
  defp stage_positive_proof?("review", receipt) do
    Map.get(receipt, "verdict") == "approved"
  end

  defp stage_positive_proof?("gates", receipt) do
    # P1-01: Require BOTH `passed == true` AND `outcome == "passed"` (NOT `OR`!)
    # so a JSON result with `passed: false` can never slip past via a defaulted outcome.
    Map.get(receipt, "passed") == true and Map.get(receipt, "outcome") == "passed"
  end

  defp stage_positive_proof?(stage, receipt) when stage in ["implement", "simplify"] do
    Map.get(receipt, "passed") == true or
      Map.get(receipt, "outcome") in ["passed", "created", "clean"]
  end
end
