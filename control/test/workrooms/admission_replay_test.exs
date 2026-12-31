defmodule SymmetryControl.Workrooms.AdmissionReplayTest do
  @moduledoc "Repeating an admission under the same claim_id: when it answers, and when a Run is never handed out again."
  use SymmetryControl.DataCase

  alias SymmetryControl.Accounts
  alias SymmetryControl.Workrooms.Admission

  setup do
    world = World.new()
    attrs = %{claim_id: Ecto.UUID.generate(), request_id: World.request!(world)}
    %{world: world, attrs: attrs, run: World.admit!(world, attrs)}
  end

  defp token_hash(run), do: row!("leases", run_id: run.run_id).lease_token_sha256

  test "an exact replay returns the same Run and seed under a fresh token", %{world: world, attrs: attrs, run: run} do
    claim = World.claim(world)

    assert {:ok, replay} = World.admit(world, attrs)

    same = ~w(run_id claim_id seed_sha256 canonical_seed_json seed_room_seq worktree_id lease_expires_at)
    assert Map.take(replay, same) == Map.take(run.receipt, same)
    assert replay["run_token"] != run.token
    assert {:ok, _} = Accounts.authenticate_run(run.run_id, replay["run_token"])
    assert {:error, _} = Accounts.authenticate_run(run.run_id, run.token)
    assert World.claim(world) == claim
    assert count("runs") == 1
  end

  test "a changed payload, instance or room is an idempotency conflict", %{world: world, attrs: attrs} do
    claim = World.claim(world)
    other = World.new(user: world.user, instance: world.instance, project_id: world.project_id)
    attrs = Map.put(attrs, :local_worktree_id, world.worktree.local_id)

    conflicts = [
      {world.room_id, world.instance, %{attrs | local_worktree_id: other.worktree.local_id}},
      {world.room_id, world.instance, %{attrs | request_id: Ecto.UUID.generate()}},
      {world.room_id, world.instance, Map.put(attrs, :target_agent_profile, "codex")},
      {world.room_id, Fixtures.enroll(world.user), attrs},
      {other.room_id, world.instance, attrs}
    ]

    for {room_id, instance, changed} <- conflicts do
      assert Admission.admit_next(room_id, instance.credential, changed) == {:error, :idempotency_conflict}
    end

    assert World.claim(world) == claim
  end

  test "a started Run is already active and an ended one is not handed out again",
       %{world: world, attrs: attrs, run: run} do
    World.start_turn!(world, run)
    assert World.admit(world, attrs) == {:error, :run_already_active}

    {:ok, _} = World.settle(run)
    assert World.admit(world, attrs) == {:error, :run_not_active}
    assert World.admit(world, request_id: run.request_id) == {:error, :no_runnable_request}

    {:ok, _} = World.release(world, run)
    assert World.run!(world).run_id != run.run_id
  end

  test "a claimed Run that stopped or lost its claim gets no new token", %{world: world, attrs: attrs, run: run} do
    claim_key = [instance_id: world.instance.id, worktree_id: world.worktree.id]
    claim = row!("worktree_claims", claim_key)
    hash = token_hash(run)

    for state <- [%{owner_run_id: nil, owner_fence: nil}, %{active_switch_id: Ecto.UUID.generate()}] do
      update!("worktree_claims", claim_key, state)
      assert World.admit(world, attrs) == {:error, :run_not_active}, inspect(state)
      update!("worktree_claims", claim_key, Map.drop(claim, [:instance_id, :worktree_id]))
    end

    {:ok, _} = World.release(world, run)
    # Even a claim that still names the Run does not revive a reported stop.
    update!("worktree_claims", claim_key, Map.drop(claim, [:instance_id, :worktree_id]))

    assert World.admit(world, attrs) == {:error, :run_not_active}
    assert token_hash(run) == hash
  end

  test "a NoLaunchStop fact on a claimed Run refuses the replay", %{world: world, attrs: attrs, run: run} do
    insert!("run_no_launch_stops", %{
      run_id: run.run_id,
      claim_id: run.claim_id,
      instance_id: world.instance.id,
      worktree_id: world.worktree.id,
      local_worktree_id: world.worktree.local_id,
      ack_lock_version: 1,
      recorded_at: DateTime.utc_now()
    })

    assert World.admit(world, attrs) == {:error, :run_not_active}
  end

  test "an expired lease the reaper has not ended is never re-admitted", %{world: world, attrs: attrs, run: run} do
    before = row!("runs", id: run.run_id)
    World.travel!(run, :expired)

    assert World.admit(world, attrs) == {:error, :lease_expired}
    assert World.admit(world, request_id: run.request_id) == {:error, :no_runnable_request}
    assert row!("runs", id: run.run_id).advisory_progress_seq == before.advisory_progress_seq
    assert count("runs") == 1
  end

  test "a reader on a bound Task replays although it never holds the claim", %{world: world} do
    attrs = %{claim_id: Ecto.UUID.generate(), request_id: World.request!(world, access: :readonly, agent: "claude")}
    reader = World.admit!(world, attrs)

    assert {:ok, %{"run_id" => run_id, "run_token" => "sym_run_" <> _}} = World.admit(world, attrs)
    assert run_id == reader.run_id
  end

  test "a Run bound to no worktree has no claim to lose", %{world: world} do
    unbound = World.new(user: world.user, instance: world.instance, project_id: world.project_id, bind: false)
    attrs = %{claim_id: Ecto.UUID.generate(), request_id: World.request!(unbound, access: :readonly)}
    run = World.admit!(unbound, attrs)

    assert {:ok, %{"run_id" => run_id}} = World.admit(unbound, attrs)
    assert run_id == run.run_id
  end
end
