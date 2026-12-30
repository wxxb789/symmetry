defmodule SymmetryControl.Worktrees.StopProof do
  @moduledoc """
  The exact four-field OS Stop Proof (`run_id`, `claim_id`, `os_mechanism`,
  `wait_stopped: true`) reported after `WaitStopped`.

  Pure value checks only. `SymmetryControl.Worktrees.Occupancy` records an accepted
  proof. A NoLaunchStop or an administrative stop is never a Stop Proof.
  """

  alias SymmetryControl.UUID

  @mechanisms ["windows_job_object", "linux_process_group", "systemd_scope"]

  @doc "Normalizes and validates the exact four-field StopProof; any other shape is an error."
  @spec normalize(term()) :: {:ok, map()} | :error
  def normalize(proof) when is_map(proof) do
    with 4 <- map_size(proof),
         {:ok, run_id} <- field(proof, "run_id"),
         {:ok, claim_id} <- field(proof, "claim_id"),
         {:ok, mechanism} <- field(proof, "os_mechanism"),
         {:ok, wait_stopped} <- field(proof, "wait_stopped"),
         true <- wait_stopped == true,
         true <- mechanism in @mechanisms,
         {:ok, run_id} <- UUID.cast(run_id),
         {:ok, claim_id} <- UUID.cast(claim_id) do
      {:ok,
       %{
         "run_id" => run_id,
         "claim_id" => claim_id,
         "os_mechanism" => mechanism,
         "wait_stopped" => true
       }}
    else
      _other -> :error
    end
  end

  def normalize(_proof), do: :error

  @spec valid?(term()) :: boolean()
  def valid?(proof), do: match?({:ok, _}, normalize(proof))

  @doc "True when `proof` is a valid Stop Proof naming exactly this Run and claim."
  @spec matches?(term(), term(), term()) :: boolean()
  def matches?(proof, run_id, claim_id) do
    case normalize(proof) do
      {:ok, normalized} -> normalized["run_id"] == run_id and normalized["claim_id"] == claim_id
      :error -> false
    end
  end

  defp field(map, key) do
    string_value = Map.fetch(map, key)
    atom_value = Map.fetch(map, String.to_atom(key))

    case {string_value, atom_value} do
      {{:ok, value}, :error} when not is_nil(value) -> {:ok, value}
      {:error, {:ok, value}} when not is_nil(value) -> {:ok, value}
      _other -> :error
    end
  end
end
