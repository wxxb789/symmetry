defmodule SymmetryControl.Execution.ForfeitTest do
  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Execution.ForfeitLedger
  alias SymmetryControl.Execution.ForfeitWorker
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Switches

  setup do
    World.freeze!()
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp run_row(run), do: row!("runs", id: run.run_id)
  defp request_state(run), do: row!("execution_requests", id: run.request_id).state
  defp stops(run), do: count("run_admin_stops", run_id: run.run_id)
  defp ledgers(world), do: rows("instance_forfeits", instance_id: world.instance.id)

  # A revocation that committed its intent but crashed before settling.
  defp revoke_without_settling!(world) do
    now = DateTime.utc_now()
    update!("instances", [id: world.instance.id], revoked_at: now, revoke_epoch: 1)
    dump = &Ecto.UUID.dump!/1

    {:ok, :ok} =
      Repo.transaction(fn ->
        ForfeitLedger.record_pending!(dump.(world.instance.id), 1, dump.(world.user.id), false, now)
      end)

    %{
      "instance_id" => world.instance.id,
      "revoke_epoch" => 1,
      "authority_user_id" => world.user.id,
      "declared_lost" => false
    }
  end

  test "revocation forfeits unended Runs, holds Requests and writes one administrative stop per unstopped writer",
       %{world: world, run: writer} do
    reader = World.run!(world, access: :readonly, agent: "claude_code")
    bystander = World.new(user: world.user)
    other = World.run!(bystander)
    binding = row!("tasks", id: world.task_id)

    assert :ok = World.revoke(world)

    for run <- [writer, reader] do
      assert run_row(run).state == "forfeited"
      assert request_state(run) == "held_for_human"
    end

    assert {stops(writer), stops(reader)} == {1, 0}
    assert %{owner_run_id: nil} = World.claim(world)

    assert Map.take(row!("tasks", id: world.task_id), [:worktree_id, :host_instance_id]) ==
             Map.take(binding, [:worktree_id, :host_instance_id])

    assert run_row(other).state == "claimed"
    assert World.claim(bystander).owner_run_id == other.run_id

    assert [%{forfeited_runs: 2, administrative_stops: 1, preserved_terminals: 0}] = ledgers(world)
  end

  test "readback lists the ledger and administrative stops with nothing live or occupied", %{world: world, run: run} do
    :ok = World.revoke(world)
    worktree_id = world.worktree.id
    user_id = world.user.id
    run_id = run.run_id

    assert {:ok, readback} = Forfeit.readback(world.instance.id)
    assert %{"revoked" => true, "revoke_epoch" => 1, "live_run_ids" => [], "occupied_worktrees" => []} = readback

    assert [
             %{
               "revoke_epoch" => 1,
               "authority_user_id" => ^user_id,
               "declared_lost" => false,
               "forfeited_runs" => 1,
               "administrative_stops" => 1,
               "preserved_terminals" => 0,
               "settled_at" => "" <> _
             }
           ] = readback["forfeits"]

    assert [%{"run_id" => ^run_id, "worktree_id" => ^worktree_id, "revoke_epoch" => 1}] =
             readback["administrative_stops"]
  end

  test "a pending forfeit reads back unsettled and blocks re-rotation until its recovery job settles it", %{
    world: world,
    run: run
  } do
    args = revoke_without_settling!(world)
    assert {:ok, %{"forfeits" => [%{"settled_at" => nil}]}} = Forfeit.readback(world.instance.id)

    assert {:error, :instance_revoked} =
             Repo.transaction(fn -> ForfeitLedger.assert_none_pending!(world.instance.id) end)

    assert :ok = ForfeitWorker.perform(%Oban.Job{args: args})
    assert :ok = ForfeitWorker.perform(%Oban.Job{args: args})

    assert run_row(run).state == "forfeited"
    assert stops(run) == 1
    assert [%{settled_at: %DateTime{}, forfeited_runs: 1}] = ledgers(world)
  end

  test "re-enrollment settles a pending revocation first, even when enrollment then fails", %{
    world: world,
    run: run
  } do
    revoke_without_settling!(world)

    assert {:error, _} =
             Accounts.re_enroll_instance(world.instance.id, "not-a-token", Fixtures.instance_attrs())

    assert run_row(run).state == "forfeited"
    assert [%{settled_at: %DateTime{}}] = ledgers(world)
  end

  test "revocation rejects instance and run credentials, including late writes", %{world: world, run: run} do
    pending = World.request!(world, access: :readonly, agent: "claude_code")
    :ok = World.revoke(world)

    assert {:error, :credential_revoked} = Accounts.authenticate_instance(world.instance.token)
    assert {:error, :credential_revoked} = Accounts.authenticate_run(run.run_id, run.token)
    assert {:error, :credential_revoked} = World.settle(run)

    assert {:error, :credential_revoked} =
             Runs.record_progress(run.run_id, %{claim_id: run.claim_id}, run.credential)

    assert {:error, :credential_revoked} = World.release(world, run)
    assert {:error, :credential_revoked} = World.admit(world, %{request_id: pending})
  end

  test "only the owner may revoke or forfeit, and an active instance needs declared_lost", %{world: world, run: run} do
    stranger = Fixtures.user()
    forfeit = &Forfeit.forfeit_instance(world.instance.id, &1, &2)

    assert {:error, :instance_not_revoked} = forfeit.(world.user.id, [])
    assert {:error, :not_found} = forfeit.(stranger.id, declared_lost: true)
    assert {:error, :not_found} = Forfeit.revoke_instance(world.instance.id, stranger.id)
    assert {:error, :not_found} = Accounts.revoke_instance(world.instance.id, stranger.id)
    assert run_row(run).state == "claimed"
    assert ledgers(world) == []

    assert {:ok, %{"declared_lost" => true, "forfeited_runs" => 1}} = forfeit.(world.user.id, declared_lost: true)

    assert {:error, :stale_revoke_epoch} = Forfeit.settle_instance(world.instance.id, 2, world.user.id, false)

    update!("instances", [id: world.instance.id], revoked_at: nil)
    assert {:error, :instance_not_revoked} = forfeit.(world.user.id, [])
  end

  test "repeating an epoch replays its counts and never touches a successor claim", %{world: world, run: run} do
    assert {:ok, %{"outcome" => "accepted"} = first} = World.forfeit(world, declared_lost: true)

    successor_instance = Fixtures.enroll(world.user)
    successor = %{world | instance: successor_instance, worktree: Fixtures.worktree(successor_instance)}
    update!("tasks", [id: world.task_id], host_instance_id: nil, worktree_id: nil)
    World.bind!(successor)
    replacement = World.run!(successor)

    assert :ok = World.revoke(world)
    assert {:ok, replay} = World.forfeit(world)
    assert replay == Map.put(first, "outcome", "replayed")
    assert {length(ledgers(world)), stops(run)} == {1, 1}
    assert World.claim(successor).owner_run_id == replacement.run_id
  end

  test "a preserved terminal of an older generation does not hold a re-admitted Request", %{world: world, run: run} do
    {:ok, _} = World.settle(run, "failed")
    update!("execution_requests", [id: run.request_id], current_generation: 2, state: "running")

    :ok = World.revoke(world)

    assert request_state(run) == "running"
    assert run_row(run).state == "failed"
  end

  test "a real Stop Proof and its terminal are kept and get no administrative stop", %{world: world, run: run} do
    {:ok, _} = World.settle(run)
    {:ok, _} = World.release(world, run)
    before = run_row(run)

    assert {:ok, %{"administrative_stops" => 0, "preserved_terminals" => 1}} =
             World.forfeit(world, declared_lost: true)

    assert run_row(run) == before
    assert stops(run) == 0
    assert count("run_stops", run_id: run.run_id) == 1
  end

  describe "with an Agent Switch in flight" do
    setup %{world: world, run: run} do
      %{switch_id: World.initiate_switch!(world, run)}
    end

    defp wakes(world), do: count("execution_requests", task_id: world.task_id, target_agent_profile: "claude_code")

    # Forfeiture revokes the instance token, so re-enrolled credentials are what remain to be judged.
    defp reinstate!(world), do: update!("instances", [id: world.instance.id], revoked_at: nil)

    test "forfeiture is not WaitStopped: the switch stays unproven and nothing wakes the target", ctx do
      %{world: world, run: run, switch_id: switch_id} = ctx
      revoked = world.instance.credential
      :ok = World.revoke(world)

      assert {:error, :credential_revoked} =
               Runs.record_stop_proof(switch_id, World.switch_stop_body(switch_id, World.stop_proof(run)), revoked)

      assert {:error, :credential_revoked} =
               Switches.complete(switch_id, revoked, World.switch_completion(run, switch_id))

      reinstate!(world)
      credential = world.instance.credential

      assert {:error, :stop_not_proven} =
               Switches.complete(switch_id, credential, World.switch_completion(run, switch_id))

      assert {:error, :ownership_lost} =
               Runs.record_stop_proof(switch_id, World.switch_stop_body(switch_id, World.stop_proof(run)), credential)

      assert {:error, :worktree_claim_not_found} = World.release(world, run)
      assert row!("agent_switch_handoffs", switch_id: switch_id).state == "pending"
      assert wakes(world) == 0
    end

    test "forfeiture after a proven switch stop drops the remaining fence", ctx do
      %{world: world, run: run, switch_id: switch_id} = ctx
      credential = world.instance.credential

      {:ok, {:accepted, _}} =
        Runs.record_stop_proof(switch_id, World.switch_stop_body(switch_id, World.stop_proof(run)), credential)

      :ok = World.revoke(world)
      assert %{active_switch_id: nil, fenced_until_stop_of_run_id: nil} = World.claim(world)

      assert {:error, :credential_revoked} =
               Switches.complete(switch_id, credential, World.switch_completion(run, switch_id))

      assert {:error, :credential_revoked} = World.release(world, run)

      reinstate!(world)

      assert {:error, :switch_fence_lost} =
               Switches.complete(switch_id, credential, World.switch_completion(run, switch_id))

      assert wakes(world) == 0
    end
  end
end
