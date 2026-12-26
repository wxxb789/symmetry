defmodule SymmetryControlWeb.ExecutionProtocolConformanceTest do
  use SymmetryControl.AuthCase, async: false

  import Ecto.Query
  import Phoenix.ChannelTest, only: [assert_reply: 3]
  import SymmetryControl.GraphFixtures, only: [bundle_revision: 0, project: 0, user_credential: 1]

  alias Phoenix.ChannelTest
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Token
  alias SymmetryControl.Clock
  alias SymmetryControl.Contracts
  alias SymmetryControl.Cutover.Inventory
  alias SymmetryControl.Gdd
  alias SymmetryControl.Repo
  alias SymmetryControl.Tasks
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Messages
  alias SymmetryControl.Workrooms.Switches
  alias SymmetryControlWeb.Protocol

  @transitions_file Path.join(Contracts.contracts_root(), "generated/protocol-transitions.json")
  @local_id String.duplicate("a", 64)
  @subject String.duplicate("b", 40)

  setup do
    owner = user()
    {daemon, token} = instance(owner)
    {_owner_session, owner_token} = session_token(owner)

    %{task: task, workroom: room} =
      Tasks.create!(:portal, %{
        project_id: project(),
        title: "Execution protocol conformance",
        contract: "Verify the public execution lifecycle",
        driver_user_id: owner.id,
        default_agent_profile: "codex"
      })

    %{
      task: task.id,
      room: room.id,
      daemon: daemon.id,
      token: token,
      owner: user_credential(owner),
      owner_token: owner_token
    }
  end

  test "P-E: a lost Admit acknowledgement cannot be read back by retrying the consumed request", ctx do
    seed = post_wake(ctx, readonly: true)
    request = request_at(ctx.room, seed)
    assert request.state == "pending"

    attrs = %{"request_id" => request.id, "launch_id" => "launch-pe", "receipt_id" => "rcpt-pe"}
    run = accepted_admit(ctx, attrs)
    assert_admission(ctx, run, "readonly")

    response = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", attrs)

    case replay_for("admit-run") do
      "consumes-request" ->
        assert_error(response, 404, "no_runnable_request")

      "durable" ->
        assert {response.status, json_body(response)["error"]} == {200, nil}
        receipt = json_body(response)
        assert {receipt["run_id"], receipt["claim_id"]} == {run["run_id"], run["claim_id"]}
    end

    assert request_at(ctx.room, seed).state == "running"
    assert run_state(run["run_id"]).state == "claimed"

    assert [run_id] =
             Repo.all(from(r in "runs", where: r.execution_request_id == type(^request.id, :binary_id), select: r.id))

    assert Ecto.UUID.load!(run_id) == run["run_id"]
    assert_unbound(ctx)
  end

  test "P-J: Start replay after Publish checks durable turn state, not just a successful response", ctx do
    seed = post_wake(ctx, readonly: true)
    run = accepted_admit(ctx)
    attrs = start_turn(ctx, run, "turn-pj")

    replay = post_as(ctx.token, run_path(run, "turns"), attrs)
    assert replay.status == 200
    assert %{"replayed" => true, "observed_room_seq" => ^seed} = json_body(replay)

    body = turn_body(ctx, run, "turn-pj", "A contiguous reply")
    seq = seed + 1
    # The next test pins the independently broken HTTP acknowledgement. Exercise
    # the public mutation here so repairing that ACK does not mask the P-J witness.
    assert {:ok, credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])
    assert {:ok, %{seq: ^seq, wakeups: []}} = Messages.publish_reply(ctx.room, run["run_id"], credential, body)
    assert %{active_turn: nil, last_turn: "turn-pj", state: "running", observed: ^seed} = run_state(run["run_id"])
    assert event_sequences(run["run_id"], "message") == [seq]
    assert_error(post_as(ctx.token, run_path(run, "room-messages"), body), 409, "turn_not_active")

    response = post_as(ctx.token, run_path(run, "turns"), attrs)

    case replay_for("start-turn") do
      "reopens-after-publish" ->
        assert response.status == 200, response.resp_body
        assert %{"replayed" => false} = json_body(response)
        assert run_state(run["run_id"]).active_turn == "turn-pj"
        assert_error(post_as(ctx.token, run_path(run, "room-messages"), body), 409, "stale_room_seq")

      "never-reopens" ->
        assert run_state(run["run_id"]).active_turn == nil
    end

    assert event_sequences(run["run_id"], "message") == [seq]
  end

  test "visible Publish commits even though the closed wire receipt rejects turn_ref", ctx do
    seed = post_wake(ctx, readonly: true)
    run = accepted_admit(ctx)
    start_turn(ctx, run, "turn-visible")

    body = turn_body(ctx, run, "turn-visible", "A visible agent message")

    assert_raise Protocol.ResponseError, ~r/Runs_publishRoomMessage.*turn_ref/, fn ->
      post_as(run["run_token"], run_path(run, "room-messages"), body)
    end

    seq = seed + 1

    assert [{^seq, %{"body" => "A visible agent message", "turn_ref" => nil}}] =
             Repo.all(
               from(e in "room_events",
                 where: e.source_run_id == type(^run["run_id"], :binary_id) and e.kind == "message",
                 select: {e.seq, e.payload}
               )
             )

    assert %{active_turn: nil, last_turn: "turn-visible"} = run_state(run["run_id"])
    assert_error(post_as(ctx.token, run_path(run, "room-messages"), body), 409, "turn_not_active")
  end

  test "silent read-only reply publishes no event and closes the turn without ending the Run", ctx do
    seed = post_wake(ctx, readonly: true)
    run = accepted_admit(ctx)
    start_turn(ctx, run, "turn-silent")

    body = ctx |> turn_body(run, "turn-silent", "NO_REPLY") |> Map.put("mutation_evidence_status", "observed")
    response = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert response.status == 200, response.resp_body
    assert %{"room_seq" => ^seed, "silent" => true, "event" => nil, "seq" => nil} = json_body(response)
    assert %{active_turn: nil, last_turn: "turn-silent", state: "running"} = run_state(run["run_id"])
    assert event_sequences(run["run_id"], "message") == []
  end

  test "stale reply holds once and enqueues a real read-only reconciliation", ctx do
    seed = post_wake(ctx, readonly: true)
    run = accepted_admit(ctx)
    start_turn(ctx, run, "turn-held")
    new_seq = post_wake(ctx, readonly: true, id: "new-input")

    body = turn_body(ctx, run, "turn-held", "A stale draft")
    rejected = post_as(run["run_token"], run_path(run, "room-messages"), body)
    assert_error(rejected, 409, "stale_room_seq")
    assert json_body(rejected)["context"]["current_room_seq"] == new_seq
    assert event_sequences(run["run_id"], "message") == []

    held = post_as(run["run_token"], run_path(run, "room-held-drafts"), body)
    assert held.status == 200, held.resp_body
    assert %{"seq" => seq, "state" => "reconciling", "reconcile_request_id" => request_id} = json_body(held)
    assert event_sequences(run["run_id"], "held_draft") == [seq]
    assert run_state(run["run_id"]).observed == seed
    assert is_nil(run_state(run["run_id"]).active_turn)

    replay = post_as(ctx.token, run_path(run, "room-held-drafts"), body)
    assert replay.status == 200, replay.resp_body
    assert %{"seq" => ^seq, "replayed" => true} = json_body(replay)
    assert event_sequences(run["run_id"], "held_draft") == [seq]
    assert %{id: ^request_id, state: "pending", kind: "reconcile_draft"} = request_at(ctx.room, seq)

    reconciler = accepted_admit(ctx, %{"request_id" => request_id})
    assert_admission(ctx, reconciler, "readonly")
  end

  test "terminal within grace ends the Run, expires approval, and replays after grace without the Run token", ctx do
    seed = post_wake(ctx, readonly: true)
    run = accepted_admit(ctx)
    start_turn(ctx, run, "turn-end")

    approval = Ecto.UUID.generate()

    approval_body =
      ctx
      |> turn_body(run, "turn-end", "")
      |> Map.delete("body")
      |> Map.merge(%{"approval_id" => approval, "payload" => %{"tool_name" => "read"}})

    opened = post_as(run["run_token"], run_path(run, "approvals"), approval_body)
    assert opened.status == 200, opened.resp_body
    assert %{"approval_id" => ^approval, "state" => "pending"} = json_body(opened)

    transition = "terminal-conformance"

    body =
      Map.merge(fence(run), %{
        "schema_version" => "symmetry.v2.terminal_transition",
        "transition_id" => transition,
        "state" => "succeeded"
      })

    path = run_path(run, "terminal/#{transition}")
    {:ok, expiry, 0} = DateTime.from_iso8601(run["lease_expires_at"])
    Clock.put_test_time(DateTime.shift(expiry, second: 1))
    assert_error(post_as(ctx.token, run_path(run, "turns"), turn_start_attrs(run, "turn-end")), 409, "lease_expired")

    settled = put_as(ctx.token, path, body)
    assert settled.status == 200, settled.resp_body
    assert %{"outcome" => "accepted", "state" => "succeeded"} = json_body(settled)
    assert %{state: "succeeded", active_turn: nil, terminal: ^transition} = run_state(run["run_id"])
    assert request_at(ctx.room, seed).state == "done"

    Clock.put_test_time(DateTime.shift(expiry, second: 481))
    replay = put_as(ctx.token, path, body)
    assert replay.status == 200, replay.resp_body
    assert %{"outcome" => "replayed", "transition_id" => ^transition} = json_body(replay)
    assert_error(put_as(ctx.token, path, Map.put(body, "state", "failed")), 409, "idempotency_conflict")
    assert %{state: "succeeded", terminal: ^transition} = run_state(run["run_id"])

    approval_replay = post_as(ctx.token, run_path(run, "approvals"), approval_body)
    assert approval_replay.status == 200, approval_replay.resp_body
    assert %{"replayed" => true, "state" => "expired"} = json_body(approval_replay)

    assert Repo.one!(from(a in "approval_requests", where: a.id == type(^approval, :binary_id), select: a.status)) ==
             "expired"

    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run["run_id"], :binary_id)))
  end

  test "registration does not bind the Task; unbound writer Admit refuses while read-only admission and reads stay reachable",
       ctx do
    base = "/api/v2/instances/#{ctx.daemon}"

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{@local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => @local_id,
        "git_dir_fs_id" => "git-dir-id",
        "toplevel_fs_id" => "checkout-id",
        "toplevel" => "/workspace",
        "git_dir" => "/workspace/.git"
      })

    assert registered.status == 201, registered.resp_body
    assert_unbound(ctx)

    # D2/D7 (0047a): registration does not bind the Task, and Admit refuses the
    # unbound writer visibly with binding_required before creating any Run, lease,
    # or Control claim.
    writer_seq = post_wake(ctx)
    writer_request = request_at(ctx.room, writer_seq)
    refused = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", %{"request_id" => writer_request.id})
    assert_error(refused, 422, "binding_required")
    assert request_at(ctx.room, writer_seq).state == "pending"
    assert_unbound(ctx)

    readonly_seq = post_wake(ctx, readonly: true, id: "readonly-input")
    readonly_request = request_at(ctx.room, readonly_seq)
    run = accepted_admit(ctx, %{"request_id" => readonly_request.id})
    assert_admission(ctx, run, "readonly")
    assert is_nil(run["worktree_id"])

    readonly = %{"head" => @subject, "dirty" => false, "changed_paths" => 0}

    heartbeat =
      post_as(ctx.token, "#{base}/heartbeat", %{
        "schema_version" => "symmetry.v2.worktree_heartbeat",
        "instance_id" => ctx.daemon,
        "generated_at" => DateTime.to_iso8601(Clock.now()),
        "worktrees" => [
          %{
            "local_worktree_id" => @local_id,
            "claim" => %{"state" => "writer", "owner_run_id" => run["run_id"]},
            "read_only" => readonly
          }
        ],
        "harnesses" => [],
        "harness" => %{
          "drift" => Map.new(~w(missing modified untracked pending_approval merge_required), &{&1, []}),
          "pending_merge_proposals" => 0
        }
      })

    assert heartbeat.status == 200, heartbeat.resp_body

    assert Repo.one!(from(w in "worktrees", where: w.instance_id == type(^ctx.daemon, :binary_id), select: w.read_only)) ==
             readonly

    assert {:ok, expiry, 0} = DateTime.from_iso8601(run["lease_expires_at"])

    assert Repo.one!(from(l in "leases", where: l.run_id == type(^run["run_id"], :binary_id), select: l.expires_at)) ==
             expiry

    assert_unbound(ctx)

    launch = %{"launch_id" => run["launch_id"], "receipt_id" => run["receipt_id"]}
    coords = Map.merge(fence(run), Map.put(launch, "local_worktree_id", @local_id))
    diff = Map.put(coords, "run_id", run["run_id"])
    assert_error(put_as(ctx.token, "/api/v2/tasks/#{ctx.task}/diff", diff), 409, "host_instance_mismatch")

    claim =
      Map.merge(coords, %{
        "schema_version" => "symmetry.v2.worktree_claim",
        "access_mode" => "writer",
        "owner_run_id" => run["run_id"],
        "owner_session_id" => run["owner_session_id"]
      })

    assert_error(post_as(ctx.token, "#{base}/worktree-claims", claim), 409, "run_not_writer")

    release =
      claim
      |> Map.drop(["receipt_id", "access_mode"])
      |> Map.put("schema_version", "symmetry.v2.worktree_release")
      |> Map.put("stop_proof", Map.merge(launch, %{"wait_stopped" => true, "os_mechanism" => "linux_process_group"}))

    assert_error(post_as(ctx.token, "#{base}/worktree-claims/release", release), 409, "worktree_claim_conflict")

    assert {:error, :worktree_required} =
             Switches.initiate(ctx.task, ctx.owner, %{
               from_run_id: run["run_id"],
               to_agent_profile: "pi",
               expected_driver_revision: 1
             })

    assert_error(
      post_as(ctx.token, "/api/v2/tasks/#{ctx.task}/relay-transfers", %{
        "candidate_oid" => @subject,
        "file_manifest_sha256" => @local_id,
        "target_instance_id" => ctx.daemon
      }),
      409,
      "host_instance_mismatch"
    )

    assert_unbound(ctx)
    refute Repo.exists?(from(s in "run_stops", where: s.run_id == type(^run["run_id"], :binary_id)))
    refute Repo.exists?(from(s in "agent_switch_handoffs", where: s.from_run_id == type(^run["run_id"], :binary_id)))
    refute Repo.exists?(from(t in "worktree_relay_transfers", where: t.task_id == type(^ctx.task, :binary_id)))
  end

  test "GDD resume refuses an unbound Task with binding_required before mode change or stage enqueue", ctx do
    _bundle = bundle_revision()

    assert {:error, :binding_required} =
             Gdd.resume_gdd(ctx.task, ctx.owner, %{expected_driver_revision: 1, expected_mode_generation: 1})

    assert task_profile(ctx.task) == {"interactive", 1, 1}
    assert request_count(ctx.task) == 0
    assert event_count(ctx.room) == 0

    response =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/gdd", %{
        "schema_version" => "symmetry.v2.gdd_control_action",
        "action" => "resume_gdd",
        "expected_driver_revision" => 1,
        "expected_mode_generation" => 1
      })

    assert_error(response, 422, "binding_required")
    assert task_profile(ctx.task) == {"interactive", 1, 1}
    assert request_count(ctx.task) == 0
    assert event_count(ctx.room) == 0

    discover = build_conn() |> send_bearer(ctx.token) |> get("/api/v2/gdd/stage-requests/pending")
    assert discover.status == 200, discover.resp_body
    assert json_body(discover)["requests"] == []

    assert_unbound(ctx)
  end

  test "bind-task: driver Bind authorizes a bound writer Admit, Start and publish without SQL binding", ctx do
    assert replay_for("bind-task") == "matching-binding"
    base = "/api/v2/instances/#{ctx.daemon}"
    local_id = String.duplicate("d", 64)

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "git-dir-bind",
        "toplevel_fs_id" => "checkout-bind",
        "toplevel" => "/workspace/bind",
        "git_dir" => "/workspace/bind/.git"
      })

    assert registered.status == 201, registered.resp_body
    worktree_id = json_body(registered)["worktree_id"]

    writer_seq = post_wake(ctx, id: "bind-wake")
    writer_request = request_at(ctx.room, writer_seq)

    assert_error(
      post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", %{"request_id" => writer_request.id}),
      422,
      "binding_required"
    )

    assert request_at(ctx.room, writer_seq).state == "pending"
    assert_unbound(ctx)

    bob = user()
    {_bob_session, bob_token} = session_token(bob)

    non_driver =
      build_conn()
      |> send_bearer(bob_token)
      |> send_csrf(bob_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", %{
        "instance_id" => ctx.daemon,
        "local_worktree_id" => local_id,
        "expected_driver_revision" => 1
      })

    assert_error(non_driver, 403, "driver_required")
    assert_unbound(ctx)

    stale =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", %{
        "instance_id" => ctx.daemon,
        "local_worktree_id" => local_id,
        "expected_driver_revision" => 2
      })

    assert_error(stale, 409, "driver_revision_mismatch")
    assert_unbound(ctx)

    bind_body = %{
      "instance_id" => ctx.daemon,
      "local_worktree_id" => local_id,
      "expected_driver_revision" => 1,
      "client_command_id" => "bind-conformance"
    }

    bound =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", bind_body)

    assert bound.status == 200, bound.resp_body

    assert %{
             "task_id" => task_id,
             "host_instance_id" => host_id,
             "worktree_id" => bound_wt,
             "local_worktree_id" => ^local_id,
             "driver_revision" => 1,
             "replayed" => false
           } = json_body(bound)

    assert {task_id, host_id, bound_wt} == {ctx.task, ctx.daemon, worktree_id}

    replay =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", bind_body)

    assert replay.status == 200
    assert json_body(replay)["replayed"] == true
    assert task_binding(ctx.task) == {ctx.daemon, worktree_id}

    run = accepted_admit(ctx, %{"request_id" => writer_request.id})
    assert_admission(ctx, run, "writer")
    assert {run["worktree_id"], run["local_worktree_id"]} == {worktree_id, local_id}

    assert Repo.one!(
             from(c in "worktree_claims",
               where: c.instance_id == type(^ctx.daemon, :binary_id) and c.worktree_id == type(^worktree_id, :binary_id),
               select: c.owner_run_id
             )
           ) == Ecto.UUID.dump!(run["run_id"])

    start_turn(ctx, run, "turn-bind")
    assert {:ok, credential} = Accounts.authenticate_run(run["run_id"], run["run_token"])

    assert {:ok, %{seq: reply_seq}} =
             Messages.publish_reply(
               ctx.room,
               run["run_id"],
               credential,
               turn_body(ctx, run, "turn-bind", "Bound writer reply")
             )

    assert reply_seq == writer_seq + 1
    assert run_state(run["run_id"]).active_turn == nil
    assert task_binding(ctx.task) == {ctx.daemon, worktree_id}
  end

  test "list-gdd-requests offers read-only stages but no unbound writer stage", ctx do
    Repo.update_all(
      from(t in "tasks", where: t.id == type(^ctx.task, :binary_id)),
      set: [execution_mode: "gdd", mode_generation: 1]
    )

    writer =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "gdd_stage",
        stage: "implement",
        disposition: "stage",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: 1,
        epoch_id: 0
      })

    readonly =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "gdd_stage",
        stage: "review",
        disposition: "stage",
        access_mode: "readonly",
        target_agent_profile: "codex",
        cause_event_seq: 2,
        epoch_id: 0
      })

    discover = build_conn() |> send_bearer(ctx.token) |> get("/api/v2/gdd/stage-requests/pending")
    assert discover.status == 200, discover.resp_body
    assert Enum.map(json_body(discover)["requests"], & &1["execution_request_id"]) == [readonly]

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer, :binary_id),
               select: e.state
             )
           ) == "pending"
  end

  test "product-bound switch Stop ends the source Run and Request before completion admits the target",
       ctx do
    assert replay_for("record-switch-stop") == "canonical-body"
    base = "/api/v2/instances/#{ctx.daemon}"
    local_id = String.duplicate("e", 64)

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "git-dir-switch",
        "toplevel_fs_id" => "checkout-switch",
        "toplevel" => "/workspace/switch",
        "git_dir" => "/workspace/switch/.git"
      })

    assert registered.status == 201, registered.resp_body
    worktree_id = json_body(registered)["worktree_id"]

    bound =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", %{
        "instance_id" => ctx.daemon,
        "local_worktree_id" => local_id,
        "expected_driver_revision" => 1
      })

    assert bound.status == 200, bound.resp_body

    writer_seq = post_wake(ctx, id: "switch-wake")
    writer_request = request_at(ctx.room, writer_seq)
    run = accepted_admit(ctx, %{"request_id" => writer_request.id})
    assert run["access_mode"] == "writer"
    assert run["worktree_id"] == worktree_id

    initiate =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/switch", %{
        "from_run_id" => run["run_id"],
        "to_agent_profile" => "claude_code",
        "expected_driver_revision" => 1
      })

    assert initiate.status == 202, initiate.resp_body
    switch_id = json_body(initiate)["switch_id"]
    assert is_binary(switch_id)
    assert %{state: "stopping", active_turn: nil} = run_state(run["run_id"])

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer_request.id, :binary_id),
               select: e.state
             )
           ) == "running"

    proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "linux_process_group",
      "claim_id" => run["claim_id"],
      "generation" => run["generation"],
      "runtime_epoch" => run["runtime_epoch"],
      "owner_session_id" => run["owner_session_id"],
      "launch_id" => run["launch_id"],
      "receipt_id" => run["receipt_id"]
    }

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run["run_id"],
      "stop_proof" => proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => worktree_id,
      "from_run_id" => run["run_id"],
      "outcome" => "completed",
      "stop_proof" => proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "switch-conformance-target",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    # Completion cannot settle the switch or admit the target before source End.
    assert_error(
      put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion),
      409,
      "stop_not_proven"
    )

    assert %{state: "stopping", terminal: nil} = run_state(run["run_id"])

    stop = put_as(ctx.token, "/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert stop.status == 200, stop.resp_body
    assert json_body(stop)["outcome"] == "accepted"

    assert %{state: "stopped", terminal: "switch-stop-" <> ^switch_id, active_turn: nil} =
             run_state(run["run_id"])

    assert Repo.one!(
             from(e in "execution_requests",
               where: e.id == type(^writer_request.id, :binary_id),
               select: e.state
             )
           ) == "done"

    claim =
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^ctx.daemon, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: %{owner_run_id: c.owner_run_id, active_switch_id: c.active_switch_id}
        )
      )

    assert claim.owner_run_id == nil
    assert claim.active_switch_id == Ecto.UUID.dump!(switch_id)

    refute Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and e.disposition == "wake"
             )
           )

    completed = put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion)
    assert completed.status == 200, completed.resp_body
    assert %{"state" => "completed", "replayed" => false} = json_body(completed)

    assert Repo.exists?(
             from(e in "execution_requests",
               where:
                 e.workroom_id == type(^ctx.room, :binary_id) and
                   e.target_agent_profile == "claude_code" and
                   e.disposition == "wake" and e.state == "pending"
             )
           )

    replay_stop = put_as(ctx.token, "/api/v2/receipts/stop-proof/#{switch_id}", stop_body)
    assert replay_stop.status == 200, replay_stop.resp_body
    assert json_body(replay_stop)["replayed"] == true
    assert %{state: "stopped", terminal: "switch-stop-" <> ^switch_id} = run_state(run["run_id"])

    replay_completion = put_as(ctx.token, "/api/v2/receipts/switch-completion/#{switch_id}", completion)
    assert replay_completion.status == 200, replay_completion.resp_body
    assert json_body(replay_completion)["replayed"] == true

    inventory = Inventory.build(%{}, %{})
    assert inventory["residuals"]["active_runs"] == []
    assert inventory["residuals"]["worktree_claims"] == []
    assert inventory["residuals"]["active_switch_handoffs"] == []
  end

  test "one launch per run: a stopped writer run cannot reacquire after release while a new run can",
       ctx do
    local_id = String.duplicate("f", 64)
    base = "/api/v2/instances/#{ctx.daemon}"

    registered =
      put_as(ctx.token, "#{base}/worktrees/#{local_id}", %{
        "schema_version" => "symmetry.v2.worktree_registration",
        "instance_id" => ctx.daemon,
        "worktree_id" => local_id,
        "git_dir_fs_id" => "git-dir-one-launch",
        "toplevel_fs_id" => "checkout-one-launch",
        "toplevel" => "/workspace/one-launch",
        "git_dir" => "/workspace/one-launch/.git"
      })

    assert registered.status == 201, registered.resp_body
    worktree_id = json_body(registered)["worktree_id"]

    bound =
      build_conn()
      |> send_bearer(ctx.owner_token)
      |> send_csrf(ctx.owner_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/bind", %{
        "instance_id" => ctx.daemon,
        "local_worktree_id" => local_id,
        "expected_driver_revision" => 1
      })

    assert bound.status == 200, bound.resp_body

    writer_seq = post_wake(ctx, id: "one-launch-wake")
    writer_request = request_at(ctx.room, writer_seq)
    run = accepted_admit(ctx, %{"request_id" => writer_request.id})
    assert run["access_mode"] == "writer"

    release = %{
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
    }

    released = post_as(ctx.token, "#{base}/worktree-claims/release", release)
    assert released.status == 200, released.resp_body
    assert json_body(released)["outcome"] == "released"

    claim_state = fn ->
      Repo.one!(
        from(c in "worktree_claims",
          where:
            c.instance_id == type(^ctx.daemon, :binary_id) and
              c.worktree_id == type(^worktree_id, :binary_id),
          select: {c.owner_run_id, c.lock_version, c.owner_fence}
        )
      )
    end

    stops = fn ->
      Repo.all(
        from(s in "run_stops",
          where: s.run_id == type(^run["run_id"], :binary_id),
          select: {s.launch_id, s.proof_sha256, s.worktree_id}
        )
      )
    end

    assert {nil, lock_version, nil} = claim_state.()
    assert [{launch, _digest, stored_wt}] = run_stops = stops.()
    assert launch == run["launch_id"]
    assert Ecto.UUID.load!(stored_wt) == worktree_id

    reacquire =
      release
      |> Map.drop(["stop_proof"])
      |> Map.merge(%{
        "schema_version" => "symmetry.v2.worktree_claim",
        "access_mode" => "writer",
        "launch_id" => "launch-second",
        "receipt_id" => "rcpt-second"
      })

    assert_error(post_as(ctx.token, "#{base}/worktree-claims", reacquire), 409, "worktree_claim_conflict")
    assert {nil, ^lock_version, nil} = claim_state.()
    assert stops.() == run_stops

    second_seq = post_wake(ctx, id: "one-launch-wake-2")
    second_request = request_at(ctx.room, second_seq)
    next = accepted_admit(ctx, %{"request_id" => second_request.id})
    assert {next_owner, next_version, _fence} = claim_state.()
    assert next_owner == Ecto.UUID.dump!(next["run_id"])
    assert next_version == lock_version + 1

    assert_error(post_as(ctx.token, "#{base}/worktree-claims", reacquire), 409, "worktree_claim_conflict")
    assert {^next_owner, ^next_version, _fence} = claim_state.()
    assert stops.() == run_stops

    replay = post_as(ctx.token, "#{base}/worktree-claims/release", release)
    assert replay.status == 200, replay.resp_body
    assert json_body(replay)["outcome"] == "released"
    assert {^next_owner, ^next_version, _fence} = claim_state.()
    assert stops.() == run_stops
  end

  test "unbound writer wake refuses before a Run while a read-only Run joins, pulls and previews", ctx do
    writer_seq = post_wake(ctx)
    writer_request = request_at(ctx.room, writer_seq)
    refused = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", %{"request_id" => writer_request.id})
    assert_error(refused, 422, "binding_required")
    assert request_at(ctx.room, writer_seq).state == "pending"
    assert_unbound(ctx)

    seed = post_wake(ctx, readonly: true, id: "readonly-input")
    readonly_request = request_at(ctx.room, seed)
    run = accepted_admit(ctx, %{"request_id" => readonly_request.id})
    assert_admission(ctx, run, "readonly")
    start_turn(ctx, run, "turn-readonly", "unsupported")

    assert {:ok, socket} =
             ChannelTest.connect(SymmetryControlWeb.UserSocket, %{"run_id" => run["run_id"]},
               connect_info: %{auth_token: ctx.token}
             )

    assert {:ok, joined, channel} =
             ChannelTest.join(socket, "workroom:#{ctx.room}", %{
               "protocol_version" => Contracts.protocol_version()
             })

    assert joined["active_turns"] == [%{"run_id" => run["run_id"], "turn_id" => "turn-readonly"}]

    pull = ChannelTest.push(channel, "pull_commands", %{})
    assert_reply pull, :ok, %{commands: []}

    events = ChannelTest.push(channel, "pull_events", %{"after_seq" => seed, "redaction_version" => 0})
    assert_reply events, :ok, %{"room_seq" => ^seed}

    preview =
      ChannelTest.push(
        channel,
        "run:chunk",
        Map.merge(fence(run), %{
          "run_id" => run["run_id"],
          "turn_id" => "turn-readonly",
          "chunk_seq" => 1,
          "text" => "Tentative"
        })
      )

    assert_reply preview, :ok, %{accepted: true, chunk_seq: 1}
    assert event_sequences(run["run_id"], "message") == []
  end

  defp replay_for(transition) do
    @transitions_file |> File.read!() |> Jason.decode!() |> get_in([Access.key!(transition), Access.key!("replay")])
  end

  defp post_wake(ctx, opts \\ []) do
    readonly = if opts[:readonly], do: ["codex"], else: []
    id = Keyword.get(opts, :id, "seed-input")

    assert {:ok, %{seq: seq}} =
             Messages.post_message(ctx.room, ctx.owner, %{
               body: "@codex #{id}",
               client_msg_id: id,
               readonly_targets: readonly
             })

    seq
  end

  defp accepted_admit(ctx, attrs \\ %{}) do
    response = post_as(ctx.token, "/api/v2/workrooms/#{ctx.room}/admit", attrs)
    assert response.status == 200, response.resp_body
    json_body(response)
  end

  defp assert_admission(ctx, run, access) do
    assert run["workroom_id"] == ctx.room
    assert run["task_id"] == ctx.task
    assert run["access_mode"] == access
    assert run_state(run["run_id"]).state == "claimed"
    hash = Token.hash(run["run_token"])

    assert Repo.one!(
             from(l in "leases", where: l.run_id == type(^run["run_id"], :binary_id), select: l.lease_token_sha256)
           ) == hash
  end

  defp assert_unbound(ctx) do
    assert Repo.one!(
             from(t in "tasks", where: t.id == type(^ctx.task, :binary_id), select: {t.host_instance_id, t.worktree_id})
           ) == {nil, nil}

    refute Repo.exists?(
             from(w in "worktree_claims",
               where: w.instance_id == type(^ctx.daemon, :binary_id) and not is_nil(w.owner_run_id)
             )
           )
  end

  defp task_binding(task_id) do
    {host, wt} =
      Repo.one!(
        from(t in "tasks",
          where: t.id == type(^task_id, :binary_id),
          select: {t.host_instance_id, t.worktree_id}
        )
      )

    {SymmetryControl.UUID.string(host), SymmetryControl.UUID.string(wt)}
  end

  defp start_turn(ctx, run, turn, mode \\ "unsupported") do
    attrs = run |> turn_start_attrs(turn) |> Map.put("steer_mode", mode)
    response = post_as(run["run_token"], run_path(run, "turns"), attrs)
    assert response.status == 200, response.resp_body
    assert %{"replayed" => false, "turn_id" => ^turn} = json_body(response)
    assert run["workroom_id"] == ctx.room
    assert %{state: "running", active_turn: ^turn} = run_state(run["run_id"])
    attrs
  end

  defp turn_start_attrs(run, turn) do
    Map.merge(fence(run), %{
      "turn_id" => turn,
      "steer_mode" => "unsupported",
      "seed_room_seq" => run["seed_room_seq"],
      "redaction_version" => run["redaction_version"]
    })
  end

  defp turn_body(ctx, run, turn, body) do
    Map.merge(fence(run), %{"turn_id" => turn, "workroom_id" => ctx.room, "body" => body})
  end

  defp fence(run), do: Map.take(run, ~w(claim_id generation runtime_epoch))
  defp run_path(run, suffix), do: "/api/v2/runs/#{run["run_id"]}/#{suffix}"
  defp post_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_post(path, body)
  defp put_as(token, path, body), do: build_conn() |> send_bearer(token) |> json_put(path, body)

  defp assert_error(response, status, error) do
    assert {response.status, json_body(response)["error"]} == {status, error}
  end

  defp request_at(room, seq) do
    from(e in "execution_requests",
      where: e.workroom_id == type(^room, :binary_id) and e.cause_event_seq == ^seq,
      select: %{id: e.id, state: e.state, kind: e.kind, disposition: e.disposition}
    )
    |> Repo.one!()
    |> Map.update!(:id, &Ecto.UUID.load!/1)
  end

  defp run_state(run_id) do
    Repo.one!(
      from(r in "runs",
        where: r.id == type(^run_id, :binary_id),
        select: %{
          state: r.state,
          active_turn: r.active_turn_id,
          last_turn: r.last_turn_id,
          observed: r.observed_room_seq,
          terminal: r.terminal_transition_id
        }
      )
    )
  end

  defp event_sequences(run_id, kind) do
    Repo.all(
      from(e in "room_events", where: e.source_run_id == type(^run_id, :binary_id) and e.kind == ^kind, select: e.seq)
    )
  end

  defp task_profile(task_id) do
    Repo.one!(
      from(t in "tasks",
        where: t.id == type(^task_id, :binary_id),
        select: {t.execution_mode, t.mode_generation, t.driver_revision}
      )
    )
  end

  defp request_count(task_id) do
    Repo.aggregate(from(e in "execution_requests", where: e.task_id == type(^task_id, :binary_id)), :count)
  end

  defp event_count(room_id) do
    Repo.aggregate(from(e in "room_events", where: e.workroom_id == type(^room_id, :binary_id)), :count)
  end
end
