defmodule SymmetryControlWeb.CutoverInventoryResidualsTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import SymmetryControl.AutomationFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Cutover
  alias SymmetryControl.Predicates
  alias SymmetryControl.Repo
  alias SymmetryControl.Settings
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees.WriterLock

  @subject String.duplicate("1", 40)
  @base String.duplicate("2", 40)

  @empty_residuals %{
    "worktree_claims" => [],
    "active_runs" => [],
    "active_switch_handoffs" => [],
    "pausing_tasks" => [],
    "active_relay_transfers" => [],
    "unsettled_gdd_intents" => [],
    "unsettled_pr_reviews" => []
  }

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

  defp inventory!(operator) do
    response = Phoenix.ConnTest.get(operator_conn(operator), "/api/v2/cutover/inventory")
    assert response.status == 200
    json_body(response)
  end

  defp assert_all_empty!(inventory) do
    assert inventory["control_drained"] == true
    assert inventory["residuals"] == @empty_residuals
  end

  defp assert_only_residual!(inventory, key) do
    assert inventory["control_drained"] == false

    for {other_key, rows} <- Map.delete(inventory["residuals"], key) do
      assert rows == [], "expected residual #{other_key} to be empty, got: #{inspect(rows)}"
    end

    assert inventory["residuals"][key] != []
  end

  defp find_reason_inventory!(operator, instance_id, reason) do
    inventory = inventory!(operator)
    entry = Enum.find(inventory["instances"], &(&1["instance_id"] == instance_id))
    assert entry, "expected instance #{instance_id} to remain in inventory"
    assert reason in entry["reasons"]
    entry
  end

  defp enter_drained_context do
    alice = user()
    project_id = project()
    {instance, _token} = instance(alice)
    worktree_id = worktree(instance)
    task_id = task(project_id, alice, %{host_instance_id: instance.id, worktree_id: worktree_id})
    room_id = workroom(project_id, %{task_id: task_id, max_agent_hops: 3})

    assert {:ok, %{"state" => "draining"}} = Cutover.enter_drain(user_credential(alice))

    %{
      operator: alice,
      project_id: project_id,
      instance: instance,
      worktree_id: worktree_id,
      task_id: task_id,
      room_id: room_id
    }
  end

  defp settle_run!(run_id) do
    Repo.update_all(
      from(r in "runs", where: r.id == type(^run_id, :binary_id)),
      set: [state: "succeeded"]
    )
  end

  defp resolve_writer!(run_id, instance_id) do
    Repo.insert_all("run_admin_stops", [
      %{
        run_id: UUID.dump!(run_id),
        instance_id: UUID.dump!(instance_id),
        revoke_epoch: 0,
        recorded_at: DateTime.utc_now()
      }
    ])
  end

  test "worktree_claims alone blocks control_drained and clearing it restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    run_fx = run(ctx.instance, ctx.operator, ctx.room_id, %{task_id: ctx.task_id, target_agent_profile: "codex"})
    settle_run!(run_fx.run_id)
    resolve_writer!(run_fx.run_id, ctx.instance.id)

    Repo.insert_all("worktree_claims", [
      %{
        instance_id: UUID.dump!(ctx.instance.id),
        worktree_id: UUID.dump!(ctx.worktree_id),
        owner_run_id: UUID.dump!(run_fx.run_id),
        owner_fence: %{"claim_id" => run_fx.claim_id},
        lock_version: 3
      }
    ])

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "worktree_claims")
    assert [entry] = inventory["residuals"]["worktree_claims"]
    assert entry["instance_id"] == ctx.instance.id
    assert entry["worktree_id"] == ctx.worktree_id
    assert entry["owner_run_id"] == run_fx.run_id
    assert entry["active_switch_id"] == nil
    assert entry["fenced_until_stop_of_run_id"] == nil
    assert entry["lock_version"] == 3
    assert entry["reasons"] == ["owner_run"]

    Repo.delete_all(from(c in "worktree_claims"))
    assert_all_empty!(inventory!(ctx.operator))
  end

  test "active_runs alone blocks control_drained and settling the run restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    run_fx = run(ctx.instance, ctx.operator, ctx.room_id, %{task_id: ctx.task_id, target_agent_profile: "codex", access_mode: "readonly"})

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "active_runs")
    assert [entry] = inventory["residuals"]["active_runs"]
    assert entry["run_id"] == run_fx.run_id
    assert entry["instance_id"] == ctx.instance.id
    assert entry["state"] == "running"
    assert entry["generation"] == 1
    assert entry["access_mode"] == "readonly"
    _ = find_reason_inventory!(ctx.operator, ctx.instance.id, "active_run")

    settle_run!(run_fx.run_id)
    assert_all_empty!(inventory!(ctx.operator))
  end

  test "active_switch_handoffs alone (including stop_proven) blocks control_drained and completion restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    run_fx = run(ctx.instance, ctx.operator, ctx.room_id, %{task_id: ctx.task_id, target_agent_profile: "codex"})
    settle_run!(run_fx.run_id)
    resolve_writer!(run_fx.run_id, ctx.instance.id)
    switch_id = Ecto.UUID.generate()

    Repo.insert_all("agent_switch_handoffs", [
      %{
        task_id: UUID.dump!(ctx.task_id),
        worktree_id: UUID.dump!(ctx.worktree_id),
        switch_id: UUID.dump!(switch_id),
        from_run_id: UUID.dump!(run_fx.run_id),
        from_fence: %{"claim_id" => run_fx.claim_id},
        state: "stop_proven"
      }
    ])

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "active_switch_handoffs")
    assert [entry] = inventory["residuals"]["active_switch_handoffs"]
    assert entry["switch_id"] == switch_id
    assert entry["task_id"] == ctx.task_id
    assert entry["worktree_id"] == ctx.worktree_id
    assert entry["from_run_id"] == run_fx.run_id
    assert entry["to_run_id"] == nil
    assert entry["state"] == "stop_proven"
    _ = find_reason_inventory!(ctx.operator, ctx.instance.id, "active_switch_handoff")

    Repo.update_all(
      from(h in "agent_switch_handoffs", where: h.switch_id == type(^switch_id, :binary_id)),
      set: [state: "completed"]
    )

    assert_all_empty!(inventory!(ctx.operator))
  end

  test "pausing_tasks alone blocks control_drained until matching stop evidence is stored" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    run_fx = run(ctx.instance, ctx.operator, ctx.room_id, %{task_id: ctx.task_id, target_agent_profile: "codex"})
    settle_run!(run_fx.run_id)

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "pausing_tasks")
    assert [entry] = inventory["residuals"]["pausing_tasks"]
    assert entry["task_id"] == ctx.task_id
    assert entry["pausing_until_stop_of_run_id"] == run_fx.run_id
    assert entry["host_instance_id"] == ctx.instance.id
    _ = find_reason_inventory!(ctx.operator, ctx.instance.id, "pausing_task")
    refute Predicates.pause_satisfied?(ctx.task_id)

    claim(ctx.instance, ctx.worktree_id, run_fx)

    assert {:ok, %{released: true}} =
             WriterLock.release!(ctx.worktree_id, instance_credential(ctx.instance), %{
               stop_proof: stop_proof(run_fx)
             })

    assert_all_empty!(inventory!(ctx.operator))
  end

  test "active_relay_transfers alone blocks control_drained, references both instances, and completion restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    {target, _target_token} = instance(ctx.operator)
    target_worktree_id = worktree(target)
    assert :ok = Accounts.revoke_instance(target.id, ctx.operator.id)
    transfer_id = Ecto.UUID.generate()

    Repo.insert_all("worktree_relay_transfers", [
      %{
        id: UUID.dump!(transfer_id),
        task_id: UUID.dump!(ctx.task_id),
        workroom_id: UUID.dump!(ctx.room_id),
        source_instance_id: UUID.dump!(ctx.instance.id),
        source_worktree_id: UUID.dump!(ctx.worktree_id),
        target_instance_id: UUID.dump!(target.id),
        candidate_oid: String.duplicate("a", 40),
        file_manifest_sha256: String.duplicate("b", 64),
        state: "reserved",
        consented_by_user_id: UUID.dump!(ctx.operator.id),
        consented_at: DateTime.utc_now(),
        expires_at: DateTime.add(DateTime.utc_now(), 3_600, :second),
        verified_target_worktree_id: UUID.dump!(target_worktree_id)
      }
    ])

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "active_relay_transfers")
    assert [entry] = inventory["residuals"]["active_relay_transfers"]
    assert entry["transfer_id"] == transfer_id
    assert entry["task_id"] == ctx.task_id
    assert entry["workroom_id"] == ctx.room_id
    assert entry["source_instance_id"] == ctx.instance.id
    assert entry["source_worktree_id"] == ctx.worktree_id
    assert entry["target_instance_id"] == target.id
    assert entry["verified_target_worktree_id"] == target_worktree_id
    assert entry["state"] == "reserved"

    source_entry = find_reason_inventory!(ctx.operator, ctx.instance.id, "active_relay_transfer")
    assert source_entry["revoked"] == false

    target_entry = find_reason_inventory!(ctx.operator, target.id, "active_relay_transfer")
    assert target_entry["revoked"] == true
    assert "revoked" in target_entry["reasons"]

    Repo.update_all(
      from(t in "worktree_relay_transfers", where: t.id == type(^transfer_id, :binary_id)),
      set: [state: "transferred"]
    )

    assert_all_empty!(inventory!(ctx.operator))
  end

  test "unsettled_gdd_intents alone blocks control_drained, references admitted and owning-run instances, and settlement restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    {admitted_instance, _} = instance(ctx.operator)
    {run_instance, _} = instance(ctx.operator)
    assert :ok = Accounts.revoke_instance(admitted_instance.id, ctx.operator.id)
    assert :ok = Accounts.revoke_instance(run_instance.id, ctx.operator.id)
    run_fx = run(run_instance)
    settle_run!(run_fx.run_id)
    intent_id = Ecto.UUID.generate()
    action_key = "gdd:stage:review:#{String.duplicate("0", 63)}"

    Repo.insert_all("gdd_stage_intents", [
      %{
        id: UUID.dump!(intent_id),
        task_id: UUID.dump!(ctx.task_id),
        mode_generation: 1,
        stage: "review",
        subject_commit_oid: @subject,
        contract_rev: 1,
        check_policy_sha256: :binary.copy(<<7>>, 32),
        admitted_instance_id: UUID.dump!(admitted_instance.id),
        admitted_run_id: UUID.dump!(run_fx.run_id),
        action_key: action_key,
        state: "potentially_issued"
      }
    ])

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "unsettled_gdd_intents")
    assert [entry] = inventory["residuals"]["unsettled_gdd_intents"]
    assert entry["intent_id"] == intent_id
    assert entry["task_id"] == ctx.task_id
    assert entry["stage"] == "review"
    assert entry["action_key"] == action_key
    assert entry["state"] == "potentially_issued"
    assert entry["admitted_instance_id"] == admitted_instance.id
    assert entry["admitted_run_id"] == run_fx.run_id

    admitted_entry = find_reason_inventory!(ctx.operator, admitted_instance.id, "unsettled_gdd_intent")
    assert admitted_entry["revoked"] == true

    run_entry = find_reason_inventory!(ctx.operator, run_instance.id, "unsettled_gdd_intent")
    assert run_entry["revoked"] == true

    Repo.update_all(
      from(g in "gdd_stage_intents", where: g.id == type(^intent_id, :binary_id)),
      set: [state: "succeeded"]
    )

    assert_all_empty!(inventory!(ctx.operator))
  end

  test "unsettled_pr_reviews alone blocks control_drained, references admitted and poster instances, and settlement restores true" do
    ctx = enter_drained_context()
    assert_all_empty!(inventory!(ctx.operator))

    repository_id = repository(ctx.project_id, %{full_name: "acme/residuals", external_id: "repo-residuals"})
    {admitted_instance, _} = instance(ctx.operator)
    {poster_instance, _} = instance(ctx.operator)
    assert :ok = Accounts.revoke_instance(admitted_instance.id, ctx.operator.id)
    assert :ok = Accounts.revoke_instance(poster_instance.id, ctx.operator.id)
    request_id = Ecto.UUID.generate()
    action_key = "prreview:submit:#{String.duplicate("1", 40)}"

    Repo.insert_all("pr_review_requests", [
      %{
        id: UUID.dump!(request_id),
        repository_id: UUID.dump!(repository_id),
        task_id: UUID.dump!(ctx.task_id),
        provider: "github",
        pr_number: 12,
        base_oid: @base,
        head_oid: @subject,
        is_draft: false,
        trigger_policy_rev: 1,
        semantic_key: "residual-semantic-#{request_id}",
        action_key: action_key,
        mode_generation: 1,
        assigned_poster_instance_id: UUID.dump!(poster_instance.id),
        admitted_instance_id: UUID.dump!(admitted_instance.id),
        admitted_poster_actor: "symmetry-bot",
        state: "potentially_issued",
        review_body: "Residual review.",
        reviewed_head_oid: @subject
      }
    ])

    inventory = inventory!(ctx.operator)
    assert_only_residual!(inventory, "unsettled_pr_reviews")
    assert [entry] = inventory["residuals"]["unsettled_pr_reviews"]
    assert entry["request_id"] == request_id
    assert entry["task_id"] == ctx.task_id
    assert entry["action_key"] == action_key
    assert entry["state"] == "potentially_issued"
    assert entry["admitted_instance_id"] == admitted_instance.id
    assert entry["assigned_poster_instance_id"] == poster_instance.id

    admitted_entry = find_reason_inventory!(ctx.operator, admitted_instance.id, "unsettled_pr_review")
    assert admitted_entry["revoked"] == true

    poster_entry = find_reason_inventory!(ctx.operator, poster_instance.id, "unsettled_pr_review")
    assert poster_entry["revoked"] == true

    Repo.update_all(
      from(r in "pr_review_requests", where: r.id == type(^request_id, :binary_id)),
      set: [state: "succeeded"]
    )

    assert_all_empty!(inventory!(ctx.operator))
  end
end
