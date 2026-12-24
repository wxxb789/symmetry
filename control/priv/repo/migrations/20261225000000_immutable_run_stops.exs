defmodule SymmetryControl.Repo.Migrations.ImmutableRunStops do
  use Ecto.Migration

  alias SymmetryControl.CanonicalJson

  def up do
    create table(:run_stops, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :restrict), primary_key: true
      add :launch_id, :text, primary_key: true
      add :worktree_id, :uuid, null: false
      add :fence, :map, null: false
      add :stop_proof, :map, null: false
      add :proof_sha256, :binary, null: false
      add :accepted_at, :timestamptz, null: false
    end

    create index(:run_stops, [:worktree_id])

    alter table(:tasks) do
      add :pausing_until_stop_of_launch_id, :text
    end

    flush()
    backfill(repo())

    # The attested drain leaves no open pre-migration physical pause targets.
    # Keep raw historical columns inert: unauthenticated legacy receipts cannot
    # populate an authoritative stop fact, but this migration need not erase them.
  end

  def down,
    do: raise("immutable run stops cannot be rolled back without discarding accepted evidence")

  @doc false
  def backfill(repo) do
    repo
    |> Ecto.Adapters.SQL.query!(
      """
      SELECT r.id, c.worktree_id, c.last_stop_proof -> 'fence', c.last_stop_proof -> 'stop_proof',
             r.claim_id, r.generation, c.updated_at
        FROM worktree_claims c
        JOIN runs r ON r.id::text = c.last_stop_proof ->> 'run_id' AND r.instance_id = c.instance_id
        JOIN worktrees w ON w.id = c.worktree_id AND w.instance_id = c.instance_id
      UNION ALL
      SELECT r.id, h.worktree_id, h.from_fence, h.stop_proof, r.claim_id, r.generation, h.updated_at
        FROM agent_switch_handoffs h
        JOIN runs r ON r.id = h.from_run_id
        JOIN worktrees w ON w.id = h.worktree_id AND w.instance_id = r.instance_id
       WHERE h.state IN ('stop_proven', 'completed', 'aborted')
      ORDER BY 7
      """,
      []
    )
    |> Map.fetch!(:rows)
    |> Enum.each(&backfill_stop(repo, &1))
  end

  defp backfill_stop(repo, [run, worktree, fence, proof, claim, generation, accepted_at]) do
    with %{
           "claim_id" => claim_id,
           "generation" => ^generation,
           "runtime_epoch" => epoch,
           "owner_session_id" => session,
           "launch_id" => launch,
           "receipt_id" => receipt
         } <- fence,
         true <- claim_id == Ecto.UUID.load!(claim) and is_integer(epoch) and epoch >= 0,
         true <- Enum.all?([session, launch, receipt], &(is_binary(&1) and &1 != "")),
         %{
           "wait_stopped" => true,
           "os_mechanism" => mechanism,
           "launch_id" => ^launch,
           "receipt_id" => ^receipt
         } <- proof,
         true <- mechanism in ~w(windows_job_object linux_process_group systemd_scope),
         true <-
           Enum.all?(
             ~w(claim_id generation runtime_epoch owner_session_id),
             &(Map.get(proof, &1, fence[&1]) === fence[&1])
           ) do
      proof = Map.take(proof, ~w(wait_stopped os_mechanism launch_id receipt_id))

      digest =
        CanonicalJson.sha256(%{
          "run_id" => Ecto.UUID.load!(run),
          "launch_id" => launch,
          "fence" => fence,
          "stop_proof" => proof
        })

      {count, _} =
        repo.insert_all(
          "run_stops",
          [
            %{
              run_id: run,
              launch_id: launch,
              worktree_id: worktree,
              fence: fence,
              stop_proof: proof,
              proof_sha256: digest,
              accepted_at: accepted_at
            }
          ],
          on_conflict: :nothing,
          conflict_target: [:run_id, :launch_id]
        )

      if count == 0 do
        %{rows: rows} =
          Ecto.Adapters.SQL.query!(
            repo,
            "SELECT worktree_id, proof_sha256 FROM run_stops WHERE run_id = $1 AND launch_id = $2",
            [run, launch]
          )

        if rows != [[worktree, digest]],
          do: raise("conflicting retained Control stops for #{Ecto.UUID.load!(run)} / #{launch}")
      end
    end
  end
end
