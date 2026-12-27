defmodule SymmetryControlWeb.CutoverInventoryTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Cutover
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings
  alias SymmetryControl.UUID

  setup do
    :ok = SymmetryControl.CutoverTestSupport.reset_store!()
    :ok
  end

  defp operator_conn(user) do
    {_session, raw} = session_token(user)

    build_conn()
    |> send_cookie(Settings.session_cookie_name(), raw)
    |> send_csrf(raw)
  end

  defp create_team(label) do
    id = Ecto.UUID.generate()

    Repo.insert_all("teams", [
      %{
        id: UUID.dump!(id),
        slug: "cutover-#{label}-#{System.unique_integer([:positive])}",
        name: "Cutover #{label}",
        allowed_tenant_ids: []
      }
    ])

    id
  end

  defp create_user_in_team(team_id) do
    id = Ecto.UUID.generate()

    Repo.insert_all("users", [
      %{
        id: UUID.dump!(id),
        team_id: UUID.dump!(team_id),
        entra_tid: SymmetryControl.AuthCase.tenant() || "11111111-2222-3333-4444-555555555555",
        entra_oid: Ecto.UUID.generate(),
        email: "cutover-user-#{id}@example.test",
        display_name: "Cutover User",
        group_verified_at: DateTime.utc_now()
      }
    ])

    id
  end

  defp insert_instances(owner_user_id, count, opts \\ []) do
    now = DateTime.utc_now()

    ids =
      for _ <- 1..count do
        Ecto.UUID.generate()
      end

    rows =
      Enum.map(ids, fn id ->
        %{
          id: UUID.dump!(id),
          owner_user_id: UUID.dump!(owner_user_id),
          instance_kind: "member",
          hostname: "host-#{String.slice(id, 0, 8)}",
          os: "windows",
          arch: "amd64",
          machine_fingerprint: "machine:#{id}",
          token_sha256: :crypto.strong_rand_bytes(32),
          token_expires_at: DateTime.shift(now, day: 1),
          revoked_at: Keyword.get(opts, :revoked_at),
          status: "active"
        }
      end)

    Repo.insert_all("instances", rows)
    ids
  end

  defp insert_instance(owner_user_id, opts) do
    [id] = insert_instances(owner_user_id, 1, opts)
    id
  end

  defp instance_struct(id), do: Repo.get!(Accounts.Instance, id)

  defp inventory!(operator) do
    response = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/inventory")
    assert response.status == 200
    json_body(response)
  end

  test "inventory fails closed inactive, covers all teams without pagination, and flips revision on state changes" do
    operator = user()
    team1 = Accounts.ensure_team!().id
    team2 = create_team("two")
    team2_user = create_user_in_team(team2)

    inactive = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/inventory")
    assert inactive.status == 409
    assert json_body(inactive)["error"] == "cutover_drain_inactive"

    team1_ids = insert_instances(operator.id, 150)
    team2_ids = insert_instances(team2_user, 60)
    revoked_unreferenced = insert_instance(operator.id, revoked_at: DateTime.utc_now())

    assert {:ok, drain_status} = Cutover.enter_drain(user_credential(operator))

    first = inventory!(operator)
    all_ids = team1_ids ++ team2_ids

    assert first["drain_id"] == drain_status["drain_id"]
    assert first["drain_epoch"] == drain_status["drain_epoch"]
    assert first["control_drained"] == true

    assert first["residuals"] == %{
             "worktree_claims" => [],
             "active_runs" => [],
             "active_switch_handoffs" => [],
             "pausing_tasks" => [],
             "active_relay_transfers" => [],
             "unsettled_gdd_intents" => [],
             "unsettled_pr_reviews" => []
           }

    assert first["instance_count"] == 210
    assert length(first["instances"]) == 210
    returned_ids = MapSet.new(first["instances"], & &1["instance_id"])
    assert MapSet.new(all_ids) == returned_ids
    refute MapSet.member?(returned_ids, revoked_unreferenced)
    assert Enum.any?(first["instances"], &(&1["team_id"] == team1))
    assert Enum.any?(first["instances"], &(&1["team_id"] == team2))
    assert first["revision"] =~ ~r/^[0-9a-f]{64}$/
    first_revision = first["revision"]

    [added_id] = insert_instances(team2_user, 1)
    grown = inventory!(operator)
    assert grown["instance_count"] == 211
    assert length(grown["instances"]) == 211
    assert Enum.any?(grown["instances"], &(&1["instance_id"] == added_id))
    assert grown["revision"] != first_revision
    grown_revision = grown["revision"]

    extra_run = run(instance_struct(added_id))
    with_run = inventory!(operator)
    assert with_run["control_drained"] == false
    assert [%{"run_id" => run_id, "instance_id" => instance_id, "state" => "running"}] = with_run["residuals"]["active_runs"]
    assert run_id == extra_run.run_id
    assert instance_id == added_id
    assert with_run["revision"] != grown_revision
    with_run_revision = with_run["revision"]

    Repo.update_all(
      from(r in "runs", where: r.id == type(^extra_run.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    drained_again = inventory!(operator)
    assert drained_again["control_drained"] == true
    assert drained_again["residuals"]["active_runs"] == []
    assert drained_again["revision"] != with_run_revision
    drained_revision = drained_again["revision"]

    assert {:ok, _} = Cutover.exit_drain(user_credential(operator), %{"drain_id" => drain_status["drain_id"]})

    after_exit = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/inventory")
    assert after_exit.status == 409
    assert json_body(after_exit)["error"] == "cutover_drain_inactive"

    assert {:ok, second_drain} = Cutover.enter_drain(user_credential(operator))
    assert second_drain["drain_id"] != drain_status["drain_id"]
    assert second_drain["drain_epoch"] > drain_status["drain_epoch"]

    second_inventory = inventory!(operator)
    assert second_inventory["drain_id"] == second_drain["drain_id"]
    assert second_inventory["drain_epoch"] == second_drain["drain_epoch"]
    assert second_inventory["revision"] != drained_revision
  end

  test "inventory includes every revoked reference reason and clears residuals only when all four are zero" do
    alice = user()
    project_id = project()
    now = DateTime.utc_now()
    {base_instance, _base_token} = instance(alice)
    base_run = run(base_instance, %{task_id: nil, kind: "chat_turn", disposition: "wake", access_mode: "writer"})
    base_run_id = base_run.run_id

    handoff_task = task(project_id, alice, %{host_instance_id: base_instance.id})
    handoff_worktree = worktree(base_instance, %{local_worktree_id: String.duplicate("b", 64)})

    revoked_worktree_id = insert_instance(alice.id, revoked_at: now)
    _worktree_ref = worktree(instance_struct(revoked_worktree_id))

    revoked_claim_id = insert_instance(alice.id, revoked_at: now)
    claim_worktree = worktree(instance_struct(revoked_claim_id))

    Repo.insert_all("worktree_claims", [
      %{instance_id: UUID.dump!(revoked_claim_id), worktree_id: UUID.dump!(claim_worktree), lock_version: 1}
    ])

    active_run_cases =
      for state <- ["claimed", "running", "stopping"] do
        instance_id = insert_instance(alice.id, revoked_at: now)
        run = run(instance_struct(instance_id))

        Repo.update_all(
          from(r in "runs", where: r.id == type(^run.run_id, :binary_id)),
          set: [state: state]
        )

        {instance_id, run, state}
      end

    terminal_instance_id = insert_instance(alice.id, revoked_at: now)
    terminal_run = run(instance_struct(terminal_instance_id))
    Repo.update_all(from(r in "runs", where: r.id == type(^terminal_run.run_id, :binary_id)), set: [state: "succeeded"])

    handoff_from_id = insert_instance(alice.id, revoked_at: now)
    handoff_to_id = insert_instance(alice.id, revoked_at: now)
    handoff_task_bin = Ecto.UUID.dump!(handoff_task)
    handoff_from_run = run(instance_struct(handoff_from_id), %{task_id: handoff_task_bin})
    handoff_to_run = run(instance_struct(handoff_to_id), %{task_id: handoff_task_bin})

    for run <- [handoff_from_run, handoff_to_run] do
      Repo.update_all(from(r in "runs", where: r.id == type(^run.run_id, :binary_id)), set: [state: "succeeded"])
    end

    active_switch_id = Ecto.UUID.generate()
    stop_proven_switch_id = Ecto.UUID.generate()

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: UUID.dump!(handoff_task),
        worktree_id: UUID.dump!(handoff_worktree),
        switch_id: UUID.dump!(active_switch_id),
        from_run_id: UUID.dump!(handoff_from_run.run_id),
        to_run_id: UUID.dump!(handoff_to_run.run_id),
        from_fence: %{"claim_id" => handoff_from_run.claim_id},
        state: "pending"
      }
    ])

    completed_instance_id = insert_instance(alice.id, revoked_at: now)
    completed_run = run(instance_struct(completed_instance_id), %{task_id: handoff_task_bin})
    Repo.update_all(from(r in "runs", where: r.id == type(^completed_run.run_id, :binary_id)), set: [state: "succeeded"])

    Repo.insert_all(
      "run_admin_stops",
      Enum.map(
        [
          {handoff_from_run.run_id, handoff_from_id},
          {handoff_to_run.run_id, handoff_to_id},
          {completed_run.run_id, completed_instance_id}
        ],
        fn {run_id, instance_id} ->
          %{
            run_id: UUID.dump!(run_id),
            instance_id: UUID.dump!(instance_id),
            revoke_epoch: 0,
            recorded_at: now
          }
        end
      )
    )

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: UUID.dump!(handoff_task),
        worktree_id: UUID.dump!(handoff_worktree),
        switch_id: UUID.dump!(stop_proven_switch_id),
        from_run_id: UUID.dump!(completed_run.run_id),
        from_fence: %{"claim_id" => completed_run.claim_id},
        state: "completed"
      }
    ])

    pausing_host_id = insert_instance(alice.id, revoked_at: now)
    pausing_host_task = task(project_id, alice, %{host_instance_id: pausing_host_id})
    pausing_run_instance_id = insert_instance(alice.id, revoked_at: now)
    pausing_host_run = run(instance_struct(pausing_run_instance_id), %{task_id: UUID.dump!(pausing_host_task)})

    Repo.update_all(
      from(r in "runs", where: r.id == type(^pausing_host_run.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    pausing_nil_task = task(project_id, alice, %{host_instance_id: nil})
    pausing_nil_run = run(base_instance, %{task_id: UUID.dump!(pausing_nil_task)})

    Repo.update_all(
      from(r in "runs", where: r.id == type(^pausing_nil_run.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    claim_worktrees =
      for _ <- 1..4 do
        worktree(base_instance)
      end

    [owner_wt, fenced_wt, switch_wt, all_wt] = claim_worktrees
    pure_switch_id = Ecto.UUID.generate()
    all_switch_id = Ecto.UUID.generate()

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: UUID.dump!(base_instance.id),
        worktree_id: UUID.dump!(owner_wt),
        owner_run_id: UUID.dump!(base_run_id),
        owner_fence: %{"claim_id" => base_run.claim_id},
        lock_version: 1
      },
      %{
        instance_id: UUID.dump!(base_instance.id),
        worktree_id: UUID.dump!(fenced_wt),
        fenced_until_stop_of_run_id: UUID.dump!(base_run_id),
        lock_version: 1
      },
      %{
        instance_id: UUID.dump!(base_instance.id),
        worktree_id: UUID.dump!(switch_wt),
        active_switch_id: UUID.dump!(pure_switch_id),
        lock_version: 1
      },
      %{
        instance_id: UUID.dump!(base_instance.id),
        worktree_id: UUID.dump!(all_wt),
        owner_run_id: UUID.dump!(base_run_id),
        owner_fence: %{"claim_id" => base_run.claim_id},
        fenced_until_stop_of_run_id: UUID.dump!(base_run_id),
        active_switch_id: UUID.dump!(all_switch_id),
        lock_version: 1
      }
    ])

    assert {:ok, _} = Cutover.enter_drain(user_credential(alice))

    inventory = inventory!(alice)
    by_id = Map.new(inventory["instances"], &{&1["instance_id"], &1})

    assert inventory["control_drained"] == false

    assert by_id[revoked_worktree_id]["revoked"] == true
    assert by_id[revoked_worktree_id]["revoked_at"] != nil
    assert "revoked" in by_id[revoked_worktree_id]["reasons"]
    assert "worktree" in by_id[revoked_worktree_id]["reasons"]

    assert "worktree_claim" in by_id[revoked_claim_id]["reasons"]
    assert by_id[base_instance.id]["revoked"] == false
    assert "unrevoked" in by_id[base_instance.id]["reasons"]

    for {instance_id, _run, _state} <- active_run_cases do
      assert "active_run" in by_id[instance_id]["reasons"]
    end

    assert "active_switch_handoff" in by_id[handoff_from_id]["reasons"]
    assert "active_switch_handoff" in by_id[handoff_to_id]["reasons"]
    refute Map.has_key?(by_id, terminal_instance_id)
    refute Map.has_key?(by_id, completed_instance_id)
    assert "pausing_task" in by_id[pausing_host_id]["reasons"]
    assert "pausing_task" in by_id[pausing_run_instance_id]["reasons"]

    claims = Map.new(inventory["residuals"]["worktree_claims"], &{&1["worktree_id"], &1})

    assert claims[owner_wt]["owner_run_id"] == base_run_id
    assert claims[owner_wt]["reasons"] == ["owner_run"]
    assert claims[fenced_wt]["fenced_until_stop_of_run_id"] == base_run_id
    assert claims[fenced_wt]["reasons"] == ["fenced_until_stop_of_run"]
    assert claims[switch_wt]["active_switch_id"] == pure_switch_id
    assert claims[switch_wt]["reasons"] == ["active_switch"]

    assert claims[all_wt]["owner_run_id"] == base_run_id
    assert claims[all_wt]["fenced_until_stop_of_run_id"] == base_run_id
    assert claims[all_wt]["active_switch_id"] == all_switch_id

    assert claims[all_wt]["reasons"] == ["active_switch", "fenced_until_stop_of_run", "owner_run"]

    active_run_ids = MapSet.new(inventory["residuals"]["active_runs"], & &1["run_id"])

    for {instance_id, active_run, state} <- active_run_cases do
      entry = Enum.find(inventory["residuals"]["active_runs"], &(&1["run_id"] == active_run.run_id))
      request_id =
        Repo.one!(
          from(r in "runs",
            where: r.id == type(^active_run.run_id, :binary_id),
            select: r.execution_request_id
          )
        )
        |> UUID.string()

      assert entry["instance_id"] == instance_id
      assert entry["state"] == state
      assert entry["execution_request_id"] == request_id
      assert entry["generation"] == 1
      assert entry["access_mode"] == "writer"
      assert MapSet.member?(active_run_ids, active_run.run_id)
    end

    assert MapSet.member?(active_run_ids, base_run_id)
    refute MapSet.member?(active_run_ids, terminal_run.run_id)

    switch_residuals = inventory["residuals"]["active_switch_handoffs"]
    assert [%{"switch_id" => ^active_switch_id, "state" => "pending"}] = switch_residuals
    assert length(switch_residuals) == 1

    pausing_residuals = inventory["residuals"]["pausing_tasks"]
    assert length(pausing_residuals) == 2
    assert Enum.any?(pausing_residuals, &(&1["task_id"] == pausing_host_task and &1["host_instance_id"] == pausing_host_id and &1["pausing_until_stop_of_run_id"] == pausing_host_run.run_id))
    assert Enum.any?(pausing_residuals, &(&1["task_id"] == pausing_nil_task and &1["host_instance_id"] == nil))

    revision = inventory["revision"]

    Repo.update_all(
      from(c in "worktree_claims"),
      set: [owner_run_id: nil, owner_fence: nil, fenced_until_stop_of_run_id: nil, active_switch_id: nil]
    )

    only_claims_cleared = inventory!(alice)
    assert only_claims_cleared["residuals"]["worktree_claims"] == []
    assert only_claims_cleared["control_drained"] == false
    assert only_claims_cleared["revision"] != revision
    revision = only_claims_cleared["revision"]

    Repo.update_all(
      from(r in "runs", where: r.state in ["claimed", "running", "stopping"]),
      set: [state: "succeeded"]
    )

    only_runs_cleared = inventory!(alice)
    assert only_runs_cleared["residuals"]["active_runs"] == []
    assert only_runs_cleared["control_drained"] == false
    assert only_runs_cleared["revision"] != revision
    revision = only_runs_cleared["revision"]

    Repo.update_all(
      from(h in "agent_switch_handoffs", where: h.state in ["pending", "stop_proven"]),
      set: [state: "completed"]
    )

    only_switches_cleared = inventory!(alice)
    assert only_switches_cleared["residuals"]["active_switch_handoffs"] == []
    assert only_switches_cleared["control_drained"] == false
    assert only_switches_cleared["revision"] != revision
    revision = only_switches_cleared["revision"]

    Repo.insert_all("run_admin_stops", [
      %{
        run_id: UUID.dump!(pausing_host_run.run_id),
        instance_id: UUID.dump!(pausing_run_instance_id),
        revoke_epoch: 0,
        recorded_at: now
      },
      %{
        run_id: UUID.dump!(pausing_nil_run.run_id),
        instance_id: UUID.dump!(base_instance.id),
        revoke_epoch: 0,
        recorded_at: now
      }
    ])

    clean = inventory!(alice)
    assert clean["control_drained"] == true
    assert clean["residuals"] == %{
             "worktree_claims" => [],
             "active_runs" => [],
             "active_switch_handoffs" => [],
             "pausing_tasks" => [],
             "active_relay_transfers" => [],
             "unsettled_gdd_intents" => [],
             "unsettled_pr_reviews" => []
           }
    assert clean["revision"] != revision
  end

  test "inventory revision detects worktree registration, claim lock_version bumps, and create-then-settle ABA cycles" do
    alice = user()
    {instance, _token} = instance(alice)

    assert {:ok, %{"drain_id" => _drain_id}} = Cutover.enter_drain(user_credential(alice))

    before = inventory!(alice)
    assert before["control_drained"] == true
    refute Enum.any?(before["instances"], &("worktree" in &1["reasons"]))

    local_worktree_id = "wt-aba-#{System.unique_integer([:positive])}"

    assert {:ok, {:created, _ack}} =
             SymmetryControl.Worktrees.register(
               %{
                 "instance_id" => instance.id,
                 "worktree_id" => local_worktree_id,
                 "git_dir_fs_id" => "git-dir-#{local_worktree_id}",
                 "toplevel_fs_id" => "toplevel-#{local_worktree_id}",
                 "git_common_dir_fs_id" => "common-#{local_worktree_id}",
                 "display_path" => "C:/aba"
               },
               instance_credential(instance)
             )

    after_worktree = inventory!(alice)
    assert after_worktree["revision"] != before["revision"]
    assert Enum.any?(after_worktree["instances"], &(&1["instance_id"] == instance.id and "worktree" in &1["reasons"]))

    assert {:ok, _ack} =
             SymmetryControl.Worktrees.heartbeat(
               %{
                 "instance_id" => instance.id,
                 "worktrees" => [
                   %{"local_worktree_id" => local_worktree_id, "read_only" => %{"branch" => "main"}}
                 ],
                 "harnesses" => [],
                 "harness" => %{}
               },
               instance_credential(instance)
             )

    after_heartbeat = inventory!(alice)
    assert after_heartbeat["revision"] == after_worktree["revision"]

    assert {:ok, {:updated, _ack}} =
             SymmetryControl.Worktrees.register(
               %{
                 "instance_id" => instance.id,
                 "worktree_id" => local_worktree_id,
                 "git_dir_fs_id" => "git-dir-#{local_worktree_id}",
                 "toplevel_fs_id" => "toplevel-#{local_worktree_id}",
                 "git_common_dir_fs_id" => "common-moved-#{local_worktree_id}",
                 "display_path" => "C:/moved"
               },
               instance_credential(instance)
             )

    after_reregister = inventory!(alice)
    assert after_reregister["revision"] != after_worktree["revision"]

    # ABA re-registration back to original display_path/git_common_dir_fs_id must still invalidate
    # the earlier revision via monotonic worktrees.registration_version.
    assert {:ok, {:updated, _ack}} =
             SymmetryControl.Worktrees.register(
               %{
                 "instance_id" => instance.id,
                 "worktree_id" => local_worktree_id,
                 "git_dir_fs_id" => "git-dir-#{local_worktree_id}",
                 "toplevel_fs_id" => "toplevel-#{local_worktree_id}",
                 "git_common_dir_fs_id" => "common-#{local_worktree_id}",
                 "display_path" => "C:/aba"
               },
               instance_credential(instance)
             )

    after_aba_reregister = inventory!(alice)
    assert after_aba_reregister["revision"] != after_reregister["revision"]
    assert after_aba_reregister["revision"] != after_worktree["revision"]

    # Identical no-op re-registration leaves revision stable while heartbeat also stays stable.
    assert {:ok, {:updated, _ack}} =
             SymmetryControl.Worktrees.register(
               %{
                 "instance_id" => instance.id,
                 "worktree_id" => local_worktree_id,
                 "git_dir_fs_id" => "git-dir-#{local_worktree_id}",
                 "toplevel_fs_id" => "toplevel-#{local_worktree_id}",
                 "git_common_dir_fs_id" => "common-#{local_worktree_id}",
                 "display_path" => "C:/aba"
               },
               instance_credential(instance)
             )

    after_noop_reregister = inventory!(alice)
    assert after_noop_reregister["revision"] == after_aba_reregister["revision"]

    worktree_id =
      Repo.one!(
        from(w in "worktrees",
          where:
            w.instance_id == type(^instance.id, :binary_id) and
              w.local_worktree_id == ^local_worktree_id,
          select: w.id
        )
      )

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: UUID.dump!(instance.id),
        worktree_id: worktree_id,
        lock_version: 1
      }
    ])

    after_claim = inventory!(alice)
    assert after_claim["control_drained"] == true
    assert after_claim["residuals"]["worktree_claims"] == []
    assert after_claim["revision"] != after_noop_reregister["revision"]

    Repo.update_all(
      from(c in "worktree_claims",
        where: c.instance_id == type(^instance.id, :binary_id) and c.worktree_id == ^worktree_id
      ),
      set: [lock_version: 2]
    )

    after_version_bump = inventory!(alice)
    assert after_version_bump["revision"] != after_claim["revision"]
    assert after_version_bump["residuals"]["worktree_claims"] == []

    run_fx = run(instance)
    with_active_run = inventory!(alice)
    assert with_active_run["control_drained"] == false
    assert Enum.any?(with_active_run["residuals"]["active_runs"], &(&1["run_id"] == run_fx.run_id))
    assert with_active_run["revision"] != after_version_bump["revision"]

    Repo.update_all(
      from(r in "runs", where: r.id == type(^run_fx.run_id, :binary_id)),
      set: [state: "succeeded"]
    )

    after_settlement = inventory!(alice)
    assert after_settlement["control_drained"] == true
    assert after_settlement["residuals"]["active_runs"] == []
    assert after_settlement["revision"] != with_active_run["revision"]
    assert after_settlement["revision"] != after_version_bump["revision"]
  end
end
