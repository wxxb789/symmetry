defmodule SymmetryControl.DerivedPauseDrainUpgrade0049cTest do
  @moduledoc """
  Goal 0049c: PostgreSQL 18 upgrade retires only pre-cutover, evidence-less
  terminal writer history and leaves evidenced history, post-cutover work,
  claims, switches, intents and successor ownership intact.
  """

  use ExUnit.Case, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.Cutover
  alias SymmetryControl.Predicates
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.RunStops
  alias SymmetryControl.Worktrees.WriterLock

  @derived 20_261_230_000_000

  defmodule UpgradeRepo do
    use Ecto.Repo, otp_app: :symmetry_control, adapter: Ecto.Adapters.Postgres
  end

  setup do
    config =
      Keyword.merge(Repo.config(),
        database: "derived_pause_upgrade_" <> String.replace(Ecto.UUID.generate(), "-", ""),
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
    Ecto.Migrator.run(UpgradeRepo, Ecto.Migrator.migrations_path(Repo), :up, to_exclusive: @derived, log: false)
    :ok
  end

  test "upgrade retires only no-evidence pre-cutover history and makes the derived views total" do
    alice = user()
    {inst, _token} = instance(alice)
    credential = instance_credential(inst)
    project_id = project()

    # One isolated Task/worktree per eligibility class.
    evidenced = task_case(project_id, alice, inst)
    legacy = task_case(project_id, alice, inst)
    retired = task_case(project_id, alice, inst)
    active = task_case(project_id, alice, inst)
    post_cutover = task_case(project_id, alice, inst)
    open_claim = task_case(project_id, alice, inst)
    open_switch = task_case(project_id, alice, inst)
    open_intent = task_case(project_id, alice, inst)
    admin = task_case(project_id, alice, inst)
    no_launch = task_case(project_id, alice, inst)
    replay = task_case(project_id, alice, inst)

    # Evidence in run_stops resolves the writer without retirement.
    ev_run = writer_run(inst, alice, evidenced, %{state: "failed", expired: true})
    ev_proof = proof(ev_run)
    insert_run_stop(inst, evidenced.worktree_id, ev_run, ev_proof, %{"claim_id" => ev_run.claim_id, "release_lock_version" => 3})

    # Evidence in run_stops_legacy resolves the writer without retirement.
    legacy_run = writer_run(inst, alice, legacy, %{state: "failed", expired: true})
    insert_run_stop_legacy(inst, legacy.worktree_id, legacy_run, %{"claim_id" => legacy_run.claim_id})

    # No-evidence pre-cutover terminal/expired history is retired exactly once,
    # even when stale stored pause-target columns named an unrelated run.
    retired_run = writer_run(inst, alice, retired, %{state: "failed", expired: true})
    set_stored_pause_target(retired.task_id, retired_run.run_id, retired_run.claim_id)

    # A live pre-cutover writer is not history.
    active_run = writer_run(inst, alice, active, %{state: "running", expired: false})
    insert_claim(inst, active.worktree_id, active_run)

    # A terminal post-cutover writer (admission_worktree_id set) is never retired.
    post_run = writer_run(inst, alice, post_cutover, %{state: "failed", expired: true})
    set_post_cutover_admission(post_run, post_cutover.worktree_id, post_cutover.local_worktree_id)

    # A terminal pre-cutover run with an active claim is not retired.
    claim_run = writer_run(inst, alice, open_claim, %{state: "failed", expired: true})
    insert_claim(inst, open_claim.worktree_id, claim_run)

    # Open switch handoff, unresolved intent, and existing admin/no-launch facts
    # all prevent retirement.
    switch_run = writer_run(inst, alice, open_switch, %{state: "failed", expired: true})
    insert_open_switch(open_switch, switch_run)

    intent_run = writer_run(inst, alice, open_intent, %{state: "failed", expired: true})
    insert_unresolved_intent(open_intent, intent_run)

    admin_run = writer_run(inst, alice, admin, %{state: "failed", expired: true})
    insert_admin_stop(inst, admin.worktree_id, admin_run)

    no_launch_run = writer_run(inst, alice, no_launch, %{state: "failed", expired: true})
    insert_no_launch_stop(inst, no_launch.worktree_id, no_launch.local_worktree_id, no_launch_run)

    # Exact historical evidence replay must never clear a successor claim.
    replay_pred = writer_run(inst, alice, replay, %{state: "failed", expired: true})
    replay_proof = proof(replay_pred)
    insert_run_stop(inst, replay.worktree_id, replay_pred, replay_proof, %{
      "claim_id" => replay_pred.claim_id,
      "release_lock_version" => 7
    })

    replay_successor = writer_run(inst, alice, replay, %{state: "failed", expired: true})
    set_post_cutover_admission(replay_successor, replay.worktree_id, replay.local_worktree_id)
    insert_claim_owner(inst, replay.worktree_id, replay_successor, 4)

    stop_rows_before = run_stops_rows()
    legacy_rows_before = legacy_stop_rows()
    admin_rows_before = admin_stop_rows()
    no_launch_rows_before = no_launch_stop_rows()

    assert [@derived] = Ecto.Migrator.run(UpgradeRepo, Ecto.Migrator.migrations_path(Repo), :up, to: @derived, log: false)

    assert run_stops_rows() == stop_rows_before
    assert legacy_stop_rows() == legacy_rows_before
    assert admin_stop_rows() == admin_rows_before
    assert no_launch_stop_rows() == no_launch_rows_before

    retirement_rows =
      sql("SELECT run_id::text, worktree_id::text, task_id::text, source FROM run_legacy_retirements ORDER BY run_id")

    assert retirement_rows == [
             [retired_run.run_id, retired.worktree_id, retired.task_id, "legacy_retired"]
           ]

    # The removed stored columns are gone.
    assert [] =
             sql("""
             SELECT column_name FROM information_schema.columns
              WHERE table_schema = current_schema()
                AND table_name = 'tasks'
                AND column_name IN ('pausing_until_stop_of_run_id', 'pausing_until_stop_of_launch_id')
             """)

    # Evidenced history and retired history satisfy pause/occupancy without new proof.
    assert Predicates.pause_satisfied?(evidenced.task_id)
    refute Predicates.occupied?(inst.id, evidenced.worktree_id)
    assert Predicates.pause_satisfied?(legacy.task_id)
    refute Predicates.occupied?(inst.id, legacy.worktree_id)
    refute Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^ev_run.run_id, :binary_id)))
    refute Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^legacy_run.run_id, :binary_id)))

    assert Predicates.pause_satisfied?(retired.task_id)
    refute Predicates.occupied?(inst.id, retired.worktree_id)
    assert Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^retired_run.run_id, :binary_id)))
    assert Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^retired_run.run_id, :binary_id) and r.task_id == type(^retired.task_id, :binary_id)))
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^retired_run.run_id, :binary_id)))
    refute RunStops.stopped?(retired_run.run_id)
    refute RunStops.no_launch_stopped?(retired_run.run_id)

    assert Predicates.pause_satisfied?(admin.task_id)
    refute Predicates.occupied?(inst.id, admin.worktree_id)
    refute Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^admin_run.run_id, :binary_id)))
    assert Predicates.pause_satisfied?(no_launch.task_id)
    refute Predicates.occupied?(inst.id, no_launch.worktree_id)
    refute Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^no_launch_run.run_id, :binary_id)))

    # Live pre-cutover, post-cutover, claim, switch, intent and successor work all stay live.
    for {scenario, run, task_case} <- [
          {:active, active_run, active},
          {:post_cutover, post_run, post_cutover},
          {:open_claim, claim_run, open_claim},
          {:open_switch, switch_run, open_switch},
          {:open_intent, intent_run, open_intent},
          {:replay_successor, replay_successor, replay}
        ] do
      assert_receive_never_retired(scenario, run)
      refute Predicates.pause_satisfied?(task_case.task_id)
      assert Predicates.occupied?(inst.id, task_case.worktree_id)
    end

    assert Predicates.occupied?(inst.id, replay.worktree_id)
    assert claim_owner(inst, replay.worktree_id) == replay_successor.run_id

    # Exact historical evidence replay returns the stored ACK and preserves successor ownership.
    assert {:ok, %{replayed: true, lock_version: 7}} =
             WriterLock.release!(replay.worktree_id, credential, %{"stop_proof" => replay_proof})

    assert claim_owner(inst, replay.worktree_id) == replay_successor.run_id

    # legacy_retired is resolution, not replay proof: release refuses without writing run_stops.
    assert {:error, :worktree_claim_not_found} =
             WriterLock.release!(retired.worktree_id, credential, %{"stop_proof" => proof(retired_run)})

    refute RunStops.stopped?(retired_run.run_id)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^retired_run.run_id, :binary_id)))

    # Runbook/view and inventory predicates agree after the upgrade.
    assert {:ok, _drain} = Cutover.enter_drain(user_credential(alice))
    residuals = Predicates.drain_residuals()
    assert residuals.live_runs == 1
    assert residuals.control_drained == false
    assert residuals.pausing_tasks == 6
    assert residuals.unsettled_gdd_intents == 1
    assert residuals.active_switch_handoffs == 1
    assert residuals.open_claims == 3

    assert {:ok, inventory} = Cutover.inventory(user_credential(alice))
    assert inventory["control_drained"] == residuals.control_drained
    assert length(inventory["residuals"]["active_runs"]) == residuals.live_runs
    assert length(inventory["residuals"]["worktree_claims"]) == residuals.open_claims
    assert length(inventory["residuals"]["pausing_tasks"]) == residuals.pausing_tasks
    assert length(inventory["residuals"]["active_switch_handoffs"]) == residuals.active_switch_handoffs
    assert length(inventory["residuals"]["unsettled_gdd_intents"]) == residuals.unsettled_gdd_intents
    assert length(inventory["residuals"]["unsettled_pr_reviews"]) == residuals.unsettled_pr_reviews

    # SQL views expose the same resolved/blocked task coordinates.
    assert sql("SELECT task_id::text FROM protocol_pause_satisfied_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(retired.task_id)
           ]) == [[retired.task_id]]

    assert sql("SELECT task_id::text FROM protocol_resume_allowed_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(retired.task_id)
           ]) == [[retired.task_id]]

    assert sql("SELECT task_id::text FROM protocol_pause_satisfied_tasks WHERE task_id = $1::uuid", [
             UUID.dump!(post_cutover.task_id)
           ]) == []

    assert_receive_never_retired(:retired, retired_run, false)
  end

  defp assert_receive_never_retired(scenario, run) do
    assert_receive_never_retired(scenario, run, true)
  end

  defp assert_receive_never_retired(_scenario, run, expect_absent?) do
    exists? = Repo.exists?(from(r in "run_legacy_retirements", where: r.run_id == type(^run.run_id, :binary_id)))
    assert exists? == not expect_absent?
  end

  defp task_case(project_id, alice, instance) do
    worktree_id = worktree(instance)
    local_worktree_id = local_id(instance, worktree_id)
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room_id = workroom(project_id, %{task_id: task_id})

    %{
      worktree_id: worktree_id,
      local_worktree_id: local_worktree_id,
      task_id: task_id,
      room_id: room_id
    }
  end

  defp local_id(_instance, worktree_id) do
    Repo.one!(from(w in "worktrees", where: w.id == type(^worktree_id, :binary_id), select: w.local_worktree_id))
  end

  defp writer_run(instance, alice, task_case, opts) do
    run =
      run(instance, alice, task_case.room_id, %{
        task_id: task_case.task_id,
        access_mode: "writer",
        kind: "gdd_stage",
        disposition: "stage"
      })

    Repo.update_all(
      from(r in "runs", where: r.id == type(^run.run_id, :binary_id)),
      set: [state: Map.fetch!(opts, :state)]
    )

    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^run.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), hour: if(Map.fetch!(opts, :expired), do: -1, else: 1))]
    )

    run
  end

  defp proof(run) do
    %{
      "run_id" => run.run_id,
      "claim_id" => run.claim_id,
      "os_mechanism" => "linux_process_group",
      "wait_stopped" => true
    }
  end

  defp insert_run_stop(instance, worktree_id, run, proof, fence) do
    digest =
      CanonicalJson.sha256(%{
        "run_id" => run.run_id,
        "claim_id" => run.claim_id,
        "worktree_id" => worktree_id,
        "stop_proof" => proof
      })

    Repo.insert_all("run_stops", [
      %{
        run_id: UUID.dump!(run.run_id),
        launch_id: run.claim_id,
        worktree_id: UUID.dump!(worktree_id),
        fence: fence,
        stop_proof: proof,
        proof_sha256: digest,
        accepted_at: DateTime.utc_now()
      }
    ])

    _ = instance
    :ok
  end

  defp insert_run_stop_legacy(instance, worktree_id, run, proof) do
    Repo.insert_all("run_stops_legacy", [
      %{
        run_id: UUID.dump!(run.run_id),
        launch_id: run.claim_id,
        receipt_id: "legacy-" <> run.run_id,
        source: "claim:" <> worktree_id,
        worktree_id: UUID.dump!(worktree_id),
        fence: %{"claim_id" => run.claim_id},
        stop_proof: proof,
        release_digest: :binary.copy(<<2>>, 32)
      }
    ])

    _ = instance
    :ok
  end

  defp set_stored_pause_target(task_id, run_id, claim_id) do
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task_id, :binary_id)),
      set: [
        pausing_until_stop_of_run_id: UUID.dump!(run_id),
        pausing_until_stop_of_launch_id: claim_id
      ]
    )
  end

  defp set_post_cutover_admission(run, worktree_id, local_worktree_id) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^run.run_id, :binary_id)),
      set: [
        admission_worktree_id: UUID.dump!(worktree_id),
        admission_local_worktree_id: local_worktree_id
      ]
    )
  end

  defp insert_claim(instance, worktree_id, run) do
    insert_claim_owner(instance, worktree_id, run, 1)
  end

  defp insert_claim_owner(instance, worktree_id, run, lock_version) do
    Repo.insert_all("worktree_claims", [
      %{
        instance_id: UUID.dump!(instance.id),
        worktree_id: UUID.dump!(worktree_id),
        owner_run_id: UUID.dump!(run.run_id),
        owner_fence: %{"claim_id" => run.claim_id},
        lock_version: lock_version
      }
    ])
  end

  defp insert_open_switch(task_case, run) do
    Repo.insert_all("agent_switch_handoffs", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        task_id: UUID.dump!(task_case.task_id),
        worktree_id: UUID.dump!(task_case.worktree_id),
        switch_id: UUID.dump!(Ecto.UUID.generate()),
        from_run_id: UUID.dump!(run.run_id),
        from_fence: %{"claim_id" => run.claim_id},
        state: "pending"
      }
    ])
  end

  defp insert_unresolved_intent(task_case, run) do
    Repo.insert_all("gdd_stage_intents", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        task_id: UUID.dump!(task_case.task_id),
        mode_generation: 1,
        stage: "review",
        subject_commit_oid: String.duplicate("c", 40),
        contract_rev: 1,
        check_policy_sha256: :binary.copy(<<7>>, 32),
        admitted_instance_id: UUID.dump!(run.instance.id),
        admitted_run_id: UUID.dump!(run.run_id),
        action_key: "gdd:stage:review:upgrade:#{Ecto.UUID.generate()}",
        state: "dispatch_admitted"
      }
    ])
  end

  defp insert_admin_stop(instance, worktree_id, run) do
    Repo.insert_all("run_admin_stops", [
      %{
        run_id: UUID.dump!(run.run_id),
        instance_id: UUID.dump!(instance.id),
        revoke_epoch: 0,
        worktree_id: UUID.dump!(worktree_id),
        recorded_at: DateTime.utc_now()
      }
    ])
  end

  defp insert_no_launch_stop(instance, worktree_id, local_worktree_id, run) do
    Repo.insert_all("run_no_launch_stops", [
      %{
        run_id: UUID.dump!(run.run_id),
        claim_id: UUID.dump!(run.claim_id),
        instance_id: UUID.dump!(instance.id),
        worktree_id: UUID.dump!(worktree_id),
        local_worktree_id: local_worktree_id,
        ack_lock_version: 2,
        recorded_at: DateTime.utc_now()
      }
    ])
  end

  defp claim_owner(instance, worktree_id) do
    Repo.one!(
      from(c in "worktree_claims",
        where:
          c.instance_id == type(^instance.id, :binary_id) and
            c.worktree_id == type(^worktree_id, :binary_id),
        select: c.owner_run_id
      )
    )
    |> UUID.string()
  end

  defp run_stops_rows, do: sql("SELECT run_id::text, launch_id, proof_sha256 FROM run_stops ORDER BY run_id, launch_id")
  defp legacy_stop_rows, do: sql("SELECT run_id::text, launch_id, receipt_id, source FROM run_stops_legacy ORDER BY run_id, launch_id, receipt_id, source")
  defp admin_stop_rows, do: sql("SELECT run_id::text, revoke_epoch FROM run_admin_stops ORDER BY run_id")
  defp no_launch_stop_rows, do: sql("SELECT run_id::text, claim_id::text FROM run_no_launch_stops ORDER BY run_id")

  defp sql(query, params \\ []), do: Repo.query!(query, params).rows
end
