defmodule SymmetryControl.Workrooms.SnapshotRelayTest do
  @moduledoc """
  Snapshot Relay: stage, driver consent, destination reservation, exact read-back and
  rollback, and what the former host loses once the Task is rebound.
  """
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.SnapshotRelay

  setup do
    world = World.new()
    target = Fixtures.enroll(world.user)

    %{
      world: world,
      target: target,
      destination: Fixtures.worktree(target),
      candidate: %{
        candidate_oid: Fixtures.oid(),
        file_manifest_sha256: Fixtures.sha256("manifest"),
        target_instance_id: target.id,
        manifest: %{
          "entries" => [%{"path" => "lib/a.ex", "mode" => "100644", "blob_oid" => Fixtures.oid(), "size" => 1}],
          "total_bytes" => 1
        }
      }
    }
  end

  defp stage(ctx, attrs \\ %{}),
    do: SnapshotRelay.stage_candidate(ctx.world.task_id, ctx.world.instance.credential, Map.merge(ctx.candidate, attrs))

  defp staged!(ctx) do
    {:ok, receipt} = stage(ctx)
    receipt["transfer_id"]
  end

  defp consent(ctx, transfer, attrs \\ %{}),
    do: SnapshotRelay.consent(transfer, ctx.world.session, Map.merge(ctx.candidate, attrs))

  defp consented!(ctx) do
    transfer = staged!(ctx)
    {:ok, _} = consent(ctx, transfer)
    transfer
  end

  defp reserve(ctx, transfer, worktree_id \\ nil),
    do:
      SnapshotRelay.reserve_transfer(transfer, ctx.target.credential, %{
        target_worktree_id: worktree_id || ctx.destination.id
      })

  defp reserved!(ctx) do
    transfer = consented!(ctx)
    {:ok, _} = reserve(ctx, transfer)
    transfer
  end

  defp readback(ctx, overrides \\ %{}) do
    Map.merge(
      %{
        verified_candidate_oid: ctx.candidate.candidate_oid,
        verified_manifest_sha256: ctx.candidate.file_manifest_sha256,
        target_worktree_id: ctx.destination.id
      },
      overrides
    )
  end

  defp complete(ctx, transfer, overrides \\ %{}),
    do: SnapshotRelay.complete_transfer(transfer, ctx.target.credential, readback(ctx, overrides))

  defp reconcile(ctx, transfer, attrs \\ %{}),
    do: SnapshotRelay.reconcile_transfer(transfer, ctx.target.credential, attrs)

  defp task_binding(world) do
    task = row!("tasks", id: world.task_id)
    {task.host_instance_id, task.worktree_id}
  end

  defp source_of(world), do: {world.instance.id, world.worktree.id}
  defp state(transfer), do: row!("worktree_relay_transfers", id: transfer).state

  test "staging binds the candidate, manifest, destination and a five minute expiry", ctx do
    now = World.freeze!()

    assert {:ok, %{"state" => "staged"} = receipt} = stage(ctx)
    row = row!("worktree_relay_transfers", id: receipt["transfer_id"])

    assert {row.candidate_oid, row.file_manifest_sha256, row.target_instance_id, row.source_worktree_id} ==
             {ctx.candidate.candidate_oid, ctx.candidate.file_manifest_sha256, ctx.target.id, ctx.world.worktree.id}

    assert DateTime.diff(row.expires_at, now) == 300
  end

  test "staging refuses malformed input, a foreign host and a claimed worktree", ctx do
    for {attrs, expected} <- [
          {%{candidate_oid: "abc"}, :invalid_candidate_oid},
          {%{file_manifest_sha256: "abc"}, :invalid_manifest_digest},
          {%{target_instance_id: "nope"}, :invalid_target_instance},
          {%{manifest: nil}, :invalid_request}
        ] do
      assert stage(ctx, attrs) == {:error, expected}
    end

    assert SnapshotRelay.stage_candidate(ctx.world.task_id, ctx.target.credential, ctx.candidate) ==
             {:error, :host_instance_mismatch}

    World.run!(ctx.world)
    assert stage(ctx) == {:error, :worktree_claimed}
    assert count("worktree_relay_transfers") == 0
  end

  test "only the driver consents, to exactly the staged tuple, and the grant is readable", ctx do
    transfer = staged!(ctx)
    teammate = Fixtures.sign_in()

    assert SnapshotRelay.consent(transfer, teammate, ctx.candidate) == {:error, :driver_required}

    for attrs <- [
          %{candidate_oid: Fixtures.oid()},
          %{file_manifest_sha256: Fixtures.sha256("other")},
          %{target_instance_id: ctx.world.instance.id}
        ] do
      assert consent(ctx, transfer, attrs) == {:error, :relay_candidate_mismatch}
    end

    assert state(transfer) == "staged"
    assert {:ok, %{replayed: false, state: "consented"}} = consent(ctx, transfer)
    assert {:ok, %{replayed: true, event: nil}} = consent(ctx, transfer)

    assert {:ok, grant} = SnapshotRelay.get_transfer(transfer, ctx.target.credential)
    assert %{"state" => "consented", "consented" => true} = grant
    assert grant["consented_by_user_id"] == ctx.world.user.id
    assert grant["source_local_worktree_id"] == ctx.world.worktree.local_id

    assert SnapshotRelay.get_transfer(transfer, Fixtures.enroll().credential) == {:error, :unauthorized}
  end

  test "an expired candidate cannot be consented", ctx do
    World.freeze!()
    transfer = staged!(ctx)
    World.advance!(301)

    assert consent(ctx, transfer) == {:error, :relay_consent_expired}
    assert {:ok, %{"state" => "expired", "consented" => false}} = SnapshotRelay.get_transfer(transfer, ctx.world.session)
  end

  test "reservation follows consent, is target-only and fences both worktrees against writers", ctx do
    transfer = staged!(ctx)
    assert reserve(ctx, transfer) == {:error, :relay_consent_required}
    {:ok, _} = consent(ctx, transfer)
    assert complete(ctx, transfer) == {:error, :relay_consent_required}

    assert SnapshotRelay.reserve_transfer(transfer, ctx.world.instance.credential, %{
             target_worktree_id: ctx.destination.id
           }) == {:error, :unauthorized}

    assert reserve(ctx, transfer, ctx.world.worktree.id) == {:error, :worktree_not_found}
    assert {:ok, %{"replayed" => false, "state" => "reserved"}} = reserve(ctx, transfer)
    assert {:ok, %{"replayed" => true}} = reserve(ctx, transfer)

    request_id = World.request!(ctx.world)
    assert World.admit(ctx.world, request_id: request_id) == {:error, :worktree_claimed}

    destination_world = World.new(user: ctx.world.user, instance: ctx.target, bind: false)
    destination_world = World.bind!(%{destination_world | worktree: ctx.destination})
    request_id = World.request!(destination_world)
    assert World.admit(destination_world, request_id: request_id) == {:error, :worktree_claimed}
  end

  test "reservation refuses a destination that a writer already holds", ctx do
    transfer = consented!(ctx)
    occupant = World.new(user: ctx.world.user, instance: ctx.target, bind: false)
    occupant = World.bind!(%{occupant | worktree: ctx.destination})
    World.run!(occupant)

    assert reserve(ctx, transfer) == {:error, :worktree_claimed}
    assert state(transfer) == "consented"
  end

  test "only the exact read-back from the target rebinds the task", ctx do
    transfer = reserved!(ctx)

    for {overrides, expected} <- [
          {%{verified_candidate_oid: Fixtures.oid()}, :relay_candidate_mismatch},
          {%{verified_manifest_sha256: Fixtures.sha256("other")}, :relay_candidate_mismatch},
          {%{verified_manifest_sha256: nil}, :invalid_manifest_digest},
          {%{target_worktree_id: ctx.world.worktree.id}, :worktree_not_found}
        ] do
      assert complete(ctx, transfer, overrides) == {:error, expected}
    end

    assert SnapshotRelay.complete_transfer(transfer, ctx.world.instance.credential, readback(ctx)) ==
             {:error, :unauthorized}

    assert {state(transfer), task_binding(ctx.world)} == {"reserved", source_of(ctx.world)}

    assert {:ok, %{replayed: false, state: "transferred"}} = complete(ctx, transfer)
    assert task_binding(ctx.world) == {ctx.target.id, ctx.destination.id}
    assert {:ok, %{replayed: true, event: nil}} = complete(ctx, transfer)
    assert complete(ctx, transfer, %{verified_candidate_oid: Fixtures.oid()}) == {:error, :idempotency_conflict}
    assert {:ok, %{"state" => "transferred"}} = reconcile(ctx, transfer, %{rollback_completed: true})
    assert state(transfer) == "transferred"
  end

  test "an expired reservation stays fenced until it rolls back, then aborts", ctx do
    World.freeze!()
    transfer = reserved!(ctx)
    World.advance!(301)

    assert complete(ctx, transfer) == {:error, :relay_consent_expired}
    assert {:ok, %{"state" => "reserved"}} = SnapshotRelay.get_transfer(transfer, ctx.target.credential)
    assert reconcile(ctx, transfer, %{rollback_completed: true}) == {:error, :relay_invalid_state}

    assert {:ok, %{"state" => "rolling_back"}} = reconcile(ctx, transfer)
    request_id = World.request!(ctx.world)
    assert World.admit(ctx.world, request_id: request_id) == {:error, :worktree_claimed}

    assert {:ok, %{"state" => "aborted"}} = reconcile(ctx, transfer, %{rollback_completed: true})
    assert task_binding(ctx.world) == source_of(ctx.world)
    assert {:ok, _} = World.admit(ctx.world, request_id: request_id)
  end

  test "after the rebind the former host is denied and the new host admits the writer", ctx do
    run = World.run!(ctx.world)
    {:ok, _} = World.release(ctx.world, run)
    transfer = reserved!(ctx)
    {:ok, _} = complete(ctx, transfer)
    request_id = World.request!(ctx.world)
    before = {task_binding(ctx.world), count("worktree_claims"), row!("worktrees", id: ctx.world.worktree.id)}

    assert SnapshotRelay.report_diff_projection(ctx.world.task_id, ctx.world.instance.credential, %{
             run_id: run.run_id,
             claim_id: run.claim_id,
             local_worktree_id: ctx.world.worktree.local_id,
             head: Fixtures.oid()
           }) == {:error, :host_instance_mismatch}

    assert World.admit(ctx.world, request_id: request_id) == {:error, :host_instance_mismatch}

    assert {task_binding(ctx.world), count("worktree_claims"), row!("worktrees", id: ctx.world.worktree.id)} == before

    moved = %{ctx.world | instance: ctx.target, worktree: ctx.destination}
    assert {:ok, %{"worktree_id" => worktree_id}} = World.admit(moved, request_id: request_id)
    assert worktree_id == ctx.destination.id
  end
end
