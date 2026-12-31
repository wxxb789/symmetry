defmodule SymmetryControl.Worktrees.NoLaunchStopTest do
  @moduledoc "Release of a writer that Control verifies never launched (`release({:no_launch, ..})`)."
  use SymmetryControl.DataCase

  alias Phoenix.Socket.Broadcast
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControl.Worktrees.Occupancy

  setup do
    world = World.new()
    %{world: world, run: World.run!(world)}
  end

  defp claim_key(world), do: [instance_id: world.instance.id, worktree_id: world.worktree.id]
  defp state_version(world), do: row!("workrooms", id: world.room_id).state_version

  test "writes its own fact, clears the claim and replays without touching a successor", %{world: world, run: run} do
    {:ok, _} = World.settle_prelaunch(run)
    ended = row!("runs", id: run.run_id)
    version = World.claim(world).lock_version
    rooms_before = state_version(world)
    Notify.subscribe(world.room_id)

    assert {:ok, ack} = World.no_launch_stop(world, run)

    assert ack.lock_version == version + 1
    assert %{owner_run_id: nil, owner_fence: nil} = World.claim(world)
    assert state_version(world) > rooms_before
    assert_received %Broadcast{event: "room:state_updated"}
    assert count("run_no_launch_stops") == 1
    assert count("run_stops") == 0
    assert row!("runs", id: run.run_id) == ended

    successor = World.run!(world)
    claim = World.claim(world)

    assert World.no_launch_stop(world, run) == {:ok, ack}
    assert World.claim(world) == claim
    assert claim.owner_run_id == successor.run_id
  end

  test "without a claim to clear it records the ACK and leaves the rooms alone", %{world: world, run: run} do
    {:ok, _} = World.settle_prelaunch(run)
    update!("worktree_claims", claim_key(world), owner_run_id: nil, owner_fence: nil)
    version = World.claim(world).lock_version
    rooms_before = state_version(world)
    Notify.subscribe(world.room_id)

    assert {:ok, %{lock_version: ^version}} = World.no_launch_stop(world, run)
    assert World.claim(world).lock_version == version
    assert state_version(world) == rooms_before
    refute_received %Broadcast{}

    absent = World.run!(world)
    {:ok, _} = World.settle_prelaunch(absent)
    Repo.delete_all("worktree_claims")
    assert {:ok, %{lock_version: 1}} = World.no_launch_stop(world, absent)
  end

  test "refusals change nothing", %{world: world, run: run} do
    reader = World.run!(world, access: :readonly)
    elsewhere = Fixtures.worktree(world.instance)

    stop = fn overrides ->
      cause =
        Map.merge(
          %{
            credential: world.instance.credential,
            worktree_id: world.worktree.id,
            run_id: run.run_id,
            claim_id: run.claim_id,
            local_worktree_id: world.worktree.local_id
          },
          overrides
        )

      Occupancy.release({:no_launch, cause})
    end

    assert stop.(%{}) == {:error, :unproven_stop}, "a live Run has not been shown never to launch"
    {:ok, _} = World.settle_prelaunch(run)
    claim = row!("worktree_claims", claim_key(world))

    for {overrides, reason} <- [
          {%{claim_id: Ecto.UUID.generate()}, :stop_proof_mismatch},
          {%{run_id: Ecto.UUID.generate()}, :stop_proof_mismatch},
          {%{local_worktree_id: elsewhere.local_id}, :stop_proof_mismatch},
          {%{worktree_id: elsewhere.id}, :host_instance_mismatch},
          {%{run_id: reader.run_id, claim_id: reader.claim_id}, :run_not_writer},
          {%{credential: world.session}, :unauthorized}
        ] do
      assert stop.(overrides) == {:error, reason}, inspect(overrides)
    end

    # The Task has since moved: the admitted worktree and host still bind the report.
    update!("tasks", [id: world.task_id], worktree_id: elsewhere.id)
    assert stop.(%{worktree_id: elsewhere.id}) == {:error, :stop_proof_mismatch}
    update!("tasks", [id: world.task_id], worktree_id: world.worktree.id, host_instance_id: Fixtures.enroll().id)
    assert stop.(%{}) == {:error, :host_instance_mismatch}
    update!("tasks", [id: world.task_id], host_instance_id: world.instance.id)

    for {state, reason} <- [
          {%{active_switch_id: Ecto.UUID.generate()}, :switch_in_progress},
          {%{owner_run_id: reader.run_id}, :worktree_claim_not_owned},
          {%{owner_fence: %{"claim_id" => Ecto.UUID.generate()}}, :stop_proof_mismatch}
        ] do
      update!("worktree_claims", claim_key(world), state)
      assert stop.(%{}) == {:error, reason}, inspect(state)
      update!("worktree_claims", claim_key(world), Map.drop(claim, [:instance_id, :worktree_id]))
    end

    assert row!("worktree_claims", claim_key(world)) == claim
    assert count("run_no_launch_stops") == 0

    {:ok, _} = World.release(world, run)
    assert stop.(%{}) == {:error, :unproven_stop}, "a WaitStopped Run did launch"
  end

  test "after expiry the exact admit replay names the Run without a token, then occupancy clears",
       %{world: world, run: first} do
    {:ok, _} = World.release(world, first)
    attrs = %{claim_id: Ecto.UUID.generate(), request_id: World.request!(world)}
    run = World.admit!(world, attrs)
    World.expire!(run)
    ended = row!("runs", id: run.run_id)
    lease = row!("leases", run_id: run.run_id)

    assert {:ok, replay} = World.admit(world, attrs)
    assert replay["run_id"] == run.run_id
    assert replay["claim_id"] == run.claim_id
    assert replay["run_token"] == ""
    assert row!("leases", run_id: run.run_id) == lease

    assert {:ok, _} = World.no_launch_stop(world, run)
    assert World.claim(world).owner_run_id == nil
    assert row!("runs", id: run.run_id) == ended
  end

  test "a NoLaunchStopped Run cannot seed an Agent Switch", %{world: world, run: run} do
    {:ok, _} = World.settle_prelaunch(run)
    {:ok, _} = World.no_launch_stop(world, run)

    assert Switches.initiate(world.task_id, world.session, %{
             to_agent_profile: "claude",
             from_run_id: run.run_id,
             expected_driver_revision: row!("tasks", id: world.task_id).driver_revision
           }) == {:error, :run_not_active}

    assert count("agent_switch_handoffs") == 0
  end
end
