defmodule SymmetryControl.Worktrees.Occupancy.StopFacts do
  @moduledoc """
  Table access for the immutable stop facts. Internal to
  `SymmetryControl.Worktrees.Occupancy`, its only caller.

  Each fact kind has one writer here and rows are only ever inserted (ADR 0005 D8):
  never updated or deleted.

  | Kind | Table | Meaning |
  | --- | --- | --- |
  | WaitStopped | `run_stops` | accepted OS Stop Proof |
  | NoLaunchStop | `run_no_launch_stops` | verified never-started attempt; not OS evidence |
  | Administrative stop | `run_admin_stops` | Forfeit settlement; not OS evidence |

  `run_stops` rows are keyed by the immutable `(run_id, claim_id)` incarnation; the
  `launch_id` column stores `claim_id`.

  `run_stops_legacy` is pre-cutover compatibility data and is deliberately not read:
  there is no compatibility before 1.0 (ADR 0006).
  """

  import Ecto.Query

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  @doc "True when an accepted WaitStopped proof exists for the Run."
  @spec wait_stopped?(term()) :: boolean()
  def wait_stopped?(run_id) do
    Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run_id, :binary_id)))
  end

  @doc """
  Classifies a proof against the Run's current `run_stops` fact: an exact replay (with the
  acknowledged lock version) or a conflict.
  """
  @spec match_wait_stopped(String.t(), String.t(), String.t(), map()) :: :none | {:replay, integer()} | :conflict
  def match_wait_stopped(worktree_id, run_id, claim_id, proof) do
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
        if row.worktree_id == UUID.dump!(worktree_id) and
             row.proof_sha256 == digest(worktree_id, run_id, claim_id, proof) do
          {:replay, replay_lock_version(row.fence)}
        else
          :conflict
        end

      _multiple ->
        :conflict
    end
  end

  @spec insert_wait_stopped!(String.t(), String.t(), String.t(), map(), integer()) :: :ok
  def insert_wait_stopped!(worktree_id, run_id, claim_id, proof, lock_version) do
    Repo.insert_all("run_stops", [
      %{
        run_id: UUID.dump!(run_id),
        launch_id: claim_id,
        worktree_id: UUID.dump!(worktree_id),
        fence: %{"claim_id" => claim_id, "release_lock_version" => lock_version},
        stop_proof: proof,
        proof_sha256: digest(worktree_id, run_id, claim_id, proof),
        accepted_at: Clock.now()
      }
    ])

    :ok
  end

  @spec no_launch(term()) :: map() | nil
  def no_launch(run_id) do
    row =
      Repo.one(
        from(s in "run_no_launch_stops",
          where: s.run_id == type(^run_id, :binary_id),
          select: %{
            claim_id: s.claim_id,
            instance_id: s.instance_id,
            worktree_id: s.worktree_id,
            local_worktree_id: s.local_worktree_id,
            ack_lock_version: s.ack_lock_version
          }
        )
      )

    row &&
      %{
        row
        | claim_id: UUID.string(row.claim_id),
          instance_id: UUID.string(row.instance_id),
          worktree_id: UUID.string(row.worktree_id)
      }
  end

  @spec insert_no_launch!(map()) :: :ok
  def insert_no_launch!(attrs) do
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

  @spec admin_stop?(term()) :: boolean()
  def admin_stop?(run_id) do
    Repo.exists?(from(s in "run_admin_stops", where: s.run_id == type(^run_id, :binary_id)))
  end

  @doc "Inserts the Run's one administrative stop; returns the number of rows written (0 or 1)."
  @spec insert_admin_stop!(map()) :: non_neg_integer()
  def insert_admin_stop!(attrs) do
    {inserted, _rows} =
      Repo.insert_all(
        "run_admin_stops",
        [
          %{
            run_id: UUID.dump!(attrs.run_id),
            instance_id: UUID.dump(attrs.instance_id),
            revoke_epoch: attrs.revoke_epoch,
            worktree_id: UUID.dump_or_nil(attrs.worktree_id),
            recorded_at: attrs.recorded_at
          }
        ],
        on_conflict: :nothing
      )

    inserted
  end

  @spec admin_stops(term()) :: [map()]
  def admin_stops(instance_id) do
    from(s in "run_admin_stops",
      where: s.instance_id == type(^instance_id, :binary_id),
      order_by: [asc: s.run_id],
      select: %{
        run_id: s.run_id,
        revoke_epoch: s.revoke_epoch,
        worktree_id: s.worktree_id,
        recorded_at: s.recorded_at
      }
    )
    |> Repo.all()
    |> Enum.map(&%{&1 | run_id: UUID.string(&1.run_id), worktree_id: UUID.string(&1.worktree_id)})
  end

  defp digest(worktree_id, run_id, claim_id, proof) do
    CanonicalJson.sha256(%{
      "run_id" => run_id,
      "claim_id" => claim_id,
      "worktree_id" => worktree_id,
      "stop_proof" => proof
    })
  end

  defp replay_lock_version(%{"release_lock_version" => version}) when is_integer(version) and version >= 1, do: version
  defp replay_lock_version(_fence), do: 1
end
