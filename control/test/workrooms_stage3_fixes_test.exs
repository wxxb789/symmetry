defmodule SymmetryControl.Workrooms.Stage3FixesTest do
  use SymmetryControl.DataCase, async: false

  import Ecto.Query
  import Phoenix.ChannelTest
  import SymmetryControl.AuthFixtures
  import SymmetryControl.GraphFixtures

  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Repo
  alias SymmetryControl.Workrooms
  alias SymmetryControl.Workrooms.ChunkTracker
  alias SymmetryControl.Workrooms.Support

  @endpoint SymmetryControlWeb.Endpoint

  setup do
    alice = user(%{"email" => "alice@example.com"})
    bob = user(%{"email" => "bob@example.com"})
    project = project()
    {inst_a, inst_a_token} = instance(alice)
    {inst_b, _inst_b_token} = instance(bob)
    wt_a = worktree(inst_a)
    wt_b = worktree(inst_b)

    task_a = task(project, alice, %{host_instance_id: inst_a.id, worktree_id: wt_a})
    room_a = workroom(project, %{task_id: task_a, max_agent_hops: 3})

    task_b = task(project, bob, %{host_instance_id: inst_b.id, worktree_id: wt_b})
    room_b = workroom(project, %{task_id: task_b, max_agent_hops: 3})

    %{
      alice: alice,
      bob: bob,
      project: project,
      inst_a: inst_a,
      inst_a_token: inst_a_token,
      inst_b: inst_b,
      wt_a: wt_a,
      wt_b: wt_b,
      task_a: task_a,
      room_a: room_a,
      task_b: task_b,
      room_b: room_b
    }
  end

  test "P1-05 & P2-01: credential class scope on join and room-scoped task commands", ctx do
    run_a = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})

    # Run token for room A cannot join room B.
    assert {:error, :unauthorized} =
             Workrooms.join_payload(ctx.room_b, run_credential(run_a), 0, 0)

    # Recall MCP token cannot join any workroom.
    recall_cred = %Credential{
      kind: :recall_mcp_token,
      id: Ecto.UUID.generate(),
      user_id: ctx.alice.id
    }

    assert {:error, :unauthorized} = Workrooms.join_payload(ctx.room_a, recall_cred, 0, 0)

    # On Room A channel, sending Room B's task_id fails closed with task_room_mismatch (P2-01).
    {_s, raw_token} = session_token(ctx.bob)
    {:ok, cred} = Accounts.authenticate_session(raw_token)
    {:ok, grant} = Accounts.create_ws_grant(cred)

    {:ok, socket} =
      Phoenix.ChannelTest.connect(SymmetryControlWeb.UserSocket, %{}, connect_info: %{auth_token: grant.token})

    {:ok, _reply, channel} =
      Phoenix.ChannelTest.join(socket, "workroom:" <> ctx.room_a, %{"after_seq" => 0, "redaction_version" => 0})

    ref =
      push(channel, "take_driver", %{
        "task_id" => ctx.task_b,
        "expected_driver_user_id" => ctx.bob.id,
        "expected_driver_revision" => 1
      })

    assert_reply ref, :error, %{error: "task_room_mismatch"}
  end

  test "P1-08: driver approval emits approve_tool command and expires on terminal/switch", ctx do
    run_a = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, run_a)
    turn = start_turn(run_a)

    assert {:ok, approval} =
             Workrooms.request_approval(ctx.room_a, run_a.run_id, instance_credential(ctx.inst_a), %{
               turn_id: turn.turn_id,
               payload: %{"tool" => "bash"}
             })

    assert {:ok, resolved} =
             Workrooms.resolve_approval(ctx.room_a, approval.approval_id, user_credential(ctx.alice), "approved")

    assert resolved.status == "approved"
    assert resolved.command.kind == "approve_tool"
    assert resolved.command.payload["decision"] == "approved"
    assert resolved.command.payload["turn_id"] == turn.turn_id

    # P1-08: Retrying POST /approvals with the same approval_id AFTER the driver already
    # resolved the prompt returns the existing resolved row + decision idempotently!
    assert {:ok, replayed_resolved} =
             Workrooms.request_approval(ctx.room_a, run_a.run_id, instance_credential(ctx.inst_a), %{
               turn_id: turn.turn_id,
               approval_id: approval.approval_id,
               payload: %{"tool" => "bash"}
             })

    assert replayed_resolved.replayed == true
    assert replayed_resolved.approval_id == approval.approval_id
    assert replayed_resolved.state == "approved"
    assert replayed_resolved.decision == "approved"

    # Request a second approval, settle run terminally, verify approval auto-expired.
    assert {:ok, approval2} =
             Workrooms.request_approval(ctx.room_a, run_a.run_id, instance_credential(ctx.inst_a), %{
               turn_id: turn.turn_id,
               payload: %{"tool" => "edit"}
             })

    {:ok, {:accepted, _}} =
      SymmetryControl.Runs.settle_terminal(
        run_a.run_id,
        "trans-12345678",
        %{
          "schema_version" => "symmetry.v2.terminal_transition",
          "generation" => 1,
          "claim_id" => run_a.claim_id,
          "transition_id" => "trans-12345678",
          "state" => "succeeded",
          "runtime_epoch" => 0
        },
        instance_credential(ctx.inst_a)
      )

    assert Repo.one(
             from(a in "approval_requests", where: a.id == type(^approval2.approval_id, :binary_id), select: a.status)
           ) ==
             "expired"
  end

  test "P1-11 & Channel delta: silent NO_REPLY removes active turn on caught-up delta join", ctx do
    ro_run =
      run(ctx.inst_a, ctx.alice, ctx.room_a, %{
        task_id: ctx.task_a,
        access_mode: "readonly",
        target_agent_profile: "consultant"
      })

    ro_turn = start_turn(ro_run)

    {:ok, msg} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{body: "hello", client_msg_id: "silent-1"})

    # Keep run observed_room_seq aligned via start_turn on a second run or fresh turn after post.
    ro_run2 =
      run(ctx.inst_a, ctx.alice, ctx.room_a, %{
        task_id: ctx.task_a,
        access_mode: "readonly",
        target_agent_profile: "reviewer"
      })

    ro_turn2 = start_turn(ro_run2)

    assert {:ok, delta_before} = Workrooms.join_payload(ctx.room_a, user_credential(ctx.alice), msg.seq, 0)

    assert Enum.any?(
             delta_before["active_turns"],
             &(&1["run_id"] == ro_run2.run_id and &1["turn_id"] == ro_turn2.turn_id)
           )

    assert {:ok, %{silent: true}} =
             Workrooms.publish_reply(ctx.room_a, ro_run2.run_id, run_credential(ro_run2), %{
               turn_id: ro_turn2.turn_id,
               body: "NO_REPLY"
             })

    assert {:ok, delta_after} = Workrooms.join_payload(ctx.room_a, user_credential(ctx.alice), msg.seq, 0)
    assert delta_after["mode"] == "delta"
    assert delta_after["events"] == []
    refute Enum.any?(delta_after["active_turns"], &(&1["run_id"] == ro_run2.run_id))
    assert Enum.any?(delta_after["active_turns"], &(&1["run_id"] == ro_run.run_id and &1["turn_id"] == ro_turn.turn_id))
  end

  test "P2-07: take_driver retry with client_command_id replays cleanly and rejects changed body", ctx do
    assert {:ok, first} =
             Workrooms.take_driver(ctx.task_a, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1,
               client_command_id: "driver-cmd-1"
             })

    refute first.replayed
    assert first.driver_revision == 2

    # Exact retry succeeds with original receipt instead of 409 driver_revision_mismatch.
    assert {:ok, replay} =
             Workrooms.take_driver(ctx.task_a, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 1,
               client_command_id: "driver-cmd-1"
             })

    assert replay.replayed
    assert replay.driver_revision == 2

    # Reusing the same client_command_id with different params conflicts.
    assert {:error, :idempotency_conflict} =
             Workrooms.take_driver(ctx.task_a, user_credential(ctx.bob), %{
               expected_driver_user_id: ctx.alice.id,
               expected_driver_revision: 99,
               client_command_id: "driver-cmd-1"
             })
  end

  test "P2-09: snapshot diff/artifacts projection, thread subscribe/summarize, readonly reviewers, and consented snapshot relay",
       ctx do
    # Seed worktree read_only diff and pinned artifact.
    Repo.update_all(
      from(w in "worktrees", where: w.id == type(^ctx.wt_a, :binary_id)),
      set: [
        read_only: %{"branch" => "feat/13", "head" => String.duplicate("a", 40), "dirty" => true, "changed_paths" => 3}
      ]
    )

    Repo.insert_all("task_pinned_artifacts", [
      %{
        task_id: Ecto.UUID.dump!(ctx.task_a),
        artifact_key: "design-spec",
        title: "Collaboration Spec",
        kind: "doc",
        uri: "docs/design/collaboration-and-context.md"
      }
    ])

    {:ok, snap} = Workrooms.join_payload(ctx.room_a, user_credential(ctx.alice), 0, 0)
    assert :ok = SymmetryControl.Contracts.validate(:workroom_join, snap, SymmetryControl.Settings.contracts_dir())
    assert snap["snapshot"]["diff"]["dirty"] == true
    assert snap["snapshot"]["diff"]["changed_paths"] == 3
    assert length(snap["snapshot"]["artifacts"]) == 1

    # Mentioning a readonly reviewer profile creates a readonly execution_request.
    {:ok, msg} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@consultant please review",
        client_msg_id: "ro-review-1"
      })

    assert msg.dispositions == %{"consultant" => "wake"}

    assert Repo.one(
             from(e in "execution_requests",
               where: e.workroom_id == type(^ctx.room_a, :binary_id) and e.cause_event_seq == ^msg.seq,
               select: e.access_mode
             )
           ) == "readonly"

    # Thread subscribe + follower notification + summarize-back.
    {:ok, thread} = Workrooms.open_thread(ctx.room_a, user_credential(ctx.alice), %{root_event_seq: msg.seq})
    {:ok, _} = Workrooms.subscribe_thread(ctx.room_a, thread["thread_id"], user_credential(ctx.bob))

    {:ok, reply} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "follower update",
        client_msg_id: "t-sub-1",
        thread_id: thread["thread_id"]
      })

    assert reply.notified_user_ids == [ctx.bob.id]

    {:ok, summary} =
      Workrooms.summarize_thread(ctx.room_a, thread["thread_id"], user_credential(ctx.bob), %{
        summary: "Agreed on approach."
      })

    assert summary.event["kind"] == "thread_summary"

    # Consented candidate-bound snapshot relay: stage -> consent -> complete -> task host rebound.
    oid = String.duplicate("b", 40)
    sha = String.duplicate("c", 64)

    {:ok, staged} =
      Workrooms.stage_relay_candidate(ctx.task_a, instance_credential(ctx.inst_a), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id,
        manifest: %{"files" => [%{"path" => "tracked.txt"}]}
      })

    # Mismatched candidate_oid must be rejected on consent.
    assert {:error, :relay_candidate_mismatch} =
             Workrooms.consent_relay_transfer(staged["transfer_id"], user_credential(ctx.alice), %{
               candidate_oid: String.duplicate("f", 40),
               file_manifest_sha256: sha,
               target_instance_id: ctx.inst_b.id
             })

    assert {:ok, consented} =
             Workrooms.consent_relay_transfer(staged["transfer_id"], user_credential(ctx.alice), %{
               candidate_oid: oid,
               file_manifest_sha256: sha,
               target_instance_id: ctx.inst_b.id
             })

    assert consented.state == "consented"

    # R3 New P1: Direct completion without prior durable reservation MUST fail closed!
    assert {:error, :relay_consent_required} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: ctx.wt_b
             })

    assert {:ok, %{"state" => "reserved"}} =
             Workrooms.reserve_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               target_worktree_id: ctx.wt_b
             })

    # R3 New P1: Active reservation blocks writer admission on BOTH source and target worktrees!
    {:ok, _} =
      Workrooms.post_message(ctx.room_a, user_credential(ctx.alice), %{
        body: "@codex write while reserved",
        client_msg_id: "writer-while-reserved-1"
      })

    assert {:error, :worktree_claimed} =
             Workrooms.admit_next(ctx.room_a, instance_credential(ctx.inst_a), %{target_agent_profile: "codex"})

    assert {:ok, completed} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: ctx.wt_b
             })

    assert completed.state == "transferred"

    # Replay with missing or mismatched verified_manifest_sha256 MUST fail closed!
    assert {:error, :invalid_manifest_digest} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               target_worktree_id: ctx.wt_b
             })

    assert {:error, :idempotency_conflict} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: String.duplicate("9", 64),
               target_worktree_id: ctx.wt_b
             })

    # Exact replay with matching verified_manifest_sha256 stays idempotent.
    assert {:ok, %{replayed: true, state: "transferred"}} =
             Workrooms.complete_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               verified_candidate_oid: oid,
               verified_manifest_sha256: sha,
               target_worktree_id: ctx.wt_b
             })

    assert Repo.one(from(t in "tasks", where: t.id == type(^ctx.task_a, :binary_id), select: t.host_instance_id)) ==
             Ecto.UUID.dump!(ctx.inst_b.id)
  end

  test "P1-01: admission carries switch seed_payload into B and enforces writer claim ownership", ctx do
    run_a = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, run_a)

    # Unowned writer run cannot start_turn while run_a holds the claim.
    other_run = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, target_agent_profile: "claude"})

    assert {:error, :worktree_claim_not_owned} =
             Workrooms.start_turn(other_run.run_id, run_credential(other_run), %{
               turn_id: "unowned-turn",
               steer_mode: "unsupported",
               redaction_version: 0,
               claim_id: other_run.claim_id,
               generation: 1
             })

    # Complete switch A -> B and verify admit_next carries seeded_target_session_id into B.
    {:ok, sw} =
      Workrooms.initiate_switch(ctx.task_a, user_credential(ctx.alice), %{
        from_run_id: run_a.run_id,
        to_agent_profile: "claude",
        expected_driver_revision: 1
      })

    stop_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => sw.switch_id,
      "worktree_id" => ctx.wt_a,
      "from_run_id" => run_a.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => run_a.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> run_a.run_id,
        "launch_id" => "launch-" <> run_a.run_id,
        "receipt_id" => "rcpt-" <> run_a.run_id
      },
      "fidelity" => %{"converted" => true, "installed" => false, "loaded" => false, "losses" => []}
    }

    {:ok, _} = SymmetryControl.Runs.record_stop_proof(sw.switch_id, stop_body, instance_credential(ctx.inst_a))

    {:ok, _} =
      Workrooms.complete_switch(sw.switch_id, instance_credential(ctx.inst_a), %{
        "schema_version" => "symmetry.v2.switch_completion",
        "switch_id" => sw.switch_id,
        "worktree_id" => ctx.wt_a,
        "from_run_id" => run_a.run_id,
        "outcome" => "completed",
        "stop_proof" => %{
          "wait_stopped" => true,
          "os_mechanism" => "windows_job_object",
          "claim_id" => run_a.claim_id,
          "generation" => 1,
          "runtime_epoch" => 0,
          "owner_session_id" => "session-" <> run_a.run_id,
          "launch_id" => "launch-" <> run_a.run_id,
          "receipt_id" => "rcpt-" <> run_a.run_id
        },
        "fidelity" => %{
          "converted" => true,
          "installed" => true,
          "loaded" => true,
          "resumed" => nil,
          "seeded_target_session_id" => "seeded-claude-99",
          "losses" => %{
            "encrypted_thinking_stripped" => 0,
            "role_flattened" => 0,
            "aborted_partial_tool" => 0,
            "truncated_tool_output" => 0,
            "fallback_constructed_context" => 0
          }
        }
      })

    {:ok, admitted} = Workrooms.admit_next(ctx.room_a, instance_credential(ctx.inst_a), %{target_agent_profile: "claude"})
    assert admitted["target_agent_profile"] == "claude"
    assert admitted["seed_payload"]["seeded_target_session_id"] == "seeded-claude-99"
    assert admitted["seed_payload"]["switch_id"] == sw.switch_id
    assert is_binary(admitted["canonical_seed_json"])
    assert Base.encode16(:crypto.hash(:sha256, admitted["canonical_seed_json"]), case: :lower) == admitted["seed_sha256"]

    # P2-05: record_switch_resumed rejects unrelated run_id and missing/mismatched native_session_id,
    # and projects verified resumed=true durably onto a sequenced switch_receipt event!
    assert {:error, :run_not_in_room} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: other_run.run_id,
               turn_id: "turn-other",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    assert {:error, :invalid_fidelity} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               resumed: true
             })

    # P2-05: Never-run B (no started/settled native turn yet) MUST NOT be allowed to claim resumed: true!
    assert {:error, :invalid_fidelity} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    b_cred = %Credential{
      kind: :run_token,
      id: admitted["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: admitted["run_token"]
    }

    {:ok, _} =
      Workrooms.start_turn(admitted["run_id"], b_cred, %{
        turn_id: "turn-b-resumed",
        steer_mode: "unsupported",
        seed_room_seq: admitted["seed_room_seq"],
        redaction_version: admitted["redaction_version"],
        seed_receipt: %{
          "run_id" => admitted["run_id"],
          "turn_id" => "turn-b-resumed",
          "seed_room_seq" => admitted["seed_room_seq"],
          "seed_sha256" => admitted["seed_sha256"]
        },
        claim_id: admitted["claim_id"],
        generation: admitted["generation"]
      })

    # P2-05: Active unsettled turn (before publish_reply/hold_stale_reply) MUST NOT satisfy record_switch_resumed!
    assert {:error, :invalid_fidelity} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    {:ok, _} =
      Workrooms.publish_reply(ctx.room_a, admitted["run_id"], b_cred, %{
        turn_id: "turn-b-resumed",
        body: "B resumed native session cleanly",
        claim_id: admitted["claim_id"],
        generation: admitted["generation"],
        observed_native_session_id: "seeded-claude-99"
      })

    # P2-05: Missing turn_id MUST fail closed (never defaulting to last_turn_id!)
    assert {:error, :invalid_fidelity} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    assert {:ok, resumed_ack} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    assert resumed_ack["resumed"] == true
    assert resumed_ack["turn_id"] == "turn-b-resumed"
    assert resumed_ack["fidelity"]["resumed"] == true
    assert resumed_ack["replayed"] == false

    # P2-05: Repeat record_switch_resumed is idempotent ONLY for exact matching payload (turn_id, session_id, resumed)!
    assert {:ok, %{"replayed" => true, "resumed" => true}} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    assert {:error, :idempotency_conflict} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-different",
               native_session_id: "seeded-claude-99",
               resumed: true
             })

    assert {:error, :idempotency_conflict} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "different-session",
               resumed: true
             })

    assert {:error, :idempotency_conflict} =
             Workrooms.record_switch_resumed(sw.switch_id, instance_credential(ctx.inst_a), %{
               run_id: admitted["run_id"],
               turn_id: "turn-b-resumed",
               native_session_id: "seeded-claude-99",
               resumed: false
             })

    assert Repo.aggregate(
             from(ev in "room_events",
               where:
                 ev.workroom_id == type(^ctx.room_a, :binary_id) and
                   ev.kind == "switch_receipt" and
                   fragment("?->>'resumed_run_id' = ?", ev.payload, ^admitted["run_id"])
             ),
             :count
           ) == 1

    assert Repo.exists?(
             from(ev in "room_events",
               where:
                 ev.workroom_id == type(^ctx.room_a, :binary_id) and
                   ev.kind == "switch_receipt" and
                   fragment("?->>'resumed_run_id' = ?", ev.payload, ^admitted["run_id"]) and
                   fragment("?->'fidelity'->>'resumed' = 'true'", ev.payload)
             )
           )
  end

  test "R8 fixes: exact 6-field stop-proof receipt_id match, rolling_back reservation fence, and hold_stale_reply ChunkTracker barrier",
       ctx do
    run_a = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, run_a)

    {:ok, sw} =
      Workrooms.initiate_switch(ctx.task_a, user_credential(ctx.alice), %{
        from_run_id: run_a.run_id,
        to_agent_profile: "claude",
        expected_driver_revision: 1
      })

    # P1-09: Non-empty but mismatched receipt_id MUST fail closed on FIRST stop-proof acceptance!
    wrong_receipt_body = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => sw.switch_id,
      "worktree_id" => ctx.wt_a,
      "from_run_id" => run_a.run_id,
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => run_a.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> run_a.run_id,
        "launch_id" => "launch-" <> run_a.run_id,
        "receipt_id" => "rcpt-WRONG"
      },
      "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}
    }

    assert {:error, :ownership_lost} =
             SymmetryControl.Runs.record_stop_proof(sw.switch_id, wrong_receipt_body, instance_credential(ctx.inst_a))

    # R3 New P1: reconcile_transfer transitions reserved -> rolling_back and keeps reservation fence active
    # until rollback_completed: true transitions rolling_back -> aborted!
    wt_r = worktree(ctx.inst_a)
    task_r = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_r})
    _room_r = workroom(ctx.project, %{task_id: task_r, max_agent_hops: 3})
    oid = String.duplicate("c", 40)
    sha = String.duplicate("d", 64)

    {:ok, staged} =
      Workrooms.stage_relay_candidate(task_r, instance_credential(ctx.inst_a), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      Workrooms.consent_relay_transfer(staged["transfer_id"], user_credential(ctx.alice), %{
        candidate_oid: oid,
        file_manifest_sha256: sha,
        target_instance_id: ctx.inst_b.id
      })

    {:ok, _} =
      Workrooms.reserve_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
        target_worktree_id: ctx.wt_b
      })

    # R3 New P1: Direct reserved -> aborted (skipping rolling_back) MUST be rejected!
    assert {:error, :relay_invalid_state} =
             Workrooms.reconcile_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               rollback_completed: true
             })

    assert {:ok, %{"state" => "rolling_back"}} =
             Workrooms.reconcile_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{})

    # Both source and target worktrees MUST remain fenced while state == "rolling_back"!
    assert Support.relay_reserved?(ctx.inst_a.id, wt_r)
    assert Support.relay_reserved?(ctx.inst_b.id, ctx.wt_b)

    assert {:ok, %{"state" => "aborted"}} =
             Workrooms.reconcile_relay_transfer(staged["transfer_id"], instance_credential(ctx.inst_b), %{
               rollback_completed: true
             })

    refute Support.relay_reserved?(ctx.inst_a.id, wt_r)
    refute Support.relay_reserved?(ctx.inst_b.id, ctx.wt_b)

    # P2-03: hold_stale_reply settles through ChunkTracker's ordered publication barrier!
    r_hold = run(ctx.inst_b, ctx.bob, ctx.room_b, %{task_id: ctx.task_b})
    claim(ctx.inst_b, ctx.wt_b, r_hold)
    turn_hold = start_turn(r_hold)
    stream_key = {ctx.room_b, r_hold.run_id, turn_hold.turn_id}
    {:ok, _} = ChunkTracker.advance(stream_key, "prod-1", 1, self())
    {:ok, _} = Workrooms.post_message(ctx.room_b, user_credential(ctx.bob), %{body: "bump", client_msg_id: "hb-1"})

    {:ok, _held} =
      Workrooms.hold_stale_reply(ctx.room_b, r_hold.run_id, run_credential(r_hold), %{
        turn_id: turn_hold.turn_id,
        body: "stale draft"
      })

    assert ChunkTracker.publish_chunk(ctx.room_b, stream_key, %{text: "late"}) == :settled

    # P1-01: Control fences PUT /tasks/:task_id/diff by run_id — stale prior writer A's
    # delayed PUT MUST be rejected once replacement writer B owns the task worktree!
    run_diff_a = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})
    run_diff_b = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a, access_mode: "writer"})
    Repo.delete_all(from(c in "worktree_claims", where: c.worktree_id == type(^ctx.wt_a, :binary_id)))
    claim(ctx.inst_a, ctx.wt_a, run_diff_b)

    assert {:error, :ownership_lost} =
             Workrooms.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
               "run_id" => run_diff_a.run_id,
               "branch" => "main",
               "head" => String.duplicate("a", 40),
               "dirty" => true,
               "changed_paths" => 1
             })

    assert {:ok, _} =
             Workrooms.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
               "run_id" => run_diff_b.run_id,
               "branch" => "main",
               "head" => String.duplicate("b", 40),
               "dirty" => true,
               "changed_paths" => 1
             })

    # P1-01: Missing run_id, mismatched launch/receipt incarnation, and unclaimed worktree MUST all be rejected!
    assert {:error, :invalid_diff_projection} =
             Workrooms.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
               "branch" => "main",
               "head" => String.duplicate("b", 40),
               "dirty" => true,
               "changed_paths" => 1
             })

    assert {:error, :ownership_lost} =
             Workrooms.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
               "run_id" => run_diff_b.run_id,
               "launch_id" => "launch-WRONG",
               "branch" => "main",
               "head" => String.duplicate("b", 40),
               "dirty" => true,
               "changed_paths" => 1
             })

    Repo.delete_all(from(c in "worktree_claims", where: c.worktree_id == type(^ctx.wt_a, :binary_id)))

    assert {:error, :ownership_lost} =
             Workrooms.report_diff_projection(ctx.task_a, instance_credential(ctx.inst_a), %{
               "run_id" => run_diff_b.run_id,
               "branch" => "main",
               "head" => String.duplicate("b", 40),
               "dirty" => true,
               "changed_paths" => 1
             })
  end

  test "R10 fixes: P1-06 dispatch_only pre-launch redaction fence, P1-08 expired/switch approval replay + payload conflict, P2-05 silent/held resume witness",
       ctx do
    # 1. P1-08: Exact approval_id replay works AFTER switch/expiry/settlement AND rejects payload mismatch!
    r_app = run(ctx.inst_a, ctx.alice, ctx.room_a, %{task_id: ctx.task_a})
    claim(ctx.inst_a, ctx.wt_a, r_app)
    t_app = start_turn(r_app)
    app_id = Ecto.UUID.generate()

    assert {:ok, created_app} =
             Workrooms.request_approval(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "ls"}
             })

    assert created_app.state == "pending"

    # Initiate switch -> expires pending approval AND sets switch_fenced? == true!
    {:ok, _sw} =
      Workrooms.initiate_switch(ctx.task_a, user_credential(ctx.alice), %{
        from_run_id: r_app.run_id,
        to_agent_profile: "claude",
        expected_driver_revision: 1
      })

    # Expire lease + clear active turn as well so EVERY creation-only check would reject.
    Repo.update_all(
      from(l in "leases", where: l.run_id == type(^r_app.run_id, :binary_id)),
      set: [expires_at: DateTime.shift(DateTime.utc_now(), minute: -5)]
    )

    Repo.update_all(
      from(r in "runs", where: r.id == type(^r_app.run_id, :binary_id)),
      set: [active_turn_id: nil, state: "succeeded"]
    )

    # Exact replay MUST still return the stored expired receipt cleanly!
    assert {:ok, replayed_expired} =
             Workrooms.request_approval(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "ls"}
             })

    assert replayed_expired.replayed == true
    assert replayed_expired.state == "expired"
    assert replayed_expired.decision == nil

    # Changed payload with same approval_id MUST fail closed with :idempotency_conflict!
    assert {:error, :idempotency_conflict} =
             Workrooms.request_approval(ctx.room_a, r_app.run_id, instance_credential(ctx.inst_a), %{
               turn_id: t_app.turn_id,
               approval_id: app_id,
               payload: %{"tool" => "bash", "cmd" => "rm -rf /"}
             })

    # 2. P1-06: dispatch_only pre-launch StartTurn serializes against quarantine BEFORE child launch!
    wt_q = worktree(ctx.inst_a)
    task_q = task(ctx.project, ctx.alice, %{host_instance_id: ctx.inst_a.id, worktree_id: wt_q})
    room_q = workroom(ctx.project, %{task_id: task_q, max_agent_hops: 3})

    {:ok, m_q} =
      Workrooms.post_message(room_q, user_credential(ctx.alice), %{
        body: "@codex secret-payload",
        client_msg_id: "r10-q1"
      })

    {:ok, adm_q} = Workrooms.admit_next(room_q, instance_credential(ctx.inst_a))

    q_cred = %Credential{
      kind: :run_token,
      id: adm_q["run_id"],
      instance_id: ctx.inst_a.id,
      user_id: ctx.alice.id,
      raw_token: adm_q["run_token"]
    }

    # Before quarantine, dispatch_only succeeds WITHOUT advancing observed_room_seq or setting active_turn_id.
    assert {:ok, %{authorized: true, observed_room_seq: 0}} =
             Workrooms.start_turn(adm_q["run_id"], q_cred, %{
               turn_id: "turn-q-1",
               steer_mode: "native_mid_turn",
               seed_room_seq: adm_q["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q["run_id"],
                 "turn_id" => "turn-q-1",
                 "seed_room_seq" => adm_q["seed_room_seq"],
                 "seed_sha256" => adm_q["seed_sha256"]
               },
               redaction_version: adm_q["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q["claim_id"],
               generation: adm_q["generation"]
             })

    # Quarantine m_q -> increments room.redaction_version -> dispatch_only MUST reject stale admitted cut!
    {:ok, _} = Workrooms.redact(room_q, user_credential(ctx.alice), m_q.seq, "secret", "r10-redact-1")

    assert {:error, :stale_redaction_version} =
             Workrooms.start_turn(adm_q["run_id"], q_cred, %{
               turn_id: "turn-q-1",
               steer_mode: "native_mid_turn",
               seed_room_seq: adm_q["seed_room_seq"],
               seed_receipt: %{
                 "run_id" => adm_q["run_id"],
                 "turn_id" => "turn-q-1",
                 "seed_room_seq" => adm_q["seed_room_seq"],
                 "seed_sha256" => adm_q["seed_sha256"]
               },
               redaction_version: adm_q["redaction_version"],
               dispatch_only: true,
               claim_id: adm_q["claim_id"],
               generation: adm_q["generation"]
             })

    # 3. P2-05 & P1-R10-01: Silent NO_REPLY and held_draft turns BOTH persist observed_native_session_id
    # directly on `runs` (allowing `record_switch_resumed` to verify them!), while invalid prose session IDs are dropped!
    wt_s = worktree(ctx.inst_b)
    task_s = task(ctx.project, ctx.bob, %{host_instance_id: ctx.inst_b.id, worktree_id: wt_s})
    room_s = workroom(ctx.project, %{task_id: task_s, max_agent_hops: 3})
    run_s1 = run(ctx.inst_b, ctx.bob, room_s, %{task_id: task_s})
    claim(ctx.inst_b, wt_s, run_s1)

    {:ok, sw_s} =
      Workrooms.initiate_switch(task_s, user_credential(ctx.bob), %{
        from_run_id: run_s1.run_id,
        to_agent_profile: "claude",
        expected_driver_revision: 1
      })

    stop_s = %{
      "schema_version" => "symmetry.v2.switch_receipt",
      "switch_id" => sw_s.switch_id,
      "worktree_id" => wt_s,
      "from_run_id" => run_s1.run_id,
      "outcome" => "completed",
      "stop_proof" => %{
        "wait_stopped" => true,
        "os_mechanism" => "windows_job_object",
        "claim_id" => run_s1.claim_id,
        "generation" => 1,
        "runtime_epoch" => 0,
        "owner_session_id" => "session-" <> run_s1.run_id,
        "launch_id" => "launch-" <> run_s1.run_id,
        "receipt_id" => "rcpt-" <> run_s1.run_id
      },
      "fidelity" => %{
        "converted" => true,
        "installed" => true,
        "loaded" => true,
        "resumed" => nil,
        "seeded_target_session_id" => "silent-claude-77",
        "losses" => %{
          "encrypted_thinking_stripped" => 0,
          "role_flattened" => 0,
          "aborted_partial_tool" => 0,
          "truncated_tool_output" => 0,
          "fallback_constructed_context" => 0
        }
      }
    }

    {:ok, _} = SymmetryControl.Runs.record_stop_proof(sw_s.switch_id, stop_s, instance_credential(ctx.inst_b))
    {:ok, comp_s} = Workrooms.complete_switch(sw_s.switch_id, instance_credential(ctx.inst_b), stop_s)
    {:ok, adm_s} = Workrooms.admit_next(room_s, instance_credential(ctx.inst_b), %{request_id: comp_s["wake_request_id"]})

    s_cred = %Credential{
      kind: :run_token,
      id: adm_s["run_id"],
      instance_id: ctx.inst_b.id,
      user_id: ctx.bob.id,
      raw_token: adm_s["run_token"]
    }

    {:ok, _} =
      Workrooms.start_turn(adm_s["run_id"], s_cred, %{
        turn_id: "turn-silent-b",
        steer_mode: "unsupported",
        seed_room_seq: adm_s["seed_room_seq"],
        redaction_version: adm_s["redaction_version"],
        seed_receipt: %{
          "run_id" => adm_s["run_id"],
          "turn_id" => "turn-silent-b",
          "seed_room_seq" => adm_s["seed_room_seq"],
          "seed_sha256" => adm_s["seed_sha256"]
        },
        claim_id: adm_s["claim_id"],
        generation: adm_s["generation"]
      })

    head_s = String.duplicate("f", 40)
    sha_s = String.duplicate("1", 64)

    # Silent NO_REPLY emits zero message row, yet still records observed_native_session_id on `runs`!
    {:ok, silent_ack} =
      Workrooms.publish_reply(room_s, adm_s["run_id"], s_cred, %{
        turn_id: "turn-silent-b",
        body: "NO_REPLY",
        claim_id: adm_s["claim_id"],
        generation: adm_s["generation"],
        before_head: head_s,
        after_head: head_s,
        before_status_sha256: sha_s,
        after_status_sha256: sha_s,
        before_content_sha256: sha_s,
        after_content_sha256: sha_s,
        mutated_files: 0,
        mutating_tools: [],
        mutation_evidence_status: "observed",
        observed_native_session_id: "silent-claude-77"
      })

    assert silent_ack.silent == true

    assert {:ok, %{"resumed" => true}} =
             Workrooms.record_switch_resumed(sw_s.switch_id, instance_credential(ctx.inst_b), %{
               run_id: adm_s["run_id"],
               turn_id: "turn-silent-b",
               native_session_id: "silent-claude-77",
               resumed: true
             })
  end
end
