defmodule SymmetryControl.Archive.Dreaming.WorkerTest do
  # async: false because the Dream config is application env.
  use SymmetryControl.DataCase, async: false

  alias SymmetryControl.Archive.Dreaming.Worker
  alias SymmetryControl.ArchiveWorld

  @rates [worst_case_input_microusd_per_token: 2, worst_case_output_microusd_per_token: 3]

  # Runs one Dream job over a fresh project and returns its only attempt.
  defp run(result) do
    world = ArchiveWorld.new()
    ArchiveWorld.session!(world, ["evidence"])

    stub = fn prompt ->
      claim = %{turns: Enum.map(prompt["turns"], &Map.take(&1, ["turn_id", "content_text"]))}
      result.(ArchiveWorld.proposal(claim, "note", "evidence"))
    end

    ArchiveWorld.dream_env(@rates ++ [stub: stub])
    assert Worker.perform(%Oban.Job{id: 1, args: %{"project_id" => world.project_id}}) == :ok

    %{id: claim_id, state: state} = row!("dream_batch_claims", project_id: world.project_id)
    attempt = row!("dream_claim_attempts", dream_batch_id: claim_id)
    notes = count("memory_notes", project_id: world.project_id)
    %{state: state, spend: attempt.actual_spend_microusd, reserved: attempt.reserved_budget_microusd, notes: notes}
  end

  test "a proposal is committed and settles the higher of reported and recomputed spend" do
    usage = %{"prompt_tokens" => 100, "completion_tokens" => 50}
    verified = %{"usage" => usage, "usage_verified" => true}

    for {reported, expected} <- [{10, 350}, {900, 900}] do
      extra = Map.put(verified, "actual_spend_microusd", reported)

      assert %{state: "succeeded", notes: 1, spend: ^expected} =
               run(&{:ok, Map.merge(&1, extra)})
    end
  end

  test "unverified or failed calls never settle below the reservation" do
    outcomes = [
      {fn proposal -> {:ok, Map.put(proposal, "actual_spend_microusd", 10)} end, "succeeded", :reserved},
      {fn _ -> {:error, :timeout} end, "failed", :reserved},
      {fn _ -> {:error, {:spend, 1, :invalid_model_json}} end, "failed", :reserved},
      {fn _ -> {:error, {:spend, 0, :cost_limit_exceeded}} end, "failed", 0},
      {fn _ -> {:error, :model_not_configured} end, "failed", 0}
    ]

    for {result, state, expected} <- outcomes do
      attempt = run(result)
      expected = if expected == :reserved, do: attempt.reserved, else: expected
      assert {attempt.state, attempt.spend} == {state, expected}
    end
  end
end
