defmodule SymmetryControl.WorktreeBindingTest do
  @moduledoc """
  Goal 0047b: explicit driver-consented initial Bind, product-bound writer admission,
  Relay rebind with former-host fencing, and admitted-writer collaboration invariants
  (0034a freshness/steer, 0034b I2, 0034c room sync/redaction).

  Every Task binding enters through the public portal Bind route; no test writes
  `tasks.host_instance_id` or `tasks.worktree_id` with SQL. Positive writer cases admit
  through the real `/api/v2/workrooms/{id}/admit` route.
  """

  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.UUID
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Command
  alias SymmetryControl.Workrooms.Driver
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Worktrees.WriterLock

  @alice_local String.duplicate("a", 64)
  @alice_alt_local String.duplicate("c", 64)
  @bob_local String.duplicate("b", 64)
  @unknown_local String.duplicate("e", 64)
  @candidate String.duplicate("d", 40)
  @manifest String.duplicate("f", 64)
  @secret "SECRET-0047b-writer-payload"
  @policy :binary.copy(<<9>>, 32)

  setup do
    alice = user(%{"email" => "bind-alice@example.com", "name" => "Alice"})
    bob = user(%{"email" => "bind-bob@example.com", "name" => "Bob"})
    project_id = project()
    {alice_inst, alice_inst_token} = instance(alice, %{hostname: "alice-bind-host"})
    {bob_inst, bob_inst_token} = instance(bob, %{hostname: "bob-bind-host"})
    {_s, alice_token} = session_token(alice)
    {_s2, bob_token} = session_token(bob)

    alice_wt = register_worktree!(alice_inst, alice_inst_token, @alice_local, "/srv/alice/main")
    alice_alt_wt = register_worktree!(alice_inst, alice_inst_token, @alice_alt_local, "/srv/alice/spare")
    bob_wt = register_worktree!(bob_inst, bob_inst_token, @bob_local, "/srv/bob/main")

    %{
      alice: alice,
      bob: bob,
      project_id: project_id,
      alice_inst: alice_inst,
      alice_inst_token: alice_inst_token,
      bob_inst: bob_inst,
      bob_inst_token: bob_inst_token,
      alice_token: alice_token,
      bob_token: bob_token,
      alice_wt: alice_wt,
      alice_alt_wt: alice_alt_wt,
      bob_wt: bob_wt
    }
  end

  test "Bind journey: current driver binds an owned registered worktree and real Admit admits a writer there",
       ctx do
    %{task: task, room: room} = create_task!(ctx)
    seq = wake!(ctx, room, "@codex implement the binding", "bind-wake-1")
    request = request_at!(room, seq)
    assert request.state == "pending" and request.access_mode == "writer"

    refused = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{"request_id" => request.id})
    assert_error(refused, 422, "binding_required")
    assert request_at!(room, seq).state == "pending"
    assert_unbound!(task)
    assert no_writer_state_for_task!(task)

    bind =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_local,
        "expected_driver_revision" => 1,
        "client_command_id" => "bind-cmd-1"
      })

    assert bind.status == 200, bind.resp_body
    receipt = json_body(bind)

    assert %{
             "task_id" => ^task,
             "host_instance_id" => alice_inst_id,
             "worktree_id" => alice_wt,
             "local_worktree_id" => @alice_local,
             "driver_revision" => 1,
             "replayed" => false
           } = receipt

    assert alice_inst_id == ctx.alice_inst.id
    assert alice_wt == ctx.alice_wt
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    # A second Bind with the same tuple replays without altering state; the same
    # natural-key request also replays when no command ID is supplied.
    assert bind_as(ctx.alice, ctx.alice_token, task, %{
             "instance_id" => ctx.alice_inst.id,
             "local_worktree_id" => @alice_local,
             "expected_driver_revision" => 1,
             "client_command_id" => "bind-cmd-1"
           }).status == 200

    natural =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_local,
        "expected_driver_revision" => 1
      })

    assert natural.status == 200
    assert json_body(natural)["replayed"] == true
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    overview = build_conn() |> send_bearer(ctx.alice_token) |> get("/portal/api/workrooms/#{room}/overview")
    assert overview.status == 200
    view = json_body(overview)

    assert {view["host_instance_id"], view["worktree_id"], view["worktree_path"]} ==
             {ctx.alice_inst.id, ctx.alice_wt, "/srv/alice/main"}

    assert [%{"instance_id" => alice_id, "worktrees" => worktrees}] = view["owned_instances"]
    assert alice_id == ctx.alice_inst.id
    assert Enum.any?(worktrees, &(&1["worktree_id"] == ctx.alice_wt and &1["local_worktree_id"] == @alice_local))
    assert no_writer_state_for_task!(task)

    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{})
    assert admitted.status == 200, admitted.resp_body
    run = json_body(admitted)
    assert run["execution_request_id"] == request.id
    assert run["access_mode"] == "writer"
    assert {run["worktree_id"], run["local_worktree_id"]} == {ctx.alice_wt, @alice_local}
    assert request_at!(room, seq).state == "running"
    assert lease_exists?(run["run_id"])
    assert WriterLock.fetch(ctx.alice_inst.id, ctx.alice_wt).owner_run_id == run["run_id"]
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    start_turn!(run, "turn-bind-1", "native_mid_turn")
    assert run_row(run["run_id"]).state == "running"
    assert run_row(run["run_id"]).active_turn == "turn-bind-1"

    diff =
      put_as(ctx.alice_inst_token, "/api/v2/tasks/#{task}/diff", %{
        "claim_id" => run["claim_id"],
        "generation" => run["generation"],
        "runtime_epoch" => run["runtime_epoch"],
        "run_id" => run["run_id"],
        "worktree_id" => ctx.alice_wt,
        "local_worktree_id" => @alice_local,
        "launch_id" => run["launch_id"],
        "receipt_id" => run["receipt_id"],
        "head" => String.duplicate("1", 40),
        "branch" => "main",
        "dirty" => false,
        "changed_paths" => 1,
        "diff_stat" => "1 file changed"
      })

    assert diff.status == 200, diff.resp_body
    assert worktree_diff_run_id(ctx.alice_wt) == run["run_id"]

    assert {:ok, run_credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])

    reply_body =
      Map.merge(fence(run), %{"turn_id" => "turn-bind-1", "body" => "Bound writer finished"})

    assert {:ok, reply} = Messages.publish_reply(room, run["run_id"], run_credential, reply_body)
    assert reply.event["seq"] == seq + 1
    assert run_row(run["run_id"]).active_turn == nil

    release = release_as(ctx.alice_inst_token, ctx.alice_inst, run, @alice_local)
    assert release.status == 200, release.resp_body
    assert json_body(release)["outcome"] == "released"
    assert WriterLock.fetch(ctx.alice_inst.id, ctx.alice_wt).owner_run_id == nil
    assert Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run["run_id"], :binary_id)))
  end

  test "stale revision, non-driver, foreign instance, unregistered checkout, and second Bind never alter the binding",
       ctx do
    %{task: task, room: _room} = create_task!(ctx)

    stale =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_local,
        "expected_driver_revision" => 2
      })

    assert_error(stale, 409, "driver_revision_mismatch")
    assert_unbound!(task)

    non_driver =
      bind_as(ctx.bob, ctx.bob_token, task, %{
        "instance_id" => ctx.bob_inst.id,
        "local_worktree_id" => @bob_local,
        "expected_driver_revision" => 1
      })

    assert_error(non_driver, 403, "driver_required")
    assert_unbound!(task)

    foreign =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.bob_inst.id,
        "local_worktree_id" => @bob_local,
        "expected_driver_revision" => 1
      })

    assert_error(foreign, 404, "instance_not_found")
    assert_unbound!(task)

    mismatched =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @bob_local,
        "expected_driver_revision" => 1
      })

    assert_error(mismatched, 404, "worktree_not_found")
    assert_unbound!(task)

    unregistered =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @unknown_local,
        "expected_driver_revision" => 1
      })

    assert_error(unregistered, 404, "worktree_not_found")
    assert_unbound!(task)

    assert bind_as(ctx.alice, ctx.alice_token, task, %{
             "instance_id" => ctx.alice_inst.id,
             "local_worktree_id" => @alice_local,
             "expected_driver_revision" => 1
           }).status == 200

    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    second =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_alt_local,
        "expected_driver_revision" => 1
      })

    assert_error(second, 409, "binding_exists")
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    {alice_inst_2, alice_inst_2_token} = instance(ctx.alice, %{hostname: "alice-bind-host-2"})
    local_2 = String.duplicate("4", 64)
    _wt_2 = register_worktree!(alice_inst_2, alice_inst_2_token, local_2, "/srv/alice/second")

    second_instance =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => alice_inst_2.id,
        "local_worktree_id" => local_2,
        "expected_driver_revision" => 1
      })

    assert_error(second_instance, 409, "binding_exists")
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    %{task: revoked_task, room: _revoked_room} = create_task!(ctx, %{title: "Revoked instance bind"})
    assert :ok = Accounts.revoke_instance(alice_inst_2.id, ctx.alice.id)

    revoked =
      bind_as(ctx.alice, ctx.alice_token, revoked_task, %{
        "instance_id" => alice_inst_2.id,
        "local_worktree_id" => local_2,
        "expected_driver_revision" => 1
      })

    assert_error(revoked, 404, "instance_not_found")
    assert_unbound!(revoked_task)

    # A new driver seat still cannot rebind through initial Bind: the old driver is
    # no longer authorized, and the new driver's stale/second Bind changes nothing.
    assert {:ok, _} =
             Driver.take_driver(task, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1
             })

    old_driver =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_local,
        "expected_driver_revision" => 2
      })

    assert_error(old_driver, 403, "driver_required")
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    stale_new_driver =
      bind_as(ctx.bob, ctx.bob_token, task, %{
        "instance_id" => ctx.bob_inst.id,
        "local_worktree_id" => @bob_local,
        "expected_driver_revision" => 1
      })

    assert_error(stale_new_driver, 409, "driver_revision_mismatch")
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    second_new_driver =
      bind_as(ctx.bob, ctx.bob_token, task, %{
        "instance_id" => ctx.bob_inst.id,
        "local_worktree_id" => @bob_local,
        "expected_driver_revision" => 2
      })

    assert_error(second_new_driver, 409, "binding_exists")
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}
    assert no_writer_state_for_task!(task)
  end

  test "Bind unlocks refused GDD resume, writer stage listing, and real GDD writer admission", ctx do
    bundle_id = bundle_revision()

    %{task: task, room: room} =
      create_task!(ctx, %{title: "GDD bind", execution_mode: "interactive"})

    set_gdd_tuple!(task, bundle_id)

    assert {:error, :binding_required} =
             Gdd.resume_gdd(task, user_credential(ctx.alice), %{
               expected_driver_revision: 1,
               expected_mode_generation: 1
             })

    assert task_mode(task) == {"interactive", 1, 1}
    assert request_count(task) == 0

    assert bind_as(ctx.alice, ctx.alice_token, task, %{
             "instance_id" => ctx.alice_inst.id,
             "local_worktree_id" => @alice_local,
             "expected_driver_revision" => 1
           }).status == 200

    resumed =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/tasks/#{task}/gdd", %{
        "schema_version" => "symmetry.v2.gdd_control_action",
        "action" => "resume_gdd",
        "expected_driver_revision" => 1,
        "expected_mode_generation" => 1
      })

    assert resumed.status == 200, resumed.resp_body
    resumed_body = json_body(resumed)
    assert resumed_body["mode_generation"] == 2
    assert resumed_body["first_stage"] == "implement"
    assert task_mode(task) == {"gdd", 2, 2}

    # An unbound GDD writer request stays pending and unlisted until Bind; after Bind it
    # is listed with its registered checkout path and admitted through the real route.
    %{task: gdd_task, room: gdd_room} =
      create_task!(ctx, %{title: "GDD stage bind", execution_mode: "gdd"})

    stage_request =
      request!(gdd_room, gdd_task,
        kind: "gdd_stage",
        stage: "implement",
        disposition: "stage",
        access_mode: "writer",
        cause_event_seq: 900
      )

    discover = build_conn() |> send_bearer(ctx.alice_inst_token) |> get("/api/v2/gdd/stage-requests/pending")
    assert discover.status == 200, discover.resp_body
    refute Enum.any?(json_body(discover)["requests"], &(&1["execution_request_id"] == stage_request))

    assert bind_as(ctx.alice, ctx.alice_token, gdd_task, %{
             "instance_id" => ctx.alice_inst.id,
             "local_worktree_id" => @alice_local,
             "expected_driver_revision" => 1
           }).status == 200

    discover = build_conn() |> send_bearer(ctx.alice_inst_token) |> get("/api/v2/gdd/stage-requests/pending")
    assert discover.status == 200, discover.resp_body
    found = Enum.find(json_body(discover)["requests"], &(&1["execution_request_id"] == stage_request))
    assert found["worktree_path"] == "/srv/alice/main"

    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, gdd_room, %{"request_id" => stage_request})
    assert admitted.status == 200, admitted.resp_body
    run = json_body(admitted)
    assert run["access_mode"] == "writer"
    assert run["worktree_id"] == ctx.alice_wt
    assert WriterLock.fetch(ctx.alice_inst.id, ctx.alice_wt).owner_run_id == run["run_id"]
    assert task_binding(gdd_task) == {ctx.alice_inst.id, ctx.alice_wt}
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    assert Repo.one!(from(w in "workrooms", where: w.id == type(^room, :binary_id), select: w.task_id)) ==
             Ecto.UUID.dump!(task)
  end

  test "Relay from a Bind-bound Task rebinds to the destination and fences the former host", ctx do
    %{task: task, room: room} = create_task!(ctx)

    assert bind_as(ctx.alice, ctx.alice_token, task, %{
             "instance_id" => ctx.alice_inst.id,
             "local_worktree_id" => @alice_local,
             "expected_driver_revision" => 1
           }).status == 200

    seq = wake!(ctx, room, "@codex pre-relay turn", "relay-wake")
    _request = request_at!(room, seq)
    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{})
    assert admitted.status == 200, admitted.resp_body
    source_run = json_body(admitted)
    start_turn!(source_run, "turn-relay-source", "native_mid_turn")

    assert {:ok, run_credential} = Accounts.authenticate_run(source_run["run_id"], source_run["run_token"])

    assert {:ok, _reply} =
             Messages.publish_reply(
               room,
               source_run["run_id"],
               run_credential,
               Map.merge(fence(source_run), %{"turn_id" => "turn-relay-source", "body" => "source turn done"})
             )

    assert release_as(ctx.alice_inst_token, ctx.alice_inst, source_run, @alice_local).status == 200

    staged =
      post_as(ctx.alice_inst_token, "/api/v2/tasks/#{task}/relay-transfers", %{
        "candidate_oid" => @candidate,
        "file_manifest_sha256" => @manifest,
        "target_instance_id" => ctx.bob_inst.id,
        "manifest" => %{},
        "excluded_paths" => []
      })

    assert staged.status == 200, staged.resp_body
    transfer_id = json_body(staged)["transfer_id"]

    consented =
      post_session(ctx.alice_token, "/api/v2/relay-transfers/#{transfer_id}/consent", %{
        "candidate_oid" => @candidate,
        "file_manifest_sha256" => @manifest,
        "target_instance_id" => ctx.bob_inst.id
      })

    assert consented.status == 200, consented.resp_body
    assert json_body(consented)["state"] == "consented"

    readback = build_conn() |> send_bearer(ctx.bob_inst_token) |> get("/api/v2/relay-transfers/#{transfer_id}")
    assert readback.status == 200
    assert json_body(readback)["source_local_worktree_id"] == @alice_local

    reserved =
      post_as(ctx.bob_inst_token, "/api/v2/relay-transfers/#{transfer_id}/reserve", %{
        "target_worktree_id" => ctx.bob_wt
      })

    assert reserved.status == 200, reserved.resp_body
    assert json_body(reserved)["state"] == "reserved"
    assert task_binding(task) == {ctx.alice_inst.id, ctx.alice_wt}

    completed =
      post_as(ctx.bob_inst_token, "/api/v2/relay-transfers/#{transfer_id}/complete", %{
        "verified_candidate_oid" => @candidate,
        "target_worktree_id" => ctx.bob_wt,
        "verified_manifest_sha256" => @manifest
      })

    assert completed.status == 200, completed.resp_body
    assert json_body(completed)["state"] == "transferred"
    assert task_binding(task) == {ctx.bob_inst.id, ctx.bob_wt}
    assert transfer_state(transfer_id) == "transferred"

    reconciled =
      post_as(ctx.bob_inst_token, "/api/v2/relay-transfers/#{transfer_id}/reconcile", %{})

    assert reconciled.status == 200, reconciled.resp_body
    assert json_body(reconciled)["state"] == "transferred"
    assert task_binding(task) == {ctx.bob_inst.id, ctx.bob_wt}

    # Former host A can neither admit writer work nor report a stale diff.
    next_seq = wake!(ctx, room, "@codex after relay", "relay-wake-2")
    next_request = request_at!(room, next_seq)

    assert_error(
      admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{"request_id" => next_request.id}),
      409,
      "host_instance_mismatch"
    )

    assert request_at!(room, next_seq).state == "pending"

    stale_diff =
      put_as(ctx.alice_inst_token, "/api/v2/tasks/#{task}/diff", %{
        "claim_id" => source_run["claim_id"],
        "generation" => source_run["generation"],
        "runtime_epoch" => source_run["runtime_epoch"],
        "run_id" => source_run["run_id"],
        "worktree_id" => ctx.alice_wt,
        "local_worktree_id" => @alice_local,
        "launch_id" => source_run["launch_id"],
        "receipt_id" => source_run["receipt_id"],
        "head" => String.duplicate("2", 40),
        "branch" => "main",
        "dirty" => true,
        "changed_paths" => 1
      })

    assert_error(stale_diff, 409, "host_instance_mismatch")
    assert worktree_diff_run_id(ctx.alice_wt) == nil
    assert task_binding(task) == {ctx.bob_inst.id, ctx.bob_wt}
    assert transfer_state(transfer_id) == "transferred"

    # The destination host admits the same pending request after the rebind.
    rebound = admit_as(ctx.bob_inst, ctx.bob_inst_token, room, %{"request_id" => next_request.id})
    assert rebound.status == 200, rebound.resp_body
    new_run = json_body(rebound)
    assert {new_run["worktree_id"], new_run["local_worktree_id"]} == {ctx.bob_wt, @bob_local}
    assert WriterLock.fetch(ctx.bob_inst.id, ctx.bob_wt).owner_run_id == new_run["run_id"]
    assert WriterLock.fetch(ctx.alice_inst.id, ctx.alice_wt).owner_run_id == nil
  end

  test "0034a admitted writer: a post becomes one steer and the watermark advances only on the verified receipt",
       ctx do
    %{task: task, room: room} = create_task!(ctx)
    seed = wake!(ctx, room, "@codex start a writer turn", "fresh-wake")
    request = request_at!(room, seed)

    bind_task!(ctx, task)
    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{"request_id" => request.id})
    assert admitted.status == 200, admitted.resp_body
    run = json_body(admitted)
    assert run["target_agent_profile"] == "codex"
    turn = start_turn!(run, "turn-fresh-1", "native_mid_turn")

    assert {:ok, message} =
             Messages.post_message(room, user_credential(ctx.alice), %{
               body: "@codex steer while active",
               client_msg_id: "fresh-steer"
             })

    assert message.seq == seed + 1
    assert message.dispositions == %{"codex" => "steer"}
    assert request_at!(room, message.seq).disposition == "steer"

    [command] = pending_steer_commands(run["run_id"])
    assert command.covered_room_seq == message.seq
    assert command.target_turn_id == turn
    assert run_row(run["run_id"]).observed_room_seq == seed

    assert {:ok, run_credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])

    assert {:ok, _acked} =
             Command.acknowledge(
               room,
               run_credential,
               Map.merge(fence(run), %{run_id: run["run_id"], command_id: command.id, command_seq: command.command_seq})
             )

    assert run_row(run["run_id"]).observed_room_seq == seed

    applied =
      put_as(run["run_token"], "/api/v2/runs/#{run["run_id"]}/steer/#{command.id}/applied", %{
        "claim_id" => run["claim_id"],
        "generation" => run["generation"],
        "runtime_epoch" => run["runtime_epoch"],
        "turn_id" => turn,
        "covered_room_seq" => message.seq
      })

    assert applied.status == 200, applied.resp_body
    assert %{"outcome" => "applied", "advanced" => true, "seq" => applied_seq} = json_body(applied)
    assert applied_seq == message.seq
    assert run_row(run["run_id"]).observed_room_seq == message.seq
    assert command_row(command.id).state == "applied"
    assert request_at!(room, message.seq).state == "applied"

    assert {:ok, reply} =
             Messages.publish_reply(
               room,
               run["run_id"],
               run_credential,
               Map.merge(fence(run), %{"turn_id" => turn, "body" => "Reply after verified steer"})
             )

    assert reply.event["seq"] == message.seq + 1
    assert reply.event["source_run_id"] == run["run_id"]
    assert run_row(run["run_id"]).observed_room_seq == message.seq
    assert Repo.aggregate(from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)), :count) == 1
  end

  test "0034b admitted writer: a zero-hop epoch admits the addressed turn and schedules no hop on reply",
       ctx do
    %{task: task, room: room} = create_task!(ctx)
    set_room_hops!(room, 0)

    assert {:ok, posted} =
             Messages.post_message(room, user_credential(ctx.alice), %{
               body: "@codex take the initial turn",
               client_msg_id: "i2-initial"
             })

    assert posted.dispositions == %{"codex" => "wake"}
    [request] = requests_at(room, posted.seq)
    assert request.target == "codex" and request.disposition == "wake"

    bind_task!(ctx, task)
    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{"request_id" => request.id})
    assert admitted.status == 200, admitted.resp_body
    run = json_body(admitted)
    turn = start_turn!(run, "turn-i2", "native_mid_turn")
    assert {:ok, run_credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])

    assert {:ok, reply} =
             Messages.publish_reply(
               room,
               run["run_id"],
               run_credential,
               Map.merge(fence(run), %{"turn_id" => turn, "body" => "done @claude_code"})
             )

    assert reply.agent_hops_remaining == 0
    assert reply.notice["payload"]["notice"] == "agent_hop_budget_exhausted"
    assert reply.notice["payload"]["skipped_targets"] == ["claude_code"]
    assert requests_at(room, reply.event["seq"]) == []
    assert request_count(task) == 1
    assert Repo.aggregate(from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id)), :count) == 1
  end

  test "0034c admitted writer: redaction withholds active steer payloads and keeps contiguous tombstones",
       ctx do
    %{task: task, room: room} = create_task!(ctx)
    seed = wake!(ctx, room, "@codex start for redaction", "redact-wake")
    request = request_at!(room, seed)

    bind_task!(ctx, task)
    admitted = admit_as(ctx.alice_inst, ctx.alice_inst_token, room, %{"request_id" => request.id})
    assert admitted.status == 200, admitted.resp_body
    run = json_body(admitted)
    _turn = start_turn!(run, "turn-redact-1", "native_mid_turn")

    assert {:ok, message} =
             Messages.post_message(room, user_credential(ctx.alice), %{
               body: "@codex #{@secret}",
               client_msg_id: "redact-steer-1"
             })

    assert {:ok, run_credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])
    assert [pending] = Command.pending(room, run_credential)
    assert pending.payload["body"] =~ @secret

    redacted =
      post_session(ctx.alice_token, "/api/v2/workrooms/#{room}/events/#{message.seq}/redact", %{
        "seq" => message.seq,
        "reason" => "leak",
        "client_command_id" => "redact-admitted"
      })

    assert redacted.status == 200, redacted.resp_body
    assert json_body(redacted)["redaction_version"] == 1
    assert Command.pending(room, run_credential) == []
    assert WriterLock.fetch(ctx.alice_inst.id, ctx.alice_wt).owner_run_id == run["run_id"]

    snapshot = join!(room, user_credential(ctx.alice), 0, 1)
    assert snapshot["redaction_version"] == 1
    assert Enum.map(snapshot["snapshot"]["recent_events"], & &1["seq"]) == [1, 2, 3]
    assert tombstone?(snapshot["snapshot"]["recent_events"], message.seq)
    refute encoded(snapshot) =~ @secret

    delta = join!(room, user_credential(ctx.alice), 1, 1)
    assert Enum.map(delta["events"], & &1["seq"]) == [2, 3]
    assert tombstone?(delta["events"], message.seq)
    refute encoded(delta) =~ @secret

    page = events!(room, user_credential(ctx.alice), after_seq: 0)
    assert Enum.map(page["events"], & &1["seq"]) == [1, 2, 3]
    assert tombstone?(page["events"], message.seq)
    refute encoded(page) =~ @secret

    assert {:ok, projection} = Query.room_state_projection(room)
    refute encoded(projection) =~ @secret

    assert Repo.one!(
             from(e in "room_events",
               where: e.workroom_id == type(^room, :binary_id) and e.seq == ^message.seq,
               select: %{payload: e.payload, is_quarantined: e.is_quarantined}
             )
           ) ==
             %{payload: %{}, is_quarantined: true}
  end

  # ---------------------------------------------------------------------------
  # Fixtures and public HTTP helpers
  # ---------------------------------------------------------------------------

  defp create_task!(ctx, attrs \\ %{}) do
    attrs =
      Map.merge(
        %{
          project_id: ctx.project_id,
          title: "Worktree bind task",
          driver_user_id: ctx.alice.id,
          author_user_id: ctx.alice.id,
          default_agent_profile: "codex"
        },
        attrs
      )

    %{task: task, workroom: room} = Tasks.create!(:portal, attrs)
    %{task: task.id, room: room.id}
  end

  defp register_worktree!(instance, token, local_id, path) do
    resp =
      build_conn()
      |> send_bearer(token)
      |> json_put("/api/v2/instances/#{instance.id}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => instance.id,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "gitdir-#{local_id}-#{System.unique_integer([:positive])}",
        "toplevel_fs_id" => "toplevel-#{local_id}-#{System.unique_integer([:positive])}",
        "git_common_dir_fs_id" => "common-#{local_id}",
        "toplevel" => path,
        "git_dir" => path <> "/.git",
        "display_path" => path
      })

    assert resp.status in [200, 201], resp.resp_body
    json_body(resp)["worktree_id"]
  end

  defp bind_task!(ctx, task) do
    resp =
      bind_as(ctx.alice, ctx.alice_token, task, %{
        "instance_id" => ctx.alice_inst.id,
        "local_worktree_id" => @alice_local,
        "expected_driver_revision" => 1
      })

    assert resp.status == 200, resp.resp_body
    json_body(resp)
  end

  defp bind_as(_user, token, task, body) do
    build_conn()
    |> send_bearer(token)
    |> send_csrf(token)
    |> json_post("/api/v2/tasks/#{task}/bind", body)
  end

  defp admit_as(_instance, token, room, body) do
    build_conn()
    |> send_bearer(token)
    |> json_post("/api/v2/workrooms/#{room}/admit", body)
  end

  defp start_turn!(run, turn_id, mode) do
    attrs =
      Map.merge(fence(run), %{
        "turn_id" => turn_id,
        "steer_mode" => mode,
        "seed_room_seq" => run["seed_room_seq"],
        "redaction_version" => run["redaction_version"]
      })

    resp = post_as(run["run_token"], "/api/v2/runs/#{run["run_id"]}/turns", attrs)
    assert resp.status == 200, resp.resp_body
    assert json_body(resp)["replayed"] == false
    turn_id
  end

  defp release_as(token, instance, run, local_id) do
    post_as(token, "/api/v2/instances/#{instance.id}/worktree-claims/release", %{
      "schema_version" => "symmetry.v2.worktree_release",
      "local_worktree_id" => local_id,
      "owner_run_id" => run["run_id"],
      "owner_session_id" => run["owner_session_id"],
      "claim_id" => run["claim_id"],
      "generation" => run["generation"],
      "runtime_epoch" => run["runtime_epoch"],
      "launch_id" => run["launch_id"],
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "linux_process_group",
        "launch_id" => run["launch_id"],
        "receipt_id" => run["receipt_id"]
      }
    })
  end

  defp wake!(ctx, room, body, client_msg_id) do
    assert {:ok, receipt} =
             Messages.post_message(room, user_credential(ctx.alice), %{
               body: body,
               client_msg_id: client_msg_id
             })

    receipt.seq
  end

  defp post_session(token, path, body) do
    build_conn() |> send_bearer(token) |> send_csrf(token) |> json_post(path, body)
  end

  defp post_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_post(path, body)
  defp put_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_put(path, body)

  defp fence(run), do: Map.take(run, ~w(claim_id generation runtime_epoch))

  defp assert_error(response, status, error) do
    assert {response.status, json_body(response)["error"]} == {status, error}
  end

  defp assert_unbound!(task) do
    assert task_binding(task) == {nil, nil}
  end

  defp task_binding(task) do
    {host, wt} =
      Repo.one!(
        from(t in "tasks",
          where: t.id == type(^task, :binary_id),
          select: {t.host_instance_id, t.worktree_id}
        )
      )

    {UUID.string(host), UUID.string(wt)}
  end

  defp no_writer_state_for_task!(task) do
    assert Repo.aggregate(
             from(r in "runs",
               join: e in "execution_requests",
               on: e.id == r.execution_request_id,
               where: e.task_id == type(^task, :binary_id)
             ),
             :count
           ) == 0

    assert Repo.aggregate(from(c in "worktree_claims"), :count) == 0
  end

  defp lease_exists?(run_id) do
    Repo.exists?(from(l in "leases", where: l.run_id == type(^run_id, :binary_id)))
  end

  defp request!(room, task, attrs) do
    Admission.insert_request!(%{
      workroom_id: room,
      task_id: task,
      kind: Keyword.fetch!(attrs, :kind),
      stage: Keyword.get(attrs, :stage),
      disposition: Keyword.fetch!(attrs, :disposition),
      access_mode: Keyword.get(attrs, :access_mode, "writer"),
      target_agent_profile: Keyword.get(attrs, :target_agent_profile, "codex"),
      cause_event_seq: Keyword.get(attrs, :cause_event_seq, System.unique_integer([:positive])),
      epoch_id: 0
    })
  end

  defp request_at!(room, seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^seq,
      select: %{id: e.id, state: e.state, kind: e.kind, disposition: e.disposition, access_mode: e.access_mode}
    )
    |> Repo.one!()
    |> Map.update!(:id, &Ecto.UUID.load!/1)
  end

  defp requests_at(room, seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^seq,
      select: %{id: e.id, target: e.target_agent_profile, disposition: e.disposition, state: e.state}
    )
    |> Repo.all()
    |> Enum.map(fn row -> %{row | id: Ecto.UUID.load!(row.id)} end)
  end

  defp request_count(task) do
    Repo.aggregate(from(e in "execution_requests", where: e.task_id == type(^task, :binary_id)), :count)
  end

  defp task_mode(task) do
    Repo.one!(
      from(t in "tasks",
        where: t.id == type(^task, :binary_id),
        select: {t.execution_mode, t.mode_generation, t.driver_revision}
      )
    )
  end

  defp set_gdd_tuple!(task, bundle_id) do
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^task, :binary_id)),
      set: [check_policy_sha256: @policy, active_bundle_revision_id: Ecto.UUID.dump!(bundle_id)]
    )

    :ok
  end

  defp set_room_hops!(room, hops) do
    Repo.update_all(
      from(w in "workrooms", where: w.id == type(^room, :binary_id)),
      set: [max_agent_hops: hops, agent_hops_remaining: hops]
    )

    :ok
  end

  defp run_row(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          active_turn: r.active_turn_id,
          observed_room_seq: r.observed_room_seq
        }
      )
    )
  end

  defp pending_steer_commands(run_id) do
    from(c in "run_commands",
      where: c.run_id == type(^run_id, :binary_id) and c.kind == "steer",
      select: %{
        id: c.id,
        command_seq: c.command_seq,
        covered_room_seq: c.covered_room_seq,
        target_turn_id: c.target_turn_id,
        state: c.state
      }
    )
    |> Repo.all()
    |> Enum.map(fn c -> %{c | id: Ecto.UUID.load!(c.id)} end)
  end

  defp command_row(command_id) do
    Repo.one!(
      from(c in "run_commands",
        where: c.id == type(^command_id, :binary_id),
        select: %{state: c.state, payload: c.payload}
      )
    )
  end

  defp worktree_diff_run_id(worktree_id) do
    Repo.one(
      from(w in "worktrees",
        where: w.id == type(^worktree_id, :binary_id),
        select: fragment("?->>'run_id'", w.diff_projection)
      )
    )
  end

  defp transfer_state(transfer_id) do
    Repo.one!(from(t in "worktree_relay_transfers", where: t.id == type(^transfer_id, :binary_id), select: t.state))
  end

  defp join!(room, credential, after_seq, redaction_version) do
    assert {:ok, payload} = Query.join(room, credential, after_seq, redaction_version)
    payload
  end

  defp events!(room, credential, opts) do
    assert {:ok, page} = Query.events(room, credential, opts)
    page
  end

  defp tombstone?(events, seq) do
    Enum.any?(events, &(&1["seq"] == seq and &1["kind"] == "quarantined_tombstone"))
  end

  defp encoded(value), do: Jason.encode!(value)
end
