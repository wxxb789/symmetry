defmodule SymmetryControl.Worktrees.RunStops do
  @moduledoc "Immutable physical stop evidence, keyed by run and launch incarnation."

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @proof_fields ~w(wait_stopped os_mechanism launch_id receipt_id)

  @doc "Requires every incarnation field on the switch stop proof to equal its authoritative fence."
  def full_fence_match?(%{} = proof, %{} = fence) do
    match?({:ok, _}, UUID.cast(fence["claim_id"])) and
      is_integer(fence["generation"]) and fence["generation"] > 0 and
      is_integer(fence["runtime_epoch"]) and fence["runtime_epoch"] >= 0 and
      Enum.all?(~w(claim_id generation runtime_epoch), &(proof[&1] === fence[&1])) and
      Enum.all?(~w(owner_session_id launch_id receipt_id), fn field ->
        value = fence[field]
        is_binary(value) and value != "" and proof[field] == value
      end)
  end

  def full_fence_match?(_proof, _fence), do: false

  @doc "Builds the common digest input after validating redundant proof fields against the fence."
  def evidence(run_id, fence, proof) do
    %{
      "run_id" => run_id,
      "launch_id" => Map.fetch!(fence, "launch_id"),
      "fence" => fence,
      "stop_proof" => Map.take(proof, @proof_fields)
    }
  end

  @doc "Checks the immutable fact and, if this is not a live ownership decision, retained historical variants."
  def replay!(worktree_id, evidence, historical?) do
    %{"run_id" => run_id, "launch_id" => launch_id, "fence" => %{"receipt_id" => receipt_id}} = evidence
    digest = CanonicalJson.sha256(evidence)
    current = current_replay(worktree_id, run_id, launch_id, digest)

    if current do
      true
    else
      historical = if historical?, do: historical_release_replay(worktree_id, run_id, launch_id, receipt_id, digest)

      case {current, historical} do
        {_, true} -> true
        {nil, nil} -> false
        _ -> Repo.rollback(:idempotency_conflict)
      end
    end
  end

  defp historical_release_replay(worktree_id, run_id, launch_id, receipt_id, digest) do
    Repo.one(
      from(s in "run_stops_legacy",
        where: s.run_id == type(^run_id, :binary_id) and s.launch_id == ^launch_id,
        select:
          fragment(
            "bool_or(? = ? AND ? = ? AND ? = ?)",
            s.worktree_id,
            type(^worktree_id, :binary_id),
            s.receipt_id,
            ^receipt_id,
            s.release_digest,
            type(^digest, :binary)
          )
      )
    )
  end

  @doc "Matches the exact historical switch-stop receipt, not a release or another switch's proof."
  def historical_switch_replay?(switch_id, worktree_id, run_id, fence, body) do
    proof = body["stop_proof"]

    if full_fence_match?(proof, fence) do
      source = "switch:" <> switch_id
      launch_id = fence["launch_id"]
      receipt_id = fence["receipt_id"]
      digest = CanonicalJson.sha256(body)

      Repo.exists?(
        from(s in "run_stops_legacy",
          where:
            s.run_id == type(^run_id, :binary_id) and s.launch_id == ^launch_id and s.receipt_id == ^receipt_id and
              s.source == ^source and s.worktree_id == type(^worktree_id, :binary_id) and
              s.stop_proof == type(^proof, :map) and s.switch_body_digest == type(^digest, :binary)
        )
      )
    else
      false
    end
  end

  @doc "Verifies a switch replay against its immutable fact when one exists."
  def verify_switch_replay!(worktree_id, run_id, %{"launch_id" => launch_id} = fence, proof) when is_binary(launch_id) do
    if full_fence_match?(proof, fence) do
      digest = CanonicalJson.sha256(evidence(run_id, fence, proof))

      case current_replay(worktree_id, run_id, launch_id, digest) do
        true -> true
        nil -> false
        false -> Repo.rollback(:idempotency_conflict)
      end
    else
      if stopped?(run_id, launch_id), do: Repo.rollback(:idempotency_conflict)
      false
    end
  end

  def verify_switch_replay!(_worktree_id, _run_id, _fence, _proof), do: false

  defp current_replay(worktree_id, run_id, launch_id, digest) do
    Repo.one(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id) and s.launch_id == ^launch_id,
        select: s.worktree_id == type(^worktree_id, :binary_id) and s.proof_sha256 == type(^digest, :binary)
      )
    )
  end

  @doc "Records newly authorized evidence in the same transaction as releasing its claim."
  def insert!(worktree_id, evidence) do
    Repo.insert_all("run_stops", [
      %{
        run_id: UUID.dump!(evidence["run_id"]),
        launch_id: evidence["launch_id"],
        worktree_id: UUID.dump!(worktree_id),
        fence: evidence["fence"],
        stop_proof: evidence["stop_proof"],
        proof_sha256: CanonicalJson.sha256(evidence),
        accepted_at: Clock.now()
      }
    ])

    :ok
  end

  def stopped?(run_id, launch_id) do
    Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id) and s.launch_id == ^launch_id))
  end

  @doc "True when any accepted stop fact exists for the run, regardless of launch incarnation."
  def stopped?(run_id) do
    Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id)))
  end

  @doc "A run-only target has no physical proof seam and remains fail-closed."
  def pause_blocked?(%{pausing_until_stop_of_run_id: nil}), do: false
  def pause_blocked?(%{pausing_until_stop_of_launch_id: nil}), do: true

  def pause_blocked?(task), do: not stopped?(task.pausing_until_stop_of_run_id, task.pausing_until_stop_of_launch_id)

  @doc "SQL equivalent of the derived pause guard for the cutover inventory."
  defmacro pause_blocked(run_id, launch_id) do
    quote do
      not is_nil(unquote(run_id)) and
        not fragment(
          "EXISTS (SELECT 1 FROM run_stops s WHERE s.run_id = ? AND s.launch_id = ?)",
          unquote(run_id),
          unquote(launch_id)
        )
    end
  end

  def stopped_on_worktree?(run_id, worktree_id) do
    Repo.exists?(
      from(s in "run_stops",
        where: s.run_id == type(^run_id, :binary_id) and s.worktree_id == type(^worktree_id, :binary_id)
      )
    )
  end
end
