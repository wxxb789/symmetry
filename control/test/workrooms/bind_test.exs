defmodule SymmetryControl.Workrooms.BindTest do
  @moduledoc "Driver-consented initial binding of a Task to a physical worktree."
  use SymmetryControl.DataCase

  alias SymmetryControl.Execution.Forfeit
  alias SymmetryControl.Fixtures.Gdd, as: GddFixtures
  alias SymmetryControl.Gdd
  alias SymmetryControl.Workrooms.Bind
  alias SymmetryControl.Workrooms.SnapshotRelay
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees

  setup do
    %{world: World.new(bind: false)}
  end

  defp task(world), do: row!("tasks", id: world.task_id)

  defp bind(world, overrides \\ %{}, session \\ nil) do
    attrs =
      Map.merge(
        %{
          instance_id: world.instance.id,
          local_worktree_id: world.worktree.local_id,
          expected_driver_revision: task(world).driver_revision
        },
        overrides
      )

    Bind.bind_task(world.task_id, session || world.session, attrs)
  end

  defp state_version(world), do: row!("workrooms", id: world.room_id).state_version

  test "binds once, bumps the room once and replays the same target without writes", %{world: world} do
    before = state_version(world)

    assert {:ok, bound} = bind(world)

    assert bound["host_instance_id"] == world.instance.id
    assert bound["worktree_id"] == world.worktree.id
    assert bound["local_worktree_id"] == world.worktree.local_id
    assert bound["replayed"] == false
    assert state_version(world) == before + 1
    stored = task(world)

    assert {:ok, replay} = bind(world)
    assert replay == %{bound | "replayed" => true}
    assert task(world) == stored
    assert state_version(world) == before + 1
  end

  test "refusals leave the Task unbound", %{world: world} do
    member = Fixtures.sign_in()
    member_user = Fixtures.user()
    foreign = Fixtures.enroll(member_user)
    revoked = Fixtures.enroll(world.user)
    revoked_tree = Fixtures.worktree(revoked)
    :ok = Forfeit.revoke_instance(revoked.id, world.user.id)
    revision = task(world).driver_revision

    assert bind(world, %{}, member) == {:error, :driver_required}
    assert bind(world, %{expected_driver_revision: revision + 1}) == {:error, :driver_revision_mismatch}

    assert bind(world, %{instance_id: foreign.id, local_worktree_id: Fixtures.worktree(foreign).local_id}) ==
             {:error, :instance_not_found}

    assert bind(world, %{instance_id: revoked.id, local_worktree_id: revoked_tree.local_id}) ==
             {:error, :instance_not_found}

    assert bind(world, %{local_worktree_id: Fixtures.sha256("unregistered")}) == {:error, :worktree_not_found}

    # Once the driver seat moves, the former driver is refused.
    update!("tasks", [id: world.task_id], driver_user_id: member_user.id)
    assert bind(world) == {:error, :driver_required}

    assert %{host_instance_id: nil, worktree_id: nil} = task(world)
  end

  test "the binding is initial-only", %{world: world} do
    {:ok, _} = bind(world)
    stored = task(world)
    second = Fixtures.enroll(world.user)
    next_driver = Fixtures.user()

    assert bind(world, %{local_worktree_id: Fixtures.worktree(world.instance).local_id}) == {:error, :binding_exists}

    assert bind(world, %{instance_id: second.id, local_worktree_id: Fixtures.worktree(second).local_id}) ==
             {:error, :binding_exists}

    update!("tasks", [id: world.task_id], driver_user_id: next_driver.id)
    theirs = Fixtures.enroll(next_driver)

    assert bind(
             world,
             %{instance_id: theirs.id, local_worktree_id: Fixtures.worktree(theirs).local_id},
             Fixtures.sign_in(next_driver)
           ) == {:error, :binding_exists}

    assert Map.take(task(world), [:host_instance_id, :worktree_id]) ==
             Map.take(stored, [:host_instance_id, :worktree_id])
  end

  test "after Bind, chat and GDD writers are admitted, start and publish", %{world: world} do
    Fixtures.bundle_revision()

    resume = fn ->
      current = task(world)

      Gdd.resume_gdd(world.task_id, world.session, %{
        expected_driver_revision: current.driver_revision,
        expected_mode_generation: current.mode_generation
      })
    end

    assert resume.() == {:error, :binding_required}
    {:ok, _} = bind(world)

    chat = World.run!(world)
    turn = World.start_turn!(world, chat)
    assert {:ok, _} = World.publish(world, chat, turn.turn_id, "done")
    {:ok, _} = World.settle(chat)
    {:ok, _} = World.release(world, chat)

    assert {:ok, _} = resume.()
    stage = GddFixtures.stage_run!(world, "implement")
    assert World.claim(world).owner_run_id == stage.run_id
  end

  test "nothing a host does on an unbound Task binds it or leaves rows", %{world: world} do
    {:ok, _} =
      Worktrees.register(Fixtures.worktree_registration(world.instance), world.instance.credential)

    {:ok, _} =
      Worktrees.heartbeat(
        %{"instance_id" => world.instance.id, "worktrees" => [%{"local_worktree_id" => world.worktree.local_id}]},
        world.instance.credential
      )

    run = World.run!(world, access: :readonly)

    assert SnapshotRelay.report_diff_projection(world.task_id, world.instance.credential, %{
             run_id: run.run_id,
             claim_id: run.claim_id,
             local_worktree_id: world.worktree.local_id
           }) == {:error, :host_instance_mismatch}

    assert World.release(world, run) == {:error, :worktree_claim_not_found}
    assert World.no_launch_stop(world, run) == {:error, :host_instance_mismatch}

    assert Switches.initiate(world.task_id, world.session, %{
             to_agent_profile: "claude",
             from_run_id: run.run_id,
             expected_driver_revision: task(world).driver_revision
           }) == {:error, :worktree_required}

    assert SnapshotRelay.stage_candidate(world.task_id, world.instance.credential, %{
             target_instance_id: Fixtures.enroll(world.user).id,
             candidate_oid: Fixtures.oid(),
             file_manifest_sha256: Fixtures.sha256("manifest"),
             manifest: %{"entries" => [], "total_bytes" => 0}
           }) == {:error, :host_instance_mismatch}

    assert %{host_instance_id: nil, worktree_id: nil} = task(world)

    for table <- ~w(worktree_claims run_stops run_no_launch_stops agent_switch_handoffs worktree_relay_transfers) do
      assert count(table) == 0, table
    end
  end
end
