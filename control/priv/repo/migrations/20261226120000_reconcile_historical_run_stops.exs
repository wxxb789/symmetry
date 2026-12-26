defmodule SymmetryControl.Repo.Migrations.ReconcileHistoricalRunStops do
  use Ecto.Migration

  alias SymmetryControl.CanonicalJson

  @proof_fields ~w(wait_stopped os_mechanism launch_id receipt_id)

  def up do
    create table(:run_stops_legacy, primary_key: false) do
      add :run_id, references(:runs, type: :uuid, on_delete: :restrict), primary_key: true
      add :launch_id, :text, primary_key: true
      add :receipt_id, :text, primary_key: true
      add :source, :text, primary_key: true
      add :worktree_id, :uuid, null: false
      add :fence, :map, null: false
      add :stop_proof, :map, null: false
      add :release_digest, :binary, null: false
      add :switch_body_digest, :binary
    end

    # Fence legacy readers/writers before the backfill snapshot; otherwise a handoff
    # committed between the snapshot and retirement could lose its exact receipt.
    execute "LOCK TABLE worktree_claims, agent_switch_handoffs IN ACCESS EXCLUSIVE MODE"
    flush()
    backfill(repo())

    # Older switch bodies now replay through their source-bound evidence. Bodies written
    # after this migration are still committed with the current switch Stop.
    execute "UPDATE agent_switch_handoffs SET stop_receipt_body = NULL WHERE stop_receipt_body IS NOT NULL"

    alter table(:worktree_claims) do
      remove :last_stop_proof
    end

    alter table(:agent_switch_handoffs) do
      remove :stop_receipt_sha256
    end
  end

  def down,
    do: raise("historical run stops cannot be rolled back without discarding accepted evidence")

  defp backfill(repo) do
    sql = """
    SELECT r.id, c.worktree_id, 'claim:' || c.worktree_id::text,
           c.last_stop_proof -> 'fence', c.last_stop_proof -> 'stop_proof',
           r.claim_id, r.generation, NULL::uuid, NULL::jsonb, NULL::bytea
      FROM worktree_claims c
      JOIN runs r ON r.id::text = c.last_stop_proof ->> 'run_id' AND r.instance_id = c.instance_id
      JOIN worktrees w ON w.id = c.worktree_id AND w.instance_id = c.instance_id
     WHERE r.access_mode = 'writer'
    UNION ALL
    SELECT r.id, h.worktree_id, 'switch:' || h.switch_id::text,
           h.from_fence, h.stop_proof, r.claim_id, r.generation,
           h.switch_id, h.stop_receipt_body, h.stop_receipt_sha256
      FROM agent_switch_handoffs h
      JOIN runs r ON r.id = h.from_run_id
      JOIN worktrees w ON w.id = h.worktree_id AND w.instance_id = r.instance_id
     WHERE r.access_mode = 'writer' AND h.state IN ('stop_proven', 'completed', 'aborted', 'superseded')
    """

    repo
    |> Ecto.Adapters.SQL.stream(sql, [], max_rows: 500)
    |> Stream.flat_map(& &1.rows)
    |> Stream.map(&evidence/1)
    |> Stream.reject(&is_nil/1)
    |> Stream.chunk_every(500)
    |> Enum.each(&repo.insert_all("run_stops_legacy", &1))
  end

  defp evidence([
         run,
         worktree,
         source,
         fence,
         proof,
         claim,
         generation,
         switch,
         body,
         stored_digest
       ]) do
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
         run_id = Ecto.UUID.load!(run),
         true <-
           Enum.all?(~w(claim_id generation runtime_epoch owner_session_id), fn key ->
             if(switch, do: proof[key], else: Map.get(proof, key, fence[key])) === fence[key]
           end),
         true <- Enum.all?(~w(run_id owner_run_id), &(Map.get(proof, &1, run_id) == run_id)) do
      %{
        run_id: run,
        launch_id: launch,
        receipt_id: receipt,
        source: source,
        worktree_id: worktree,
        fence: fence,
        stop_proof: proof,
        release_digest:
          CanonicalJson.sha256(%{
            "run_id" => run_id,
            "launch_id" => launch,
            "fence" => fence,
            "stop_proof" => Map.take(proof, @proof_fields)
          }),
        switch_body_digest: switch_digest(switch, worktree, run_id, proof, body, stored_digest)
      }
    else
      _ -> nil
    end
  end

  defp switch_digest(nil, _worktree, _run_id, _proof, _body, _stored_digest), do: nil

  defp switch_digest(_switch, _worktree, _run_id, _proof, nil, <<_::256>> = digest), do: digest

  defp switch_digest(switch, worktree, run_id, proof, body, stored_digest) do
    switch_id = Ecto.UUID.load!(switch)
    worktree_id = Ecto.UUID.load!(worktree)

    case body do
      %{
        "switch_id" => ^switch_id,
        "worktree_id" => ^worktree_id,
        "from_run_id" => ^run_id,
        "stop_proof" => ^proof
      } ->
        digest = CanonicalJson.sha256(body)
        if is_nil(stored_digest) or stored_digest == digest, do: digest

      _ ->
        nil
    end
  end
end
