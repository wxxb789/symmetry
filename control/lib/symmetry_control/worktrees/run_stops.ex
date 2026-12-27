defmodule SymmetryControl.Worktrees.RunStops do
  @moduledoc """
  Immutable physical stop evidence and fenced no-launch facts.

  New `run_stops` rows are keyed by the immutable `(run_id, claim_id)` incarnation
  (`launch_id` stores `claim_id` in the legacy primary-key slot; historical rows keep
  their original launch/receipt values). `run_no_launch_stops` is a separate immutable
  fact for verified never-started attempts and is never `WaitStopped` evidence or a
  switch I4 seed.
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @mechanisms ["windows_job_object", "linux_process_group", "systemd_scope"]

  @doc "Normalizes and validates the exact four-field StopProof; rejects retired spellings."
  @spec normalize_proof(term()) :: {:ok, map()} | :error
  def normalize_proof(proof) when is_map(proof) do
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

  def normalize_proof(_proof), do: :error

  @spec valid_proof?(term()) :: boolean()
  def valid_proof?(proof), do: match?({:ok, _}, normalize_proof(proof))

  @spec proof_matches?(term(), term(), term()) :: boolean()
  def proof_matches?(proof, run_id, claim_id) do
    case normalize_proof(proof) do
      {:ok, normalized} -> normalized["run_id"] == run_id and normalized["claim_id"] == claim_id
      :error -> false
    end
  end

  @doc "Canonical digest input for one immutable new-Run stop fact."
  def evidence(run_id, claim_id, worktree_id, proof) do
    %{
      "run_id" => run_id,
      "claim_id" => claim_id,
      "worktree_id" => worktree_id,
      "stop_proof" => proof
    }
  end

  @doc "Creates the one immutable stop fact for a new Run."
  def insert_stop!(worktree_id, run_id, claim_id, proof, lock_version) when is_map(proof) do
    evidence = evidence(run_id, claim_id, worktree_id, proof)

    Repo.insert_all("run_stops", [
      %{
        run_id: UUID.dump!(run_id),
        launch_id: claim_id,
        worktree_id: UUID.dump!(worktree_id),
        fence: %{"claim_id" => claim_id, "release_lock_version" => lock_version},
        stop_proof: proof,
        proof_sha256: CanonicalJson.sha256(evidence),
        accepted_at: Clock.now()
      }
    ])

    :ok
  end

  @doc "Classifies an exact replay or a conflicting proof for an existing Run stop fact."
  @spec match_stop(term(), term(), term(), map()) :: :none | {:replay, integer()} | :conflict
  def match_stop(worktree_id, run_id, claim_id, proof) do
    rows =
      Repo.all(
        from(s in "run_stops",
          where: s.run_id == type(^run_id, :binary_id),
          select: %{worktree_id: s.worktree_id, fence: s.fence, proof_sha256: s.proof_sha256}
        )
      )

    case rows do
      [] ->
        :none

      [row] ->
        digest = CanonicalJson.sha256(evidence(run_id, claim_id, worktree_id, proof))

        if row.worktree_id == UUID.dump!(worktree_id) and row.proof_sha256 == digest do
          {:replay, replay_lock_version(row.fence)}
        else
          :conflict
        end

      _multiple ->
        :conflict
    end
  end

  @doc "Reads the stored proof for an already accepted stop fact."
  def stored_proof(run_id) do
    Repo.one(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id), select: s.stop_proof))
  end

  @doc "True when any accepted WaitStopped fact exists for the run."
  def stopped?(run_id) do
    Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id)))
  end

  @doc "True when the accepted WaitStopped fact matches this claim identity (new 0049b rows)."
  def stopped?(run_id, claim_id) when is_binary(claim_id) do
    Repo.exists?(
      from(s in "run_stops",
        where:
          s.run_id == type(^run_id, :binary_id) and
            fragment("?->>'claim_id' = ?", s.stop_proof, ^claim_id)
      )
    )
  end

  def stopped?(_run_id, _claim_id), do: false

  @doc """
  A run-only target or a legacy launch target without a matching new claim_id fact
  remains fail-closed until 0049c replaces stored pause targets with derived barriers.
  """
  def pause_blocked?(%{pausing_until_stop_of_run_id: nil}), do: false
  def pause_blocked?(%{pausing_until_stop_of_launch_id: nil}), do: true

  def pause_blocked?(task) do
    run_id = task.pausing_until_stop_of_run_id
    claim_id = task.pausing_until_stop_of_launch_id

    not (stopped?(run_id, claim_id) or no_launch_stopped?(run_id, claim_id))
  end

  defp no_launch_stopped?(run_id, claim_id) do
    with {:ok, run_uuid} <- UUID.cast(run_id),
         {:ok, claim_uuid} <- UUID.cast(claim_id) do
      Repo.exists?(
        from(f in "run_no_launch_stops",
          where:
            f.run_id == type(^run_uuid, :binary_id) and
              f.claim_id == type(^claim_uuid, :binary_id)
        )
      )
    else
      _other -> false
    end
  end

  @doc "SQL equivalent of the pause guard using the stop proof's claim_id."
  defmacro pause_blocked(run_id, claim_id) do
    quote do
      not is_nil(unquote(run_id)) and
        not fragment(
          "(EXISTS (SELECT 1 FROM run_stops s WHERE s.run_id = ? AND s.stop_proof->>'claim_id' = ?) OR EXISTS (SELECT 1 FROM run_no_launch_stops n WHERE n.run_id = ? AND n.claim_id::text = ?))",
          unquote(run_id),
          unquote(claim_id),
          unquote(run_id),
          unquote(claim_id)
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

  # --- Immutable NoLaunchStop facts (separate from WaitStopped run_stops) ---

  @spec no_launch_stop(term()) :: map() | nil
  def no_launch_stop(run_id) do
    Repo.one(
      from(s in "run_no_launch_stops",
        where: s.run_id == type(^run_id, :binary_id),
        select: %{
          run_id: s.run_id,
          claim_id: s.claim_id,
          instance_id: s.instance_id,
          worktree_id: s.worktree_id,
          local_worktree_id: s.local_worktree_id,
          ack_lock_version: s.ack_lock_version,
          recorded_at: s.recorded_at
        }
      )
    )
    |> normalize_no_launch()
  end

  @spec no_launch_stopped?(term()) :: boolean()
  def no_launch_stopped?(run_id) do
    Repo.exists?(from(s in "run_no_launch_stops", where: s.run_id == type(^run_id, :binary_id)))
  end

  def insert_no_launch_stop!(attrs) do
    Repo.insert_all("run_no_launch_stops", [
      %{
        run_id: UUID.dump!(attrs.run_id),
        claim_id: UUID.dump!(attrs.claim_id),
        instance_id: UUID.dump!(attrs.instance_id),
        worktree_id: UUID.dump!(attrs.worktree_id),
        local_worktree_id: attrs.local_worktree_id,
        ack_lock_version: attrs.ack_lock_version,
        recorded_at: Clock.now()
      }
    ])

    :ok
  end

  defp normalize_no_launch(nil), do: nil

  defp normalize_no_launch(row) do
    %{
      run_id: UUID.string(row.run_id),
      claim_id: UUID.string(row.claim_id),
      instance_id: UUID.string(row.instance_id),
      worktree_id: UUID.string(row.worktree_id),
      local_worktree_id: row.local_worktree_id,
      ack_lock_version: row.ack_lock_version
    }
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

  defp replay_lock_version(%{"release_lock_version" => version}) when is_integer(version) and version >= 1, do: version
  defp replay_lock_version(_fence), do: 1
end
