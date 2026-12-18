defmodule SymmetryControlWeb.WorkroomRelayHttpTest do
  use SymmetryControl.ConnCase, async: false

  import Ecto.Query
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission
  alias SymmetryControl.Workrooms.Notify
  alias SymmetryControl.Workrooms.Query
  alias SymmetryControl.Workrooms.Switches

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    project = project()
    {instance_record, instance_token} = instance(alice)
    worktree = worktree(instance_record)

    task =
      task(project, alice, %{
        host_instance_id: instance_record.id,
        worktree_id: worktree,
        execution_mode: "gdd"
      })

    room = workroom(project, %{task_id: task, max_agent_hops: 3})
    {_session, bob_token} = session_token(bob)
    {_alice_session, alice_token} = session_token(alice)

    %{
      alice: alice,
      bob: bob,
      project: project,
      instance: instance_record,
      instance_token: instance_token,
      worktree: worktree,
      task: task,
      room: room,
      bob_token: bob_token,
      alice_token: alice_token
    }
  end

  test "User B takes driver by CAS while Instance A keeps its worktree", ctx do
    conn =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> send_csrf(ctx.bob_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/driver", %{
        "expected_driver_user_id" => ctx.alice.id,
        "expected_driver_revision" => 1
      })

    assert conn.status == 200
    body = json_body(conn)
    assert body["driver_revision"] == 2
    assert body["event"]["payload"]["driver_user_id"] == ctx.bob.id

    relocked_task =
      Repo.one(
        from(t in "tasks",
          where: t.id == type(^ctx.task, :binary_id),
          select: %{
            driver_user_id: t.driver_user_id,
            host_instance_id: t.host_instance_id,
            worktree_id: t.worktree_id,
            driver_revision: t.driver_revision
          }
        )
      )

    assert relocked_task.driver_user_id == Ecto.UUID.dump!(ctx.bob.id)
    assert relocked_task.host_instance_id == Ecto.UUID.dump!(ctx.instance.id)
    assert relocked_task.worktree_id == Ecto.UUID.dump!(ctx.worktree)
    assert relocked_task.driver_revision == 2

    assert Repo.aggregate(
             from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id)),
             :count
           ) == 1
  end

  test "a stale driver revision is rejected with 409 and no mutation", ctx do
    conn =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/driver", %{
        "expected_driver_user_id" => ctx.alice.id,
        "expected_driver_revision" => 7
      })

    assert conn.status == 409
    assert json_body(conn)["error"] == "driver_revision_mismatch"

    assert Repo.one(
             from(t in "tasks",
               where: t.id == type(^ctx.task, :binary_id),
               select: %{revision: t.driver_revision, driver: t.driver_user_id}
             )
           ) == %{revision: 1, driver: Ecto.UUID.dump!(ctx.alice.id)}
  end

  test "switch initiation, durable stop proof, and completion traverse the wire contracts", ctx do
    run = run(ctx.instance, ctx.alice, ctx.room, %{target_agent_profile: "codex", task_id: ctx.task})

    SymmetryControl.Worktrees.WriterLock.acquire!(
      ctx.worktree,
      SymmetryControl.GraphFixtures.instance_credential(ctx.instance),
      %{
        run_id: run.run_id,
        claim_id: run.claim_id,
        generation: 1,
        runtime_epoch: 0,
        owner_session_id: "session-" <> run.run_id,
        launch_id: "launch-" <> run.run_id
      }
    )

    initiate =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/switch", %{
        "from_run_id" => run.run_id,
        "to_agent_profile" => "claude_code",
        "expected_driver_revision" => 1
      })

    assert initiate.status == 202
    switch_id = json_body(initiate)["switch_id"]
    assert switch_id

    proof = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> run.run_id,
        "launch_id" => "launch-" <> run.run_id,
        "receipt_id" => "rcpt-" <> run.run_id
      },
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    stop =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/receipts/stop-proof/#{switch_id}", proof)

    assert stop.status == 200
    assert json_body(stop)["outcome"] == "accepted"

    completion = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => run.run_id,
      "outcome" => "completed",
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => run.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> run.run_id,
        "launch_id" => "launch-" <> run.run_id,
        "receipt_id" => "rcpt-" <> run.run_id
      },
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-1",
        "losses" => %{
          "encrypted_thinking_stripped" => 1,
          "role_flattened" => 1,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    completed =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/receipts/switch-completion/#{switch_id}", completion)

    assert completed.status == 200
    body = json_body(completed)
    assert body["switch_id"] == switch_id
    assert body["state"] == "completed"
    assert body["fidelity"]["converted"] == true
    refute body["replayed"]

    replay =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/receipts/switch-completion/#{switch_id}", completion)

    assert replay.status == 200
    assert json_body(replay)["replayed"] == true
  end

  test "paused takeover increments mode generation and appends abort commands", ctx do
    run = run(ctx.instance, ctx.alice, ctx.room, %{target_agent_profile: "codex", task_id: ctx.task})

    conn =
      build_conn()
      |> send_bearer(ctx.bob_token)
      |> send_csrf(ctx.bob_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/pause-takeover", %{
        "expected_driver_revision" => 1,
        "expected_mode_generation" => 1
      })

    assert conn.status == 200
    body = json_body(conn)
    assert body["mode_generation"] == 2

    assert Repo.one(
             from(t in "tasks",
               where: t.id == type(^ctx.task, :binary_id),
               select: %{mode: t.execution_mode, generation: t.mode_generation}
             )
           ) == %{mode: "interactive", generation: 2}

    assert Repo.one(
             from(c in "run_commands",
               where: c.run_id == type(^run.run_id, :binary_id),
               select: c.kind
             )
           ) == "abort"
  end

  test "P2-09 HTTP: live diff projection PUT and relay transfer grant GET endpoints", ctx do
    writer = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "writer"})
    claim(ctx.instance, ctx.worktree, writer)
    head = String.duplicate("e", 40)

    # P1-01: Missing or empty run_id on PUT /tasks/:task_id/diff MUST be rejected!
    unowned_diff_conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/tasks/#{ctx.task}/diff", %{
        "branch" => "feat/http-diff",
        "head" => head,
        "dirty" => true,
        "changed_paths" => 1
      })

    assert unowned_diff_conn.status == 400

    local_wt =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    diff_conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/tasks/#{ctx.task}/diff", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 0,
        "run_id" => writer.run_id,
        "worktree_id" => ctx.worktree,
        "local_worktree_id" => local_wt,
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id,
        "branch" => "feat/http-diff",
        "head" => head,
        "dirty" => true,
        "changed_paths" => 1,
        "diff_stat" => " README.md | 1 +",
        "patch_preview" => "+hello"
      })

    assert diff_conn.status == 200
    assert json_body(diff_conn)["diff"]["head"] == head
    assert json_body(diff_conn)["diff"]["diff_stat"] =~ "README.md"

    # F1: Stale-epoch daemon holding same instance token is rejected on PUT /tasks/:task_id/diff
    stale_diff_conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/tasks/#{ctx.task}/diff", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 99,
        "run_id" => writer.run_id,
        "worktree_id" => ctx.worktree,
        "local_worktree_id" => local_wt,
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id,
        "branch" => "feat/http-diff",
        "head" => head,
        "dirty" => true,
        "changed_paths" => 1
      })

    assert stale_diff_conn.status == 409
    assert json_body(stale_diff_conn)["error"] == "ownership_lost"

    # Release writer claim before staging relay candidate (staging forbids an active writer claim).
    Repo.delete_all(from(c in "worktree_claims", where: c.worktree_id == type(^ctx.worktree, :binary_id)))

    {inst_b, inst_b_token} = instance(ctx.bob)
    oid = String.duplicate("a", 40)
    sha = String.duplicate("b", 64)

    stage_conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/relay-transfers", %{
        "candidate_oid" => oid,
        "file_manifest_sha256" => sha,
        "target_instance_id" => inst_b.id
      })

    assert stage_conn.status == 200
    transfer_id = json_body(stage_conn)["transfer_id"]

    consent_conn =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/relay-transfers/#{transfer_id}/consent", %{
        "candidate_oid" => oid,
        "file_manifest_sha256" => sha,
        "target_instance_id" => inst_b.id
      })

    assert consent_conn.status == 200

    grant_conn =
      build_conn()
      |> send_bearer(inst_b_token)
      |> get("/api/v2/relay-transfers/#{transfer_id}")

    assert grant_conn.status == 200
    grant_body = json_body(grant_conn)
    assert grant_body["consented"] == true
    assert grant_body["state"] == "consented"
    assert grant_body["candidate_oid"] == oid
    assert grant_body["file_manifest_sha256"] == sha
  end

  test "relay completion replays with the same candidate_oid receipt shape", ctx do
    {inst_b, inst_b_token} = instance(ctx.bob)
    target_worktree = worktree(inst_b)
    oid = String.duplicate("c", 40)
    sha = String.duplicate("d", 64)

    stage_conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_post("/api/v2/tasks/#{ctx.task}/relay-transfers", %{
        "candidate_oid" => oid,
        "file_manifest_sha256" => sha,
        "target_instance_id" => inst_b.id
      })

    assert stage_conn.status == 200
    transfer_id = json_body(stage_conn)["transfer_id"]

    consent_conn =
      build_conn()
      |> send_bearer(ctx.alice_token)
      |> send_csrf(ctx.alice_token)
      |> json_post("/api/v2/relay-transfers/#{transfer_id}/consent", %{
        "candidate_oid" => oid,
        "file_manifest_sha256" => sha,
        "target_instance_id" => inst_b.id
      })

    assert consent_conn.status == 200

    reserve_conn =
      build_conn()
      |> send_bearer(inst_b_token)
      |> json_post("/api/v2/relay-transfers/#{transfer_id}/reserve", %{
        "target_worktree_id" => target_worktree
      })

    assert reserve_conn.status == 200

    complete_body = %{
      "verified_candidate_oid" => oid,
      "verified_manifest_sha256" => sha,
      "target_worktree_id" => target_worktree
    }

    complete_conn =
      build_conn()
      |> send_bearer(inst_b_token)
      |> json_post("/api/v2/relay-transfers/#{transfer_id}/complete", complete_body)

    assert complete_conn.status == 200
    completed = json_body(complete_conn)
    assert completed["state"] == "transferred"
    assert completed["candidate_oid"] == oid
    refute completed["replayed"]

    replay_conn =
      build_conn()
      |> send_bearer(inst_b_token)
      |> json_post("/api/v2/relay-transfers/#{transfer_id}/complete", complete_body)

    assert replay_conn.status == 200
    replayed = json_body(replay_conn)
    assert replayed["replayed"] == true
    assert replayed["state"] == "transferred"
    assert replayed["candidate_oid"] == oid
  end

  test "P1-4 diff PUT bumps state_version and broadcasts to every room bound to the worktree", ctx do
    task_b = task(ctx.project, ctx.alice, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})
    room_b = workroom(ctx.project, %{task_id: task_b, max_agent_hops: 3})

    writer = run(ctx.instance, ctx.alice, ctx.room, %{task_id: ctx.task, access_mode: "writer"})
    claim(ctx.instance, ctx.worktree, writer)

    head = String.duplicate("9", 40)

    local_wt =
      Repo.one!(from(w in "worktrees", where: w.id == type(^ctx.worktree, :binary_id), select: w.local_worktree_id))

    {:ok, before_a} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    {:ok, before_b} = Query.join(room_b, user_credential(ctx.alice), 0, 0)

    :ok = Notify.subscribe(ctx.room)
    :ok = Notify.subscribe(room_b)

    conn =
      build_conn()
      |> send_bearer(ctx.instance_token)
      |> json_put("/api/v2/tasks/#{ctx.task}/diff", %{
        "claim_id" => writer.claim_id,
        "generation" => writer.generation,
        "runtime_epoch" => 0,
        "run_id" => writer.run_id,
        "worktree_id" => ctx.worktree,
        "local_worktree_id" => local_wt,
        "launch_id" => "launch-" <> writer.run_id,
        "receipt_id" => "rcpt-" <> writer.run_id,
        "branch" => "feat/shared-diff",
        "head" => head,
        "dirty" => true,
        "changed_paths" => 3
      })

    assert conn.status == 200
    assert json_body(conn)["diff"]["head"] == head

    for {room, before} <- [{ctx.room, before_a}, {room_b, before_b}] do
      {:ok, snap} = Query.join(room, user_credential(ctx.alice), 0, 0)
      assert snap["state_version"] == before["state_version"] + 1
      assert snap["snapshot"]["diff"]["head"] == head
      assert snap["snapshot"]["diff"]["changed_paths"] == 3
    end

    broadcasts =
      for _ <- 1..2 do
        assert_receive %Phoenix.Socket.Broadcast{event: "room:state_updated", payload: payload}, 1_000
        payload
      end

    assert MapSet.new(Enum.map(broadcasts, & &1["workroom_id"])) == MapSet.new([ctx.room, room_b])

    for payload <- broadcasts do
      before = if payload["workroom_id"] == ctx.room, do: before_a, else: before_b
      assert payload["state_version"] == before["state_version"] + 1
      assert payload["diff"]["head"] == head
      assert payload["diff"]["changed_paths"] == 3
    end
  end

  test "P2-A writer admission, switch initiation, and switch completion bump and notify every bound sibling room",
       ctx do
    task_b = task(ctx.project, ctx.alice, %{host_instance_id: ctx.instance.id, worktree_id: ctx.worktree})
    room_b = workroom(ctx.project, %{task_id: task_b, max_agent_hops: 3})

    :ok = Notify.subscribe(ctx.room)
    :ok = Notify.subscribe(room_b)

    {:ok, before_a} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    {:ok, before_b} = Query.join(room_b, user_credential(ctx.alice), 0, 0)

    request_id =
      Admission.insert_request!(%{
        workroom_id: ctx.room,
        task_id: ctx.task,
        kind: "chat_turn",
        disposition: "wake",
        access_mode: "writer",
        target_agent_profile: "codex",
        cause_event_seq: System.unique_integer([:positive]),
        epoch_id: 0
      })

    assert {:ok, admitted} =
             Admission.admit_next(ctx.room, instance_credential(ctx.instance), %{request_id: request_id})

    for {room, before} <- [{ctx.room, before_a}, {room_b, before_b}] do
      {:ok, snap} = Query.join(room, user_credential(ctx.alice), 0, 0)
      assert snap["state_version"] == before["state_version"] + 1
      assert snap["snapshot"]["worktree_claim"]["owner_run_id"] == admitted["run_id"]
    end

    broadcasts = receive_state_updates(2)
    assert MapSet.new(Enum.map(broadcasts, & &1["workroom_id"])) == MapSet.new([ctx.room, room_b])

    for payload <- broadcasts do
      before = if payload["workroom_id"] == ctx.room, do: before_a, else: before_b
      assert payload["state_version"] == before["state_version"] + 1
      assert payload["worktree_claim"]["owner_run_id"] == admitted["run_id"]
    end

    {:ok, before_init_a} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    {:ok, before_init_b} = Query.join(room_b, user_credential(ctx.alice), 0, 0)

    assert {:ok, initiated} =
             Switches.initiate(ctx.task, user_credential(ctx.alice), %{
               from_run_id: admitted["run_id"],
               to_agent_profile: "claude_code",
               expected_driver_revision: 1
             })

    for {room, before} <- [{ctx.room, before_init_a}, {room_b, before_init_b}] do
      {:ok, snap} = Query.join(room, user_credential(ctx.alice), 0, 0)
      assert snap["state_version"] == before["state_version"] + 1
      assert snap["snapshot"]["worktree_claim"]["active_switch_id"] == initiated.switch_id
      assert snap["snapshot"]["worktree_claim"]["fenced_until_stop_of_run_id"] == admitted["run_id"]
    end

    broadcasts = receive_state_updates(2)
    assert MapSet.new(Enum.map(broadcasts, & &1["workroom_id"])) == MapSet.new([ctx.room, room_b])

    for payload <- broadcasts do
      before = if payload["workroom_id"] == ctx.room, do: before_init_a, else: before_init_b
      assert payload["state_version"] == before["state_version"] + 1
      assert payload["worktree_claim"]["active_switch_id"] == initiated.switch_id
      assert payload["worktree_claim"]["fenced_until_stop_of_run_id"] == admitted["run_id"]
    end

    stop_proof = %{
      "wait_stopped" => true,
      "os_mechanism" => "windows_job_object",
      "claim_id" => admitted["claim_id"],
      "generation" => admitted["generation"],
      "runtime_epoch" => 0,
      "owner_session_id" => admitted["owner_session_id"],
      "launch_id" => admitted["launch_id"],
      "receipt_id" => admitted["receipt_id"]
    }

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => admitted["run_id"],
      "stop_proof" => stop_proof,
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:ok, {:accepted, _}} =
             Runs.record_stop_proof(initiated.switch_id, stop_body, instance_credential(ctx.instance))

    _ = receive_state_updates(2)

    {:ok, before_complete_a} = Query.join(ctx.room, user_credential(ctx.alice), 0, 0)
    {:ok, before_complete_b} = Query.join(room_b, user_credential(ctx.alice), 0, 0)

    completion_body = %{
      "schema_version" => "symmetry.v2.switch_completion",
      "switch_id" => initiated.switch_id,
      "worktree_id" => ctx.worktree,
      "from_run_id" => admitted["run_id"],
      "outcome" => "completed",
      "stop_proof" => stop_proof,
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "target-session-p2a",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    assert {:ok, completed} =
             Switches.complete(initiated.switch_id, instance_credential(ctx.instance), completion_body)

    assert completed.state == "completed"

    for {room, before} <- [{ctx.room, before_complete_a}, {room_b, before_complete_b}] do
      {:ok, snap} = Query.join(room, user_credential(ctx.alice), 0, 0)
      assert snap["state_version"] == before["state_version"] + 1
      assert snap["snapshot"]["worktree_claim"]["active_switch_id"] == nil
      assert snap["snapshot"]["worktree_claim"]["owner_run_id"] == nil
    end

    broadcasts = receive_state_updates(2)
    assert MapSet.new(Enum.map(broadcasts, & &1["workroom_id"])) == MapSet.new([ctx.room, room_b])

    for payload <- broadcasts do
      before = if payload["workroom_id"] == ctx.room, do: before_complete_a, else: before_complete_b
      assert payload["state_version"] == before["state_version"] + 1
      assert payload["worktree_claim"]["active_switch_id"] == nil
      assert payload["worktree_claim"]["owner_run_id"] == nil
    end
  end

  defp receive_state_updates(count) do
    for _ <- 1..count do
      assert_receive %Phoenix.Socket.Broadcast{event: "room:state_updated", payload: payload}, 1_000
      payload
    end
  end
end
