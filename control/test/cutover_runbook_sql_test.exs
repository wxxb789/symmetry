defmodule SymmetryControl.CutoverRunbookSqlTest do
  use SymmetryControl.DataCase, async: false

  import SymmetryControl.AuthFixtures
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Cutover
  alias SymmetryControl.Predicates
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID

  setup do
    :ok = SymmetryControl.CutoverTestSupport.reset_store!()
    :ok
  end

  test "every PostgreSQL diagnostic query in docs/runbooks/deployment.md §11.1 detects active drain and residuals" do
    runbook_path = Path.expand("../../docs/runbooks/deployment.md", __DIR__)
    content = File.read!(runbook_path)

    [_, step3_and_after] = String.split(content, "#### Step 3", parts: 2)
    [step3_section | _] = String.split(step3_and_after, "#### Step 4", parts: 2)

    [_, sql_block] = Regex.run(~r/```sql\s*(.*?)\s*```/s, step3_section)

    statements =
      sql_block
      |> String.split(";")
      |> Enum.map(&String.trim/1)
      |> Enum.reject(&(&1 == ""))

    assert length(statements) == 2

    # Empty baseline: drain inactive and the shared residual view reports drained.
    [drain_stmt, residual_stmt] = statements
    assert {:ok, %Postgrex.Result{rows: [["inactive", nil, 0, 0]]}} = Repo.query(drain_stmt, [])
    assert {:ok, %Postgrex.Result{rows: [[0, 0, 0, 0, 0, 0, 0, 0, true]]}} = Repo.query(residual_stmt, [])

    # Seed active drain + one residual across every Control residual class.
    alice = user()
    {inst, _tok} = instance(alice)
    project_id = project()
    repository_id = repository(project_id, %{full_name: "acme/runbook", external_id: "repo-rb"})
    worktree_id = worktree(inst)
    task_id = task(project_id, alice, %{host_instance_id: inst.id, worktree_id: worktree_id})
    room_id = workroom(project_id, %{task_id: task_id})
    run_fx = run(inst, alice, room_id, %{task_id: task_id, access_mode: "writer"})

    {:ok, %{"drain_id" => drain_id}} = Cutover.enter_drain(user_credential(alice))

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: UUID.dump!(inst.id),
        worktree_id: UUID.dump!(worktree_id),
        owner_run_id: UUID.dump!(run_fx.run_id),
        lock_version: 1
      }
    ])

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: UUID.dump!(task_id),
        worktree_id: UUID.dump!(worktree_id),
        switch_id: UUID.dump!(Ecto.UUID.generate()),
        from_run_id: UUID.dump!(run_fx.run_id),
        from_fence: %{},
        state: "pending"
      }
    ])

    Repo.insert_all("worktree_relay_transfers", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        task_id: UUID.dump!(task_id),
        workroom_id: UUID.dump!(room_id),
        source_instance_id: UUID.dump!(inst.id),
        source_worktree_id: UUID.dump!(worktree_id),
        target_instance_id: UUID.dump!(inst.id),
        candidate_oid: String.duplicate("a", 40),
        file_manifest_sha256: String.duplicate("b", 64),
        state: "reserved",
        expires_at: DateTime.shift(DateTime.utc_now(), hour: 1)
      }
    ])

    Repo.insert_all("gdd_stage_intents", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        task_id: UUID.dump!(task_id),
        mode_generation: 1,
        stage: "review",
        subject_commit_oid: String.duplicate("c", 40),
        contract_rev: 1,
        check_policy_sha256: :binary.copy(<<7>>, 32),
        admitted_instance_id: UUID.dump!(inst.id),
        admitted_run_id: UUID.dump!(run_fx.run_id),
        action_key: "gdd:stage:review:#{String.duplicate("0", 63)}",
        state: "dispatch_admitted"
      }
    ])

    now = DateTime.utc_now()

    Repo.insert_all("pr_review_requests", [
      %{
        id: UUID.dump!(Ecto.UUID.generate()),
        repository_id: UUID.dump!(repository_id),
        task_id: UUID.dump!(task_id),
        provider: "github",
        pr_number: 1,
        base_oid: String.duplicate("d", 40),
        head_oid: String.duplicate("e", 40),
        is_draft: false,
        trigger_policy_rev: 1,
        semantic_key: "rb-pr-1",
        action_key: "prreview:submit:rb1",
        mode_generation: 1,
        assigned_poster_instance_id: UUID.dump!(inst.id),
        admitted_instance_id: UUID.dump!(inst.id),
        state: "dispatch_admitted",
        runner_profile: "tool_free_api_v1",
        review_body: "Runbook SQL test.",
        reviewed_head_oid: String.duplicate("e", 40),
        inserted_at: now,
        updated_at: now
      }
    ])

    assert {:ok, %Postgrex.Result{rows: [["draining", drain_bin, 1, 1]]}} = Repo.query(drain_stmt, [])
    assert UUID.string(drain_bin) == drain_id

    assert {:ok, %Postgrex.Result{rows: [[1, 1, 1, 1, 1, 1, 1, 1, false]]}} = Repo.query(residual_stmt, [])

    residuals = Predicates.drain_residuals()
    assert residuals.live_runs == 1
    assert residuals.occupied_worktrees == 1
    assert residuals.open_claims == 1
    assert residuals.pausing_tasks == 1
    assert residuals.active_switch_handoffs == 1
    assert residuals.active_relay_transfers == 1
    assert residuals.unsettled_gdd_intents == 1
    assert residuals.unsettled_pr_reviews == 1
    refute Predicates.control_drained?()
    assert {:ok, inventory} = Cutover.inventory(user_credential(alice))
    assert inventory["control_drained"] == false
  end
end
