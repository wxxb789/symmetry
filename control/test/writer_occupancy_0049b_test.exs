defmodule SymmetryControl.WriterOccupancy0049bTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.Occupancy0049bHelpers

  alias SymmetryControl.AuthFixtures
  alias SymmetryControl.CanonicalJson
  alias SymmetryControl.GraphFixtures
  alias SymmetryControl.Repo
  alias SymmetryControl.UUID
  alias SymmetryControl.Worktrees
  alias SymmetryControl.Worktrees.RunStops

  defp assert_error(response, status, error) do
    assert {response.status, json_body(response)["error"]} == {status, error}
  end

  defp admit_bound!(ctx, request_id, claim_id) do
    response =
      admit_as(ctx.alice_instance_token, ctx.room, %{
        "claim_id" => claim_id,
        "local_worktree_id" => ctx.local_worktree_id,
        "request_id" => request_id
      })

    assert response.status == 200, response.resp_body
    json_body(response)
  end

  defp proof(run_id, claim_id, mechanism \\ "linux_process_group") do
    %{
      "run_id" => run_id,
      "claim_id" => claim_id,
      "os_mechanism" => mechanism,
      "wait_stopped" => true
    }
  end

  defp release_body(local_id, stop_proof) do
    %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => local_id,
      "stop_proof" => stop_proof
    }
  end

  defp start_turn!(run, turn_id) do
    response =
      post_as(run["run_token"], "/api/v2/runs/#{run["run_id"]}/turns", %{
        "claim_id" => run["claim_id"],
        "turn_id" => turn_id,
        "seed_room_seq" => run["seed_room_seq"],
        "redaction_version" => run["redaction_version"]
      })

    assert response.status == 200, response.resp_body
    response
  end

  test "retires stand-alone acquisition and binds the writer claim inside HTTP Admit" do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    seq = wake!(ctx, room)
    request = request_at!(room, seq)
    claim_id = uuid7()
    local_id = ctx.local_worktree_id

    retired =
      build_conn()
      |> send_bearer(ctx.alice_instance_token)
      |> json_post("/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims", %{
        "run_id" => Ecto.UUID.generate(),
        "claim_id" => claim_id
      })

    assert retired.status == 404

    missing =
      admit_as(ctx.alice_instance_token, room, %{
        "request_id" => request.id,
        "local_worktree_id" => local_id
      })

    assert missing.status == 400
    assert json_body(missing)["error"] == "malformed_wire_json"
    assert request_at!(room, seq).state == "pending"

    assert Repo.aggregate(
             from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)),
             :count
           ) == 0

    assert claim_count(ctx.alice_instance_id, ctx.worktree_id) == 0

    receipt = admit_bound!(Map.put(ctx, :room, room), request.id, claim_id)

    assert receipt["claim_id"] == claim_id
    assert receipt["worktree_id"] == ctx.worktree_id
    assert receipt["local_worktree_id"] == local_id
    assert receipt["task_id"] == task
    assert receipt["run_id"] == run_row(receipt["run_id"]).id
    assert is_binary(receipt["run_token"]) and receipt["run_token"] != ""
    assert is_binary(receipt["lease_expires_at"])

    for retired_key <- ~w(generation runtime_epoch launch_id receipt_id owner_session_id) do
      refute Map.has_key?(receipt, retired_key)
    end

    run = run_row(receipt["run_id"])
    assert run.claim_id == claim_id
    assert run.harness_session_id == nil
    assert run.admission_worktree_id == ctx.worktree_id
    assert run.admission_local_worktree_id == local_id
    assert request_at!(room, seq).state == "running"

    lease = lease_row(receipt["run_id"])
    assert lease.claim_id == claim_id

    claim = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert claim.owner_run_id == receipt["run_id"]
    assert claim.owner_fence == %{"claim_id" => claim_id}
    assert claim.active_switch_id == nil
    assert claim.fenced_until_stop_of_run_id == nil
    assert is_nil(claim.active_switch_id)

    runs = Repo.aggregate(from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)), :count)
    assert runs == 1

    leases = Repo.aggregate(from(l in "leases", where: l.run_id == type(^receipt["run_id"], :binary_id)), :count)
    assert leases == 1

    {:ok, %{rows: [[indexdef]]}} =
      Repo.query("SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'runs_claim_id_index'")

    assert indexdef =~ "CREATE UNIQUE INDEX"
  end

  test "Admit replay rotates the run token, conflicts on changed payload or foreign instance, and refuses after Start" do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    seq = wake!(ctx, room)
    request = request_at!(room, seq)
    claim_id = uuid7()

    body = %{
      "claim_id" => claim_id,
      "local_worktree_id" => ctx.local_worktree_id,
      "request_id" => request.id
    }

    first = admit_as(ctx.alice_instance_token, room, body)
    assert first.status == 200, first.resp_body
    run = json_body(first)
    old_token = run["run_token"]
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    lease_before = lease_row(run["run_id"])
    request_before = request_at!(room, seq)

    counts_before = {
      Repo.aggregate(from(r in "runs"), :count),
      Repo.aggregate(from(l in "leases"), :count)
    }

    replay = admit_as(ctx.alice_instance_token, room, body)
    assert replay.status == 200, replay.resp_body
    replayed = json_body(replay)

    assert replayed["run_id"] == run["run_id"]
    assert replayed["claim_id"] == claim_id
    assert replayed["execution_request_id"] == run["execution_request_id"]
    assert replayed["run_token"] != old_token
    assert replayed["seed_payload"] == run["seed_payload"]
    assert replayed["canonical_seed_json"] == run["canonical_seed_json"]
    assert lease_row(run["run_id"]).lease_token_sha256 != lease_before.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).lock_version == claim_before.lock_version
    assert request_at!(room, seq) == request_before

    assert {
             Repo.aggregate(from(r in "runs"), :count),
             Repo.aggregate(from(l in "leases"), :count)
           } == counts_before

    old_progress =
      post_as(old_token, "/api/v2/runs/#{run["run_id"]}/progress", %{"claim_id" => claim_id, "observed_room_seq" => 0})

    assert old_progress.status == 401

    new_progress =
      post_as(replayed["run_token"], "/api/v2/runs/#{run["run_id"]}/progress", %{
        "claim_id" => claim_id,
        "observed_room_seq" => 0
      })

    assert new_progress.status == 200, new_progress.resp_body
    lease_after_replay = lease_row(run["run_id"])
    claim_after_replay = claim_row(ctx.alice_instance_id, ctx.worktree_id)

    changed =
      admit_as(ctx.alice_instance_token, room, Map.put(body, "target_agent_profile", "different-profile"))

    assert_error(changed, 409, "idempotency_conflict")
    assert lease_row(run["run_id"]).lease_token_sha256 == lease_after_replay.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).lock_version == claim_after_replay.lock_version

    assert {
             Repo.aggregate(from(r in "runs"), :count),
             Repo.aggregate(from(l in "leases"), :count)
           } == counts_before

    {foreign_instance, foreign_token} = AuthFixtures.instance(ctx.alice, %{hostname: "occupancy-foreign"})

    foreign = admit_as(foreign_token, room, body)
    assert_error(foreign, 409, "idempotency_conflict")
    assert foreign_instance.id != ctx.alice_instance_id

    %{room: other_room} =
      ctx |> create_task!(%{title: "Different room", driver_user_id: ctx.alice.id}) |> Map.put(:task, nil)

    other_room_path = admit_as(ctx.alice_instance_token, other_room, body)
    assert_error(other_room_path, 409, "idempotency_conflict")
    assert lease_row(run["run_id"]).lease_token_sha256 == lease_after_replay.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).lock_version == claim_after_replay.lock_version

    started = start_turn!(replayed, "turn-replay-1")
    assert started.status == 200
    lease_after_start = lease_row(run["run_id"])

    after_start = admit_as(ctx.alice_instance_token, room, body)
    assert_error(after_start, 409, "run_already_active")
    assert lease_row(run["run_id"]).lease_token_sha256 == lease_after_start.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).lock_version == claim_after_replay.lock_version
    assert request_at!(room, seq).state == "running"
  end

  test "bound writer Admit refuses missing/mismatched local binding and unbound writers" do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    seq = wake!(ctx, room)
    request = request_at!(room, seq)

    mismatch =
      admit_as(ctx.alice_instance_token, room, %{
        "claim_id" => uuid7(),
        "local_worktree_id" => String.duplicate("c", 64),
        "request_id" => request.id
      })

    assert_error(mismatch, 409, "binding_mismatch")
    assert request_at!(room, seq).state == "pending"
    assert claim_count(ctx.alice_instance_id, ctx.worktree_id) == 0
    assert Repo.aggregate(from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)), :count) == 0

    unbound_ctx = world()
    %{task: unbound_task, room: unbound_room} = create_task!(unbound_ctx)
    unbound_seq = wake!(unbound_ctx, unbound_room)
    unbound_request = request_at!(unbound_room, unbound_seq)

    unbound =
      admit_as(unbound_ctx.alice_instance_token, unbound_room, %{
        "claim_id" => uuid7(),
        "local_worktree_id" => unbound_ctx.local_worktree_id,
        "request_id" => unbound_request.id
      })

    assert_error(unbound, 422, "binding_required")
    assert request_at!(unbound_room, unbound_seq).state == "pending"
    assert claim_count(unbound_ctx.alice_instance_id, unbound_ctx.worktree_id) == 0

    assert Repo.aggregate(
             from(r in "runs", where: r.execution_request_id == type(^unbound_request.id, :binary_id)),
             :count
           ) == 0

    assert unbound_task != task
  end

  test "direct release accepts one StopProof, exposes explicit errors, and never clears a successor" do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    seq = wake!(ctx, room)
    request = request_at!(room, seq)
    claim_id = uuid7()
    run = admit_bound!(Map.put(ctx, :room, room), request.id, claim_id)
    run_id = run["run_id"]
    local_id = ctx.local_worktree_id
    credential = GraphFixtures.instance_credential(ctx.alice_instance)

    invalid_direct =
      Worktrees.release(
        %{
          "local_worktree_id" => local_id,
          "stop_proof" => %{"run_id" => run_id, "claim_id" => claim_id, "os_mechanism" => "linux_process_group"}
        },
        credential
      )

    assert invalid_direct == {:error, :unproven_stop}

    missing_field =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, %{"run_id" => run_id, "claim_id" => claim_id, "os_mechanism" => "linux_process_group"})
      )

    assert missing_field.status == 400
    assert json_body(missing_field)["error"] == "malformed_wire_json"
    assert stop_rows(run_id) == []
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id).owner_run_id == run_id

    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    run_before = run_row(run_id)

    wrong_claim = uuid7()

    wrong =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(run_id, wrong_claim))
      )

    assert_error(wrong, 409, "stop_proof_mismatch")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert stop_rows(run_id) == []
    assert run_row(run_id) == run_before

    unknown_run =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(Ecto.UUID.generate(), wrong_claim))
      )

    assert_error(unknown_run, 409, "stop_proof_mismatch")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert stop_rows(run_id) == []

    released =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(run_id, claim_id))
      )

    assert released.status == 200, released.resp_body
    ack = json_body(released)
    assert ack["schema_version"] == "symmetry.v2.worktree_ack"
    assert ack["state"] == "unclaimed"
    assert ack["outcome"] == "released"
    assert ack["lock_version"] == claim_before.lock_version + 1
    assert ack["owner_run_id"] == nil

    [stop] = stop_rows(run_id)
    assert UUID.string(stop.run_id) == run_id
    assert stop.launch_id == claim_id
    assert UUID.string(stop.worktree_id) == ctx.worktree_id
    assert stop.stop_proof == proof(run_id, claim_id)
    assert stop.fence == %{"claim_id" => claim_id, "release_lock_version" => ack["lock_version"]}
    assert is_binary(stop.proof_sha256) and byte_size(stop.proof_sha256) == 32
    assert byte_size(CanonicalJson.sha256(RunStops.evidence(run_id, claim_id, ctx.worktree_id, stop.stop_proof))) == 32

    cleared = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert cleared.owner_run_id == nil
    assert cleared.owner_fence == nil
    assert cleared.active_switch_id == nil
    assert cleared.fenced_until_stop_of_run_id == nil
    assert cleared.lock_version == ack["lock_version"]
    assert run_row(run_id) == run_before

    replay =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(run_id, claim_id))
      )

    assert replay.status == 200
    assert json_body(replay) == ack
    assert length(stop_rows(run_id)) == 1

    lease_after_release = lease_row(run_id)

    stopped_reacquire =
      admit_as(ctx.alice_instance_token, room, %{
        "claim_id" => claim_id,
        "local_worktree_id" => local_id,
        "request_id" => request.id
      })

    assert_error(stopped_reacquire, 409, "run_not_active")
    assert lease_row(run_id).lease_token_sha256 == lease_after_release.lease_token_sha256
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == cleared
    assert length(stop_rows(run_id)) == 1

    conflicting =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(run_id, claim_id, "windows_job_object"))
      )

    assert_error(conflicting, 409, "idempotency_conflict")
    assert length(stop_rows(run_id)) == 1
    assert hd(stop_rows(run_id)).stop_proof == proof(run_id, claim_id)
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == cleared

    no_occupancy_run = GraphFixtures.run(ctx.alice_instance, ctx.alice, room, %{task_id: task})

    no_occupancy =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(no_occupancy_run.run_id, no_occupancy_run.claim_id))
      )

    assert_error(no_occupancy, 404, "worktree_claim_not_found")

    successor_seq = wake!(ctx, room, "occ-wake-successor")
    successor_request = request_at!(room, successor_seq)
    successor_claim_id = uuid7()

    successor =
      admit_as(ctx.alice_instance_token, room, %{
        "claim_id" => successor_claim_id,
        "local_worktree_id" => local_id,
        "request_id" => successor_request.id
      })

    assert successor.status == 200, successor.resp_body
    successor_run = json_body(successor)
    successor_claim = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert successor_claim.owner_run_id == successor_run["run_id"]
    assert successor_claim.owner_fence == %{"claim_id" => successor_claim_id}

    old_ack_replay =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(run_id, claim_id))
      )

    assert old_ack_replay.status == 200
    assert json_body(old_ack_replay) == ack
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == successor_claim
    assert length(stop_rows(run_id)) == 1
    assert stop_rows(successor_run["run_id"]) == []

    assert Repo.aggregate(from(s in "run_stops", where: s.run_id == type(^successor_run["run_id"], :binary_id)), :count) ==
             0

    other_owner_run = GraphFixtures.run(ctx.alice_instance, ctx.alice, room, %{task_id: task})

    not_owned =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(local_id, proof(other_owner_run.run_id, other_owner_run.claim_id))
      )

    assert_error(not_owned, 403, "worktree_claim_not_owned")
    assert length(stop_rows(run_id)) == 1
    assert stop_rows(other_owner_run.run_id) == []
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == successor_claim
  end

  test "release reports switch_in_progress for an active switch fence without mutating occupancy" do
    ctx = world()
    %{task: task, room: room} = create_task!(ctx)
    bind_task!(ctx, task)
    seq = wake!(ctx, room)
    request = request_at!(room, seq)
    claim_id = uuid7()
    run = admit_bound!(Map.put(ctx, :room, room), request.id, claim_id)
    run_id = run["run_id"]

    switch =
      post_session_as(ctx.alice_token, "/api/v2/tasks/#{task}/switch", %{
        "to_agent_profile" => "claude",
        "from_run_id" => run_id,
        "expected_driver_revision" => 1,
        "client_command_id" => "switch-occupancy-1"
      })

    assert switch.status == 202, switch.resp_body
    switch_id = json_body(switch)["switch_id"]
    claim_before = claim_row(ctx.alice_instance_id, ctx.worktree_id)
    assert claim_before.active_switch_id == switch_id
    assert claim_before.owner_run_id == run_id
    assert claim_before.fenced_until_stop_of_run_id == run_id

    response =
      post_as(
        ctx.alice_instance_token,
        "/api/v2/instances/#{ctx.alice_instance_id}/worktree-claims/release",
        release_body(ctx.local_worktree_id, proof(run_id, claim_id))
      )

    assert_error(response, 409, "switch_in_progress")
    assert claim_row(ctx.alice_instance_id, ctx.worktree_id) == claim_before
    assert stop_rows(run_id) == []
    assert run_row(run_id).terminal_transition_id == nil
  end
end
