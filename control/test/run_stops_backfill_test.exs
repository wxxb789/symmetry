defmodule SymmetryControl.RunStopsBackfillTest do
  use ExUnit.Case, async: false

  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts.Instance
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Worktrees.WriterLock

  @m4 20_261_225_000_000
  @reconcile 20_261_226_120_000
  @occupancy 20_261_229_000_000

  defmodule UpgradeRepo do
    use Ecto.Repo, otp_app: :symmetry_control, adapter: Ecto.Adapters.Postgres
  end

  setup do
    # Use a separate database so the fixture traverses the real migrations without changing
    # the suite's schema or manually reconstructing it from the current one.
    config =
      Keyword.merge(Repo.config(),
        database: "run_stops_upgrade_" <> String.replace(Ecto.UUID.generate(), "-", ""),
        name: UpgradeRepo,
        pool: DBConnection.ConnectionPool,
        pool_size: 2
      )

    adapter = Repo.__adapter__()
    assert :ok = adapter.storage_up(config)
    on_exit(fn -> assert :ok = adapter.storage_down(config) end)
    Repo.put_dynamic_repo(start_supervised!({UpgradeRepo, config}))

    assert [[version]] = sql("SHOW server_version_num")
    assert String.to_integer(version) in 180_000..189_999
    Ecto.Migrator.run(UpgradeRepo, Ecto.Migrator.migrations_path(Repo), :up, to_exclusive: @m4, log: false)
    :ok
  end

  test "upgrade retains every authenticated variant without accepting retired stop receipts" do
    user = user()
    # The upgrade DB is migrated only to M4 here, before the 0048c `revoke_epoch`
    # column exists; insert the pre-0048c instance rows directly and keep the
    # lightweight identity struct needed by the current fixtures.
    instance = upgrade_instance(user, "machine:#{System.unique_integer([:positive])}")
    foreign = upgrade_instance(user, "foreign")
    credential = instance_credential(instance)
    foreign_credential = instance_credential(foreign)
    project = project()
    worktree = worktree(instance)
    backed_worktree = worktree(instance)
    bare_worktree = worktree(instance)
    task = task(project, user, %{worktree_id: worktree, host_instance_id: instance.id})
    room = workroom(project, %{task_id: task})

    historical = run(instance, user, room)
    direct = stop(historical)
    switch = put_in(direct, ["stop_proof", "os_mechanism"], "windows_job_object")
    live = stop(historical, %{receipt_id: "live-receipt"})

    other_receipt =
      stop(historical, %{
        launch_id: direct["fence"]["launch_id"],
        receipt_id: "other-receipt"
      })

    earlier_launch = stop(historical, %{launch_id: "earlier-launch", receipt_id: "earlier-receipt"})
    oldest_launch = stop(historical, %{launch_id: "oldest-launch", receipt_id: "oldest-receipt"})
    missing = stop(run(instance, user, room))
    backed = stop(run(instance, user, room))
    bare = stop(run(instance, user, room))
    mismatched = stop(run(instance, user, room))
    successor = run(instance, user, room)

    insert_claim(instance.id, worktree, direct, live)
    insert_claim(instance.id, backed_worktree, backed["stop_proof"])
    insert_claim(instance.id, bare_worktree, bare["stop_proof"])
    switch_body = insert_handoff(task, worktree, switch, :with_digest)
    duplicate_body = insert_handoff(task, worktree, switch, :body_only)
    other_receipt_body = insert_handoff(task, worktree, other_receipt, :digest_only)
    proof_only_body = insert_handoff(task, worktree, other_receipt, :proof_only)
    earlier_body = insert_handoff(task, worktree, earlier_launch, :with_digest)
    oldest_body = insert_handoff(task, worktree, oldest_launch, :with_digest)
    backed_body = insert_handoff(task, backed_worktree, backed, :with_digest)
    mismatched_body = insert_handoff(task, bare_worktree, mismatched, :wrong_fence)

    migrations = Ecto.Migrator.migrations_path(Repo)
    assert [@m4] = Ecto.Migrator.run(UpgradeRepo, migrations, :up, to: @m4, log: false)
    facts = stop_facts()

    assert Enum.sort(Enum.map(facts, fn [run_id, launch_id, _] -> {run_id, launch_id} end)) ==
             Enum.sort([
               {historical.run_id, earlier_launch["fence"]["launch_id"]},
               {historical.run_id, oldest_launch["fence"]["launch_id"]},
               {backed["run_id"], backed["fence"]["launch_id"]}
             ])

    Ecto.Migrator.run(UpgradeRepo, migrations, :up, to_exclusive: @reconcile, log: false)
    before_upgrade = live_state(instance.id, worktree)
    assert [@reconcile] = Ecto.Migrator.run(UpgradeRepo, migrations, :up, to: @reconcile, log: false)
    assert stop_facts() == facts

    assert [] =
             sql("""
             SELECT column_name FROM information_schema.columns
              WHERE table_schema = current_schema()
                AND (table_name, column_name) IN (('worktree_claims', 'last_stop_proof'),
                                                  ('agent_switch_handoffs', 'stop_receipt_sha256'))
             """)

    expected =
      [expected_evidence(direct, "claim:" <> worktree, direct["stop_proof"])] ++
        Enum.map(
          [
            {switch, switch_body},
            {switch, duplicate_body},
            {other_receipt, other_receipt_body},
            {other_receipt, proof_only_body},
            {earlier_launch, earlier_body},
            {oldest_launch, oldest_body},
            {backed, backed_body}
          ],
          fn {stop, body} -> expected_evidence(stop, "switch:" <> body["switch_id"], body["stop_proof"]) end
        )

    assert legacy_evidence() == Enum.sort(expected)
    after_upgrade = live_state(instance.id, worktree)
    assert without_migrated_receipts(after_upgrade) == without_migrated_receipts(before_upgrade)
    assert after_upgrade.claim.owner_run_id == historical.run_id

    assert @occupancy in Ecto.Migrator.run(UpgradeRepo, migrations, :up, to: @occupancy, log: false)
    assert stop_facts() == facts
    assert legacy_evidence() == Enum.sort(expected)

    after_cutover = live_state(instance.id, worktree)
    assert after_cutover.claim == after_upgrade.claim

    for receipt <- [direct, live, switch, other_receipt, earlier_launch, oldest_launch, missing] do
      assert {:error, :unproven_stop} = WriterLock.release!(worktree, credential, release(receipt))
    end

    for {id, receipt} <- [{backed_worktree, backed}, {bare_worktree, bare}, {bare_worktree, mismatched}] do
      assert {:error, :unproven_stop} = WriterLock.release!(id, credential, release(receipt))
    end

    old_switch_receipts = [
      switch_body,
      duplicate_body,
      other_receipt_body,
      proof_only_body,
      earlier_body,
      oldest_body,
      backed_body,
      mismatched_body
    ]

    for body <- old_switch_receipts do
      assert {:error, :unproven_stop} = Runs.record_stop_proof(body["switch_id"], body, credential)
    end

    assert {:error, :unauthorized} = Runs.record_stop_proof(switch_body["switch_id"], switch_body, foreign_credential)

    assert {:error, :worktree_not_found} =
             WriterLock.release!(worktree, foreign_credential, %{stop_proof: stop_proof(historical)})

    assert live_state(instance.id, worktree) == after_cutover

    # Seed a successor without asking the retired wire to release historical occupancy.
    Repo.query!(
      "UPDATE worktree_claims SET owner_run_id = $1, owner_fence = $2 WHERE worktree_id = $3",
      [Ecto.UUID.dump!(successor.run_id), %{"claim_id" => successor.claim_id}, Ecto.UUID.dump!(worktree)]
    )

    before_replay = live_state(instance.id, worktree)
    assert before_replay.claim.owner_run_id == successor.run_id

    # Multiple historical facts for one Run cannot be collapsed into a current replay receipt.
    assert {:error, :idempotency_conflict} =
             WriterLock.release!(worktree, credential, %{stop_proof: stop_proof(historical)})

    for receipt <- [direct, switch, other_receipt, earlier_launch] do
      assert {:error, :unproven_stop} = WriterLock.release!(worktree, credential, release(receipt))
    end

    assert live_state(instance.id, worktree) == before_replay
    assert stop_facts() == facts
    assert legacy_evidence() == Enum.sort(expected)

    successor_release = %{stop_proof: stop_proof(successor)}
    assert {:ok, %{replayed: false, lock_version: version}} = WriterLock.release!(worktree, credential, successor_release)
    after_successor = live_state(instance.id, worktree)
    assert after_successor.claim.owner_run_id == nil

    assert {:ok, %{replayed: true, lock_version: ^version}} = WriterLock.release!(worktree, credential, successor_release)
    assert live_state(instance.id, worktree) == after_successor
    assert Enum.reject(stop_facts(), fn [id, _, _] -> id == successor.run_id end) == facts
    assert legacy_evidence() == Enum.sort(expected)
  end

  defp insert_claim(instance, worktree, evidence, owner \\ nil) do
    Repo.insert_all("worktree_claims", [
      %{
        instance_id: Ecto.UUID.dump!(instance),
        worktree_id: Ecto.UUID.dump!(worktree),
        owner_run_id: if(owner, do: Ecto.UUID.dump!(owner["run_id"])),
        owner_fence: if(owner, do: owner["fence"]),
        last_stop_proof: evidence
      }
    ])
  end

  defp upgrade_instance(user, fingerprint) do
    id = Ecto.UUID.generate()
    now = DateTime.truncate(DateTime.utc_now(), :microsecond)

    Repo.insert_all("instances", [
      %{
        id: Ecto.UUID.dump!(id),
        owner_user_id: Ecto.UUID.dump!(user.id),
        instance_kind: "member",
        hostname: "host-#{System.unique_integer([:positive])}",
        os: "windows",
        arch: "amd64",
        machine_fingerprint: fingerprint,
        token_sha256: Token.hash(Token.random("sym_inst_", 32)),
        token_expires_at: DateTime.shift(now, hour: 1),
        status: "active",
        inserted_at: now,
        updated_at: now
      }
    ])

    %Instance{id: id, owner_user_id: user.id}
  end

  defp insert_handoff(task, worktree, stop, storage) do
    switch_id = Ecto.UUID.generate()
    proof = Map.merge(stop["stop_proof"], stop["fence"])

    body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => worktree,
      "from_run_id" => stop["run_id"],
      "stop_proof" => proof,
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: Ecto.UUID.dump!(task),
        worktree_id: Ecto.UUID.dump!(worktree),
        switch_id: Ecto.UUID.dump!(switch_id),
        from_run_id: Ecto.UUID.dump!(stop["run_id"]),
        from_fence: if(storage == :wrong_fence, do: Map.put(stop["fence"], "runtime_epoch", 1), else: stop["fence"]),
        stop_proof: proof,
        stop_receipt_body: if(storage not in [:digest_only, :proof_only], do: body),
        stop_receipt_sha256: if(storage not in [:body_only, :proof_only], do: CanonicalJson.sha256(body)),
        state: if(storage == :body_only, do: "superseded", else: "completed")
      }
    ])

    body
  end

  defp stop(run, overrides \\ %{}) do
    fence =
      %{
        "claim_id" => run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "legacy-session-" <> run.run_id,
        "launch_id" => Map.get(overrides, :launch_id, "launch-" <> run.run_id),
        "receipt_id" => Map.get(overrides, :receipt_id, "rcpt-" <> run.run_id)
      }

    %{
      "run_id" => run.run_id,
      "fence" => fence,
      "stop_proof" =>
        Map.merge(Map.take(fence, ~w(launch_id receipt_id)), %{
          "wait_stopped" => true,
          "os_mechanism" => "linux_process_group"
        })
    }
  end

  defp release(stop), do: Map.merge(stop["fence"], Map.take(stop, ~w(run_id stop_proof)))

  defp expected_evidence(stop, source, proof) do
    fence = stop["fence"]
    [stop["run_id"], fence["launch_id"], fence["receipt_id"], source, fence, proof]
  end

  defp legacy_evidence do
    "SELECT run_id::text, launch_id, receipt_id, source, fence, stop_proof FROM run_stops_legacy"
    |> sql()
    |> Enum.sort()
  end

  defp stop_facts do
    sql("SELECT run_id::text, launch_id, to_jsonb(s) FROM run_stops s ORDER BY run_id, launch_id")
  end

  defp live_state(instance, worktree) do
    %{
      claim: WriterLock.fetch(instance, worktree),
      handoffs: sql("SELECT to_jsonb(h) FROM agent_switch_handoffs h ORDER BY id"),
      runs: sql("SELECT to_jsonb(r) FROM runs r ORDER BY id"),
      requests: sql("SELECT to_jsonb(e) FROM execution_requests e ORDER BY id")
    }
  end

  defp without_migrated_receipts(state) do
    update_in(state.handoffs, fn handoffs ->
      Enum.map(handoffs, fn [row] -> Map.drop(row, ~w(stop_receipt_body stop_receipt_sha256)) end)
    end)
  end

  defp sql(query), do: Repo.query!(query).rows
end
