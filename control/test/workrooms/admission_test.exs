defmodule SymmetryControl.Workrooms.AdmissionTest do
  @moduledoc "First admission of a queued request: what it mints, pins and refuses."
  use SymmetryControl.DataCase

  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Worktrees.Occupancy

  setup do
    %{world: World.new()}
  end

  test "a writer admission mints one Run and lease, claims the worktree and seeds the context", %{world: world} do
    request = World.request!(world)
    claim_id = Ecto.UUID.generate()

    assert {:ok, receipt} = World.admit(world, claim_id: claim_id, request_id: request)

    assert receipt["claim_id"] == claim_id
    assert receipt["execution_request_id"] == request
    assert receipt["worktree_id"] == world.worktree.id
    assert receipt["local_worktree_id"] == world.worktree.local_id
    assert "sym_run_" <> _ = receipt["run_token"]
    assert {:ok, _, _} = DateTime.from_iso8601(receipt["lease_expires_at"])

    assert [run] = rows("runs", execution_request_id: request)
    assert run.id == receipt["run_id"]
    assert run.admission_worktree_id == world.worktree.id
    assert run.admission_local_worktree_id == world.worktree.local_id
    assert [_lease] = rows("leases", run_id: run.id)
    assert row!("execution_requests", id: request).state == "running"

    claim = World.claim(world)
    assert Occupancy.holds?(claim, run.id, claim_id)

    assert receipt["observed_room_seq"] == 0
    assert receipt["seed_room_seq"] == row!("workrooms", id: world.room_id).room_seq
    assert receipt["seed_sha256"] == Fixtures.sha256(receipt["canonical_seed_json"])
    assert Jason.decode!(receipt["canonical_seed_json"]) == receipt["seed_payload"]
    assert [_ | _] = receipt["seed_payload"]["seed_events"]
  end

  test "a read-only admission claims nothing", %{world: world} do
    World.run!(world, access: :readonly)

    assert World.claim(world) == nil
  end

  test "a request admits two generations and then is exhausted", %{world: world} do
    request = World.request!(world, access: :readonly)
    # No production path requeues a request (ADR 0005 D3); the fixture does it directly.
    requeue = fn run ->
      {:ok, _} = World.settle(run)
      update!("execution_requests", [id: request], state: "pending")
    end

    for generation <- 1..2 do
      run = World.admit!(world, request_id: request)
      assert row!("runs", id: run.run_id).generation == generation
      requeue.(run)
    end

    assert World.admit(world, request_id: request) == {:error, :physical_attempts_exhausted}

    update!("execution_requests", [id: request], state: "done")
    assert World.admit(world) == {:error, :no_runnable_request}
  end

  test "writer admission refusals leave the request pending and mint nothing", %{world: world} do
    request = World.request!(world)
    claim_id = Ecto.UUID.generate()
    stranger = Fixtures.enroll(world.user)
    other_worktree = Fixtures.worktree(world.instance)

    admit = fn credential, attrs -> Admission.admit_next(world.room_id, credential, attrs) end
    attrs = %{claim_id: claim_id, request_id: request, local_worktree_id: world.worktree.local_id}
    credential = world.instance.credential

    assert admit.(credential, Map.delete(attrs, :claim_id)) == {:error, :invalid_request}
    assert admit.(credential, %{attrs | local_worktree_id: other_worktree.local_id}) == {:error, :binding_mismatch}
    assert admit.(credential, Map.delete(attrs, :local_worktree_id)) == {:error, :binding_mismatch}
    assert admit.(world.session, attrs) == {:error, :unauthorized_credential_class}
    assert {:error, reason} = admit.(stranger.credential, attrs)
    assert reason in [:unauthorized, :host_instance_mismatch]

    assert row!("execution_requests", id: request).state == "pending"
    assert count("runs") == 0
    assert count("leases") == 0
    assert World.claim(world) == nil
  end

  test "a revoked instance is refused as credential_revoked", %{world: world} do
    :ok = World.revoke(world)
    request = World.request!(world)

    assert World.admit(world, request_id: request) == {:error, :credential_revoked}
    assert count("runs") == 0
  end
end
